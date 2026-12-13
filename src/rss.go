package main

// RSS automation: the NAS reads your feeds and adds what matches to
// Transmission, whether or not a browser is open.
//
// A feed has words (or a /regular expression/) that a title must contain,
// words it must not contain, a download folder and how often to look. When a
// feed is added, what it already lists counts as seen: only new items are
// downloaded. Transmission's login, when it has one, is entered once in the
// RSS settings and kept where only root can read it.

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type Feed struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	URL         string `json:"url"`
	Include     string `json:"include,omitempty"`
	Exclude     string `json:"exclude,omitempty"`
	DownloadDir string `json:"download_dir,omitempty"`
	Interval    int    `json:"interval,omitempty"` // minutes, default 15
	Enabled     bool   `json:"enabled"`
}

type FeedState struct {
	Checked   time.Time `json:"checked,omitzero"`
	Error     string    `json:"error,omitempty"`
	Items     int       `json:"items"`
	Added     int       `json:"added"`
	LastAdded string    `json:"last_added,omitempty"`
	LastAt    time.Time `json:"last_added_at,omitzero"`
}

type Item struct {
	Title string    `json:"title"`
	Link  string    `json:"link"` // magnet, .torrent address, or page
	GUID  string    `json:"-"`
	Date  time.Time `json:"date,omitzero"`
	Match bool      `json:"match"`
}

type rssEngine struct {
	mu     sync.Mutex
	feeds  []Feed
	state  map[string]*FeedState
	seen   map[string]int64 // feed id + guid -> unix time first seen
	loaded bool
	kick   chan struct{}

	seenSaved time.Time      // when the seen list was last written
	seenDirty bool           // new items seen since, waiting for the hourly save
	tries     map[string]int // items Transmission refused, and how often
}

var rss = &rssEngine{kick: make(chan struct{}, 1)}

func rssFeedsPath() string { return filepath.Join(varDir, "rss.json") }
func rssSeenPath() string  { return filepath.Join(rootDir, "rss-seen.json") }
func rssStatePath() string { return filepath.Join(rootDir, "rss-state.json") }
func rssLoginPath() string { return filepath.Join(rootDir, "transmission-login") }

func (e *rssEngine) load() {
	if e.loaded {
		return
	}
	e.loaded = true
	e.state, e.seen = map[string]*FeedState{}, map[string]int64{}
	if b, err := os.ReadFile(rssFeedsPath()); err == nil {
		_ = json.Unmarshal(b, &e.feeds)
	}
	if b, err := os.ReadFile(rssSeenPath()); err == nil {
		_ = json.Unmarshal(b, &e.seen)
	}
	if b, err := os.ReadFile(rssStatePath()); err == nil {
		_ = json.Unmarshal(b, &e.state)
	}
	if e.state == nil {
		e.state = map[string]*FeedState{}
	}
}

func (e *rssEngine) saveFeeds() error {
	b, _ := json.MarshalIndent(e.feeds, "", "  ")
	uid, gid := varOwner()
	return writeFileAtomic(rssFeedsPath(), append(b, '\n'), 0600, uid, gid)
}

func (e *rssEngine) saveSeen() {
	e.seenSaved, e.seenDirty = time.Now(), false
	// Keep 90 days, at most 20000 entries.
	cut := time.Now().AddDate(0, 0, -90).Unix()
	for k, t := range e.seen {
		if t < cut {
			delete(e.seen, k)
		}
	}
	if len(e.seen) > 20000 {
		type kv struct {
			k string
			t int64
		}
		var all []kv
		for k, t := range e.seen {
			all = append(all, kv{k, t})
		}
		sort.Slice(all, func(i, j int) bool { return all[i].t > all[j].t })
		e.seen = map[string]int64{}
		for _, x := range all[:20000] {
			e.seen[x.k] = x.t
		}
	}
	b, _ := json.Marshal(e.seen)
	_ = os.MkdirAll(rootDir, 0700)
	_ = writeFileAtomic(rssSeenPath(), b, 0600, 0, 0)
	b, _ = json.Marshal(e.state)
	_ = writeFileAtomic(rssStatePath(), b, 0600, 0, 0)
}

// --- matching ---------------------------------------------------------------

// matcher: words that must all appear (case-insensitive), or /regexp/.
func matcher(rule string) (func(string) bool, error) {
	rule = strings.TrimSpace(rule)
	if rule == "" {
		return nil, nil
	}
	if len(rule) > 2 && strings.HasPrefix(rule, "/") && strings.HasSuffix(rule, "/") {
		re, err := regexp.Compile("(?i)" + rule[1:len(rule)-1])
		if err != nil {
			return nil, fmt.Errorf("the expression %s doesn't work: %v", rule, err)
		}
		return re.MatchString, nil
	}
	words := strings.Fields(strings.ToLower(rule))
	return func(t string) bool {
		t = strings.ToLower(t)
		for _, w := range words {
			if !strings.Contains(t, w) {
				return false
			}
		}
		return true
	}, nil
}

func (f Feed) matches(title string) (bool, error) {
	inc, err := matcher(f.Include)
	if err != nil {
		return false, err
	}
	exc, err := matcher(f.Exclude)
	if err != nil {
		return false, err
	}
	// Exclude takes any of its words, not all of them.
	if exc != nil && !strings.HasPrefix(strings.TrimSpace(f.Exclude), "/") {
		for _, w := range strings.Fields(strings.ToLower(f.Exclude)) {
			if strings.Contains(strings.ToLower(title), w) {
				return false, nil
			}
		}
		exc = nil
	}
	if exc != nil && exc(title) {
		return false, nil
	}
	return inc == nil || inc(title), nil
}

// --- reading feeds ----------------------------------------------------------

type xmlFeed struct {
	Channel struct {
		Items []struct {
			Title     string `xml:"title"`
			Link      string `xml:"link"`
			GUID      string `xml:"guid"`
			PubDate   string `xml:"pubDate"`
			Magnet    string `xml:"magnetURI"` // torrent:magnetURI
			Enclosure struct {
				URL  string `xml:"url,attr"`
				Type string `xml:"type,attr"`
			} `xml:"enclosure"`
		} `xml:"item"`
	} `xml:"channel"`
	Entries []struct { // Atom
		Title string `xml:"title"`
		ID    string `xml:"id"`
		Links []struct {
			Href string `xml:"href,attr"`
			Type string `xml:"type,attr"`
			Rel  string `xml:"rel,attr"`
		} `xml:"link"`
		Updated string `xml:"updated"`
	} `xml:"entry"`
}

func fetchFeed(raw string) ([]Item, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("use the feed's full address, starting with https://")
	}
	c := &http.Client{Timeout: 30 * time.Second}
	req, _ := http.NewRequest("GET", u.String(), nil)
	req.Header.Set("User-Agent", "NordVPN-Transmission RSS")
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("couldn't read the feed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("the feed's site reported an error (%d)", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 10<<20))
	if err != nil {
		return nil, err
	}
	return parseFeed(b)
}

func parseFeed(b []byte) ([]Item, error) {
	var f xmlFeed
	dec := xml.NewDecoder(bytes.NewReader(b))
	dec.Strict = false
	dec.CharsetReader = func(_ string, r io.Reader) (io.Reader, error) { return r, nil }
	if err := dec.Decode(&f); err != nil {
		return nil, fmt.Errorf("that isn't an RSS or Atom feed (%v)", err)
	}
	var out []Item
	for _, it := range f.Channel.Items {
		link := firstOf(it.Magnet, torrentLink(it.Enclosure.URL, it.Enclosure.Type), it.Link)
		if strings.HasPrefix(it.Link, "magnet:") {
			link = it.Link
		}
		d, _ := parseDate(it.PubDate)
		out = append(out, Item{Title: strings.TrimSpace(it.Title), Link: strings.TrimSpace(link), GUID: firstOf(it.GUID, link, it.Title), Date: d})
	}
	for _, en := range f.Entries {
		var link string
		for _, l := range en.Links {
			if strings.HasPrefix(l.Href, "magnet:") || l.Type == "application/x-bittorrent" || l.Rel == "enclosure" {
				link = l.Href
				break
			}
		}
		if link == "" && len(en.Links) > 0 {
			link = en.Links[0].Href
		}
		d, _ := time.Parse(time.RFC3339, en.Updated)
		out = append(out, Item{Title: strings.TrimSpace(en.Title), Link: link, GUID: firstOf(en.ID, link, en.Title), Date: d})
	}
	return out, nil
}

func torrentLink(u, typ string) string {
	if typ == "application/x-bittorrent" || strings.HasSuffix(strings.ToLower(u), ".torrent") || strings.HasPrefix(u, "magnet:") {
		return u
	}
	return ""
}

func firstOf(v ...string) string {
	for _, s := range v {
		if strings.TrimSpace(s) != "" {
			return strings.TrimSpace(s)
		}
	}
	return ""
}

func parseDate(s string) (time.Time, error) {
	for _, f := range []string{time.RFC1123Z, time.RFC1123, time.RFC3339, "Mon, 2 Jan 2006 15:04:05 -0700", "Mon, 2 Jan 2006 15:04:05 MST"} {
		if t, err := time.Parse(f, strings.TrimSpace(s)); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("no date")
}

// --- adding to Transmission -------------------------------------------------

// transmissionLogin returns the stored "Basic ..." header, or "".
func transmissionLogin() string {
	b, err := os.ReadFile(rssLoginPath())
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func saveTransmissionLogin(user, pass string) error {
	_ = os.MkdirAll(rootDir, 0700)
	if user == "" && pass == "" {
		_ = os.Remove(rssLoginPath())
		return nil
	}
	h := "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+pass))
	return writeFileAtomic(rssLoginPath(), []byte(h+"\n"), 0600, 0, 0)
}

// rpcCall makes one Transmission RPC call with the stored login.
func (d *daemon) rpcCall(method string, args any, auth string) (map[string]any, error) {
	var out map[string]any
	err := d.rpcInto(method, args, auth, &out)
	return out, err
}

// rpcInto decodes the answer's arguments straight into out (a struct for
// the large torrent lists: one pass, no generic maps in between).
func (d *daemon) rpcInto(method string, args any, auth string, into any) error {
	rpc := d.rpcURL()
	if rpc == "" {
		return errors.New("Transmission isn't running")
	}
	body, _ := json.Marshal(map[string]any{"method": method, "arguments": args})
	// Transmission's session id is kept between calls, so a call is one
	// request instead of two (the first is otherwise always refused with 409).
	sid := rpcSession.get(rpc)
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest("POST", rpc, bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		if sid != "" {
			req.Header.Set("X-Transmission-Session-Id", sid)
		}
		resp, err := rpcClient.Do(req)
		if err != nil {
			return err
		}
		switch resp.StatusCode {
		case 409:
			sid = resp.Header.Get("X-Transmission-Session-Id")
			rpcSession.set(rpc, sid)
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
			resp.Body.Close()
			continue
		case 401:
			resp.Body.Close()
			return errors.New("Transmission didn't accept the login saved on the NAS; enter it again (Settings → On the NAS → RSS feeds → Transmission login)")
		case 200:
			// Decoded as it arrives: a list of 10,000 torrents is never held
			// twice in memory, and has no size limit to be cut at.
			err := decodeRPC(resp.Body, into)
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10)) // so the connection is reused
			resp.Body.Close()
			return err
		default:
			resp.Body.Close()
			return fmt.Errorf("Transmission reported an error (%d)", resp.StatusCode)
		}
	}
	return errors.New("Transmission kept asking for a new session")
}

// rpcClient: one client, so connections to Transmission are reused.
var rpcClient = &http.Client{Timeout: 60 * time.Second}

type rpcSessionT struct {
	sync.Mutex
	url, id string
}

var rpcSession rpcSessionT

func (s *rpcSessionT) get(url string) string {
	s.Lock()
	defer s.Unlock()
	if s.url != url {
		return ""
	}
	return s.id
}

func (s *rpcSessionT) set(url, id string) {
	s.Lock()
	s.url, s.id = url, id
	s.Unlock()
}

// decodeRPC reads {"result": …, "arguments": {…}} in one pass, with the
// arguments decoded straight into `into`.
func decodeRPC(r io.Reader, into any) error {
	dec := json.NewDecoder(r)
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return errors.New("Transmission's answer couldn't be read")
	}
	result := ""
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return err
		}
		switch t {
		case "result":
			if err := dec.Decode(&result); err != nil {
				return err
			}
		case "arguments":
			if into == nil {
				var skip json.RawMessage
				if err := dec.Decode(&skip); err != nil {
					return err
				}
			} else if err := dec.Decode(into); err != nil {
				return err
			}
		default:
			var skip json.RawMessage
			if err := dec.Decode(&skip); err != nil {
				return err
			}
		}
	}
	if result != "success" {
		if result == "" {
			result = "Transmission's answer couldn't be read"
		}
		return errors.New(result)
	}
	return nil
}

func (d *daemon) addTorrent(link, dir string) (string, error) {
	args := map[string]any{"filename": link}
	if dir != "" {
		args["download-dir"] = dir
	}
	out, err := d.rpcCall("torrent-add", args, transmissionLogin())
	if err != nil {
		return "", err
	}
	for _, k := range []string{"torrent-added", "torrent-duplicate"} {
		if t, ok := out[k].(map[string]any); ok {
			name, _ := t["name"].(string)
			return name, nil
		}
	}
	return "", nil
}

// --- the loop ---------------------------------------------------------------

func (e *rssEngine) check(d *daemon, force bool) {
	defer func() {
		e.mu.Lock()
		if e.seenDirty && time.Since(e.seenSaved) >= time.Hour {
			e.saveSeen()
		}
		e.mu.Unlock()
	}()
	e.mu.Lock()
	e.load()
	feeds := append([]Feed(nil), e.feeds...)
	e.mu.Unlock()
	for _, f := range feeds {
		if !f.Enabled { // "check now" skips the wait, never the off switch
			continue
		}
		e.mu.Lock()
		st := e.state[f.ID]
		if st == nil {
			st = &FeedState{}
			e.state[f.ID] = st
		}
		every := time.Duration(f.Interval) * time.Minute
		if every < 5*time.Minute {
			every = 15 * time.Minute
		}
		due := force || time.Since(st.Checked) >= every
		e.mu.Unlock()
		if !due {
			continue
		}
		items, err := fetchFeed(f.URL)
		e.mu.Lock()
		st.Checked = time.Now()
		// Files are written only when something changed: a check that found
		// nothing new doesn't touch the disk.
		oldErr := st.Error
		st.Error = ""
		if err != nil {
			st.Error = err.Error()
			if st.Error != oldErr {
				e.saveSeen()
			}
			e.mu.Unlock()
			continue
		}
		changed := oldErr != "" || st.Items != len(items)
		st.Items = len(items)
		// First look at a feed: what's there now counts as seen. The marker
		// is refreshed daily so the 90-day pruning keeps it.
		marked, known := e.seen[f.ID+"|"]
		first := !known
		if first || time.Since(time.Unix(marked, 0)) > 24*time.Hour {
			e.seen[f.ID+"|"] = time.Now().Unix()
			changed = true
		}
		var todo []Item
		for _, it := range items {
			key := f.ID + "|" + it.GUID
			if _, ok := e.seen[key]; ok {
				continue
			}
			e.seen[key] = time.Now().Unix()
			changed = true
			if first {
				continue
			}
			if ok, _ := f.matches(it.Title); ok && it.Link != "" {
				todo = append(todo, it)
			}
		}
		if len(e.tries) > 0 { // items that left the feed
			cur := map[string]bool{}
			for _, it := range items {
				cur[f.ID+"|"+it.GUID] = true
			}
			for k := range e.tries {
				if strings.HasPrefix(k, f.ID+"|") && !cur[k] {
					delete(e.tries, k)
				}
			}
		}
		e.mu.Unlock()
		var added []Item
		for i, it := range todo {
			name, err := d.addTorrent(it.Link, f.DownloadDir)
			whole := err != nil && transmissionRefusing(d, err)
			e.mu.Lock()
			if err != nil {
				st.Error = err.Error()
				if whole {
					// Transmission can't take anything now: this one and the
					// ones after it are tried again next time.
					for _, rest := range todo[i:] {
						delete(e.seen, f.ID+"|"+rest.GUID)
					}
					e.mu.Unlock()
					break
				}
				// This item only (a dead link, a broken file): tried again a
				// few times, without holding up the others.
				key := f.ID + "|" + it.GUID
				if e.tries == nil {
					e.tries = map[string]int{}
				}
				if e.tries[key]++; e.tries[key] < 5 {
					delete(e.seen, key)
				} else {
					delete(e.tries, key)
					log.Printf("RSS %s: gave up on %s: %v", f.Name, it.Title, err)
				}
				e.mu.Unlock()
				continue
			}
			delete(e.tries, f.ID+"|"+it.GUID)
			added = append(added, it)
			st.Added++
			st.LastAdded, st.LastAt = firstOf(name, it.Title), time.Now()
			e.mu.Unlock()
			log.Printf("RSS %s: added %s", f.Name, it.Title)
			cfg, _ := loadConfig()
			go logNotify(cfg, "download", "Added from "+f.Name, it.Title)
		}
		// Something added: saved now. Only new items seen (most feeds, most
		// checks): saved with the next hourly save, so a feed that changes
		// all the time doesn't keep the disks awake.
		todo = added
		e.mu.Lock()
		if len(todo) > 0 || (changed && time.Since(e.seenSaved) >= time.Hour) {
			e.saveSeen()
		} else if changed {
			e.seenDirty = true
		}
		e.mu.Unlock()
	}
}

// transmissionRefusing: the error is Transmission's as a whole (not running,
// the login refused or locked out, an address it won't take), not this one
// link's.
func transmissionRefusing(d *daemon, err error) bool {
	e := err.Error()
	if strings.Contains(e, "reported an error (") || strings.Contains(e, "new session") || strings.Contains(e, "login") || strings.Contains(e, "isn't running") {
		return true
	}
	rpc := d.rpcURL()
	return rpc == "" || !transmissionUp(rpc)
}

func (d *daemon) runRSS() {
	wait := 20 * time.Second // let Transmission start first
	for {
		select {
		case <-rss.kick:
			rss.check(d, true)
		case <-time.After(wait):
			rss.check(d, false)
		}
		wait = time.Minute
	}
}

// --- API ----------------------------------------------------------------------

var feedIDRe = regexp.MustCompile(`^[a-z0-9]{1,16}$`)

func validFeed(f *Feed) error {
	f.Name, f.URL = strings.TrimSpace(f.Name), strings.TrimSpace(f.URL)
	if !feedIDRe.MatchString(f.ID) {
		return errors.New("bad feed id")
	}
	u, err := url.Parse(f.URL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		if f.Name != "" {
			return fmt.Errorf("%s: use the feed's full address, starting with https://", f.Name)
		}
		return errors.New("Use the feed's full address, starting with https://")
	}
	if f.Name == "" {
		f.Name = u.Host
	}
	if _, err := f.matches("x"); err != nil {
		return err
	}
	if f.DownloadDir != "" && !strings.HasPrefix(f.DownloadDir, "/") {
		return errors.New("the download folder must be a full path, like /volume1/downloads")
	}
	if f.Interval == 0 {
		f.Interval = 15
	}
	if f.Interval < 5 || f.Interval > 1440 {
		return errors.New("check a feed every 5 to 1440 minutes")
	}
	return nil
}

func (e *rssEngine) setFeeds(f []Feed) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.load()
	old := e.feeds
	e.feeds = f
	if err := e.saveFeeds(); err != nil {
		e.feeds = old
		return err
	}
	keep := map[string]bool{}
	for _, x := range f {
		keep[x.ID] = true
	}
	for id := range e.state {
		if !keep[id] {
			delete(e.state, id)
		}
	}
	for k := range e.seen {
		if i := strings.IndexByte(k, '|'); i > 0 && !keep[k[:i]] {
			delete(e.seen, k)
		}
	}
	return nil
}

func (e *rssEngine) poke() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

type rssView struct {
	Feeds []Feed                `json:"feeds"`
	State map[string]*FeedState `json:"state"`
	Login bool                  `json:"login"`
}

func (e *rssEngine) snapshot() rssView {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.load()
	v := rssView{Feeds: append([]Feed{}, e.feeds...), State: map[string]*FeedState{}, Login: transmissionLogin() != ""}
	for k, s := range e.state {
		c := *s
		v.State[k] = &c
	}
	return v
}
