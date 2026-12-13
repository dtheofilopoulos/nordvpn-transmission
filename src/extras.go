package main

// More automation, run with the rest every 10 minutes:
//   - dead torrents: the tracker says it no longer knows the torrent
//   - stuck downloads: no progress for hours; Radarr's or Sonarr's are
//     swapped for another release
//   - tracker rules: a label and seeding goals by tracker
//   - cross-seed: the same release on another indexer, seeded from the
//     files already here
// and the file checks they need (hard links, paths inside a container).

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// hostPath turns a path as Transmission sees it into one the helper can
// open (through /proc/<pid>/root, which also works for a container).
func (d *daemon) hostPath(p string) string {
	d.mu.Lock()
	t := d.tr
	d.mu.Unlock()
	if t == nil || t.PID <= 0 {
		return p
	}
	return fmt.Sprintf("/proc/%d/root%s", t.PID, filepath.Clean("/"+p))
}

type trFile struct {
	Name   string `json:"name"`
	Length int64  `json:"length"`
}

type trTracker struct {
	Announce string `json:"announce"`
	Host     string `json:"host"`
	Result   string `json:"lastAnnounceResult"`
	OK       bool   `json:"lastAnnounceSucceeded"`
	Tried    bool   `json:"hasAnnounced"`
}

type trFull struct {
	trTorrent
	Error          int         `json:"error"`
	ErrorString    string      `json:"errorString"`
	DownloadedEver int64       `json:"downloadedEver"`
	TotalSize      int64       `json:"totalSize"`
	AddedDate      int64       `json:"addedDate"`
	Files          []trFile    `json:"files"`
	Trackers       []trTracker `json:"trackerStats"`
	TorrentFile    string      `json:"torrentFile"`
	MagnetLink     string      `json:"magnetLink"`
}

// torrentsFullIDs: the same, for torrents given by info hash.
func (d *daemon) torrentsFullIDs(hashes []string, fields ...string) ([]trFull, error) {
	if len(hashes) == 0 {
		return nil, nil
	}
	var out struct {
		Torrents []trFull `json:"torrents"`
	}
	err := d.rpcInto("torrent-get", map[string]any{"fields": fields, "ids": hashes}, transmissionLogin(), &out)
	return out.Torrents, err
}

func (d *daemon) torrentsFull(ids []int, fields ...string) ([]trFull, error) {
	args := map[string]any{"fields": fields}
	if ids != nil {
		args["ids"] = ids
	}
	var out struct {
		Torrents []trFull `json:"torrents"`
	}
	err := d.rpcInto("torrent-get", args, transmissionLogin(), &out)
	return out.Torrents, err
}

// hasLinks: whether any of a torrent's files has another hard link, that is,
// is also in a library (Radarr, Sonarr and Jellyfin setups link rather than
// copy). Files that can't be read count as linked, so nothing is deleted on
// a guess.
func (d *daemon) hasLinks(t trFull) bool {
	if len(t.Files) == 0 {
		return true
	}
	for _, f := range t.Files {
		var st syscall.Stat_t
		if err := syscall.Stat(d.hostPath(filepath.Join(t.DownloadDir, f.Name)), &st); err != nil {
			return true
		}
		if st.Nlink > 1 {
			return true
		}
	}
	return false
}

// --- dead torrents -----------------------------------------------------------

// What trackers say when a torrent was deleted from the site.
var deadRe = regexp.MustCompile(`(?i)unregistered|not registered|torrent not found|torrent does not exist|unknown torrent|info ?hash not found|torrent has been (deleted|nuked)|trumped|dupe|torrent (is )?not (authorized|allowed)`)

// How long a torrent must stay dead before it is removed, and how many may
// be dead at once before removal is put on hold.
const (
	deadWait      = 24 * time.Hour
	deadMaxAtOnce = 5
)

// deadReason: why a torrent is dead, or "".
func deadReason(t trFull) string {
	if len(t.Trackers) == 0 {
		if t.Error == 2 && deadRe.MatchString(t.ErrorString) {
			return t.ErrorString
		}
		return ""
	}
	why := ""
	for _, tr := range t.Trackers {
		if !tr.Tried {
			return "" // not every tracker has answered yet
		}
		if tr.OK || !deadRe.MatchString(tr.Result) {
			return "" // one tracker still knows it
		}
		why = tr.Result
	}
	return why
}

// deadRound removes dead torrents (or, with preview, lists them). A torrent
// whose files another torrent also uses (cross-seeding) never takes its
// files with it.
func (e *autoEngine) deadRound(d *daemon, deleteData, preview bool, lists ...*roundList) ([]map[string]any, error) {
	list, err := listOr(d, lists, "id", "hashString", "name", "downloadDir", "error", "errorString", "trackerStats", "status")
	if err != nil {
		return nil, err
	}
	shared := map[string]int{}
	for _, t := range list {
		shared[cleanDir(t.DownloadDir)+"/"+t.Name]++
	}
	// A tracker that is down or moving can call everything "unregistered"
	// for a while. So a torrent has to stay dead for a day before it goes,
	// and when a large part of the list turns dead at once nothing is
	// removed until that clears.
	now := time.Now().Unix()
	type deadOne struct {
		t   trFull
		why string
	}
	var dead []deadOne
	for _, t := range list {
		if why := deadReason(t); why != "" {
			dead = append(dead, deadOne{t, why})
		}
	}
	e.mu.Lock()
	// A preview only looks: the day of waiting is counted by the rounds
	// that run while removal is switched on, and saved as it changes.
	since := map[string]int64{}
	for _, x := range dead {
		since[x.t.Hash] = e.deadSince[x.t.Hash]
		if since[x.t.Hash] == 0 {
			since[x.t.Hash] = now
		}
	}
	if !preview {
		changed := len(since) != len(e.deadSince)
		for h, t := range since {
			changed = changed || e.deadSince[h] != t
		}
		if changed { // new ones, and ones the tracker knows again or that are gone
			e.deadSince = since
			e.saveState()
		}
	}
	held := len(dead) > deadMaxAtOnce && len(dead)*5 > len(list)
	if held && !e.deadHeld && !preview {
		e.event("dead", fmt.Sprintf("%d torrents look removed from their trackers at once. That is usually the tracker having trouble, so nothing was removed; this is checked again on its own.", len(dead)))
		c, _ := loadConfig()
		go logNotify(c, "download", "Cleanup on hold", fmt.Sprintf("%d torrents look removed from their trackers at once, so nothing was removed.", len(dead)))
	}
	if !preview {
		e.deadHeld = held
	}
	e.mu.Unlock()
	out := []map[string]any{}
	removed := 0
	for _, x := range dead {
		t, why := x.t, x.why
		wait := int64(deadWait/time.Second) - (now - since[t.Hash])
		key := cleanDir(t.DownloadDir) + "/" + t.Name
		withData := deleteData && shared[key] == 1
		row := map[string]any{"id": t.ID, "name": t.Name, "why": why, "delete_data": withData, "held": held}
		if wait > 0 {
			row["wait_hours"] = int((wait + 3599) / 3600)
		}
		out = append(out, row)
		if preview || held || wait > 0 {
			continue
		}
		e.keepRemoved(d, t.ID, "the tracker no longer has it", withData)
		_, err := d.rpcCall("torrent-remove", map[string]any{"ids": []int{t.ID}, "delete-local-data": withData}, transmissionLogin())
		e.mu.Lock()
		if err != nil {
			e.forgetRemoved(t.Hash)
			e.event("error", fmt.Sprintf("couldn't remove %s: %v", t.Name, err))
		} else {
			removed++
			shared[key]-- // the last of them takes the files
			delete(e.deadSince, t.Hash)
			if len(lists) > 0 && lists[0] != nil { // the round's other jobs no longer see it
				lists[0].list = slices.DeleteFunc(lists[0].list, func(x trFull) bool { return x.Hash == t.Hash })
			}
			e.event("dead", fmt.Sprintf("%s removed: the tracker no longer has it (%s)", t.Name, why))
		}
		e.mu.Unlock()
	}
	if removed > 0 {
		e.mu.Lock()
		e.saveState()
		e.mu.Unlock()
		c, _ := loadConfig()
		go logNotify(c, "download", "Cleanup", fmt.Sprintf("%d torrent(s) the tracker no longer has were removed", removed))
	}
	return out, nil
}

// --- stuck downloads ----------------------------------------------------------

type stallMark struct {
	Bytes int64
	Since time.Time
	Done  bool // already dealt with
	Held  bool // held once with many others: replaced if still stuck next time
}

func (e *autoEngine) stallRound(d *daemon, hours int, lists ...*roundList) {
	list, err := listOr(d, lists, "id", "hashString", "name", "status", "percentDone", "downloadedEver", "labels")
	if err != nil {
		return
	}
	now := time.Now()
	// No connection (the VPN down, the kill switch holding): nothing can
	// download, and that says nothing about the torrents. The hours start
	// again once it's back.
	var offline bool
	if d != nil {
		d.mu.Lock()
		offline = d.snap.Enabled && !d.snap.Secure
		d.mu.Unlock()
	}
	seen := map[string]bool{}
	var stuck []trFull
	e.mu.Lock()
	if e.stall == nil {
		e.stall = map[string]*stallMark{}
	}
	if offline {
		for _, m := range e.stall {
			m.Since = now
		}
		e.mu.Unlock()
		return
	}
	downloading := 0
	for _, t := range list {
		if t.Status != 4 || t.PercentDone >= 1 { // only downloading ones
			continue
		}
		seen[t.Hash] = true
		downloading++
		m := e.stall[t.Hash]
		if m == nil || t.DownloadedEver != m.Bytes {
			e.stall[t.Hash] = &stallMark{Bytes: t.DownloadedEver, Since: now}
			continue
		}
		if !m.Done && now.Sub(m.Since) >= time.Duration(hours)*time.Hour {
			m.Done = true
			stuck = append(stuck, t)
		}
	}
	for h := range e.stall {
		if !seen[h] {
			delete(e.stall, h)
		}
	}
	// Most downloads stuck at once: the connection or the trackers, not the
	// releases. Nothing is replaced; they are looked at again later.
	fresh := 0
	for _, t := range stuck {
		if m := e.stall[t.Hash]; m != nil && !m.Held {
			fresh++
		}
	}
	if fresh > 3 && len(stuck)*2 > downloading {
		// Held once; those held before and still stuck are replaced now.
		var again []trFull
		for _, t := range stuck {
			if m := e.stall[t.Hash]; m != nil && !m.Held {
				m.Done, m.Since, m.Held = false, now, true
			} else {
				again = append(again, t)
			}
		}
		e.event("stalled", fmt.Sprintf("%d downloads made no progress at once: that is usually the connection, so they get more time", fresh))
		e.saveState()
		stuck = again
	}
	e.mu.Unlock()
	for _, t := range stuck {
		app, err := e.arrReplace(t.Hash)
		e.mu.Lock()
		switch {
		case err != nil:
			e.event("error", fmt.Sprintf("%s is stuck, and %s couldn't replace it: %v", t.Name, app, err))
		case app != "":
			e.event("stalled", fmt.Sprintf("%s made no progress for %d hours: %s is getting another release", t.Name, hours, app))
		default:
			e.event("stalled", fmt.Sprintf("%s made no progress for %d hours", t.Name, hours))
		}
		e.saveState()
		e.mu.Unlock()
		c, _ := loadConfig()
		msg := fmt.Sprintf("No progress for %d hours.", hours)
		if app != "" && err == nil {
			msg += " " + app + " is looking for another release."
		}
		go logNotify(c, "download", "Download stuck", t.Name+": "+msg)
	}
}

// arrReplace: when Radarr or Sonarr sent this torrent, remove it from their
// queue with the release blocklisted, so they search for another one.
// It answers with the app's name, or "" when neither sent it.
func (e *autoEngine) arrReplace(hash string) (string, error) {
	for _, app := range []string{"radarr", "sonarr"} {
		c, err := e.arrConn(app)
		if err != nil {
			continue
		}
		var q struct {
			Records []struct {
				ID         int    `json:"id"`
				DownloadID string `json:"downloadId"`
			} `json:"records"`
		}
		if err := c.do("GET", "/api/v3/queue?pageSize=1000", nil, &q); err != nil {
			continue
		}
		for _, r := range q.Records {
			if strings.EqualFold(r.DownloadID, hash) {
				err := c.do("DELETE", fmt.Sprintf("/api/v3/queue/%d?removeFromClient=true&blocklist=true&skipRedownload=false", r.ID), nil, nil)
				return arrName[app], err
			}
		}
	}
	return "", nil
}

// --- tracker rules ---------------------------------------------------------------

func trackerHosts(t trFull) []string {
	var out []string
	for _, tr := range t.Trackers {
		h := strings.ToLower(tr.Host)
		if u, err := url.Parse(tr.Announce); err == nil && u.Host != "" {
			h = strings.ToLower(u.Host)
		}
		out = append(out, h)
	}
	return out
}

func (e *autoEngine) trackerRound(d *daemon, rules []TrackerRule, lists ...*roundList) {
	list, err := listOr(d, lists, "id", "hashString", "name", "labels", "trackerStats")
	if err != nil {
		return
	}
	changed := false
	for _, t := range list {
		e.mu.Lock()
		if e.tracked == nil {
			e.tracked = map[string]int64{}
		}
		_, done := e.tracked[t.Hash]
		e.mu.Unlock()
		if done || len(t.Trackers) == 0 {
			continue
		}
		hosts := strings.Join(trackerHosts(t), " ")
		for _, r := range rules {
			if !strings.Contains(hosts, r.Match) {
				continue
			}
			args := map[string]any{"ids": []int{t.ID}}
			if r.Label != "" && !hasLabel(t.trTorrent, r.Label) {
				args["labels"] = append(append([]string{}, t.Labels...), r.Label)
			}
			if r.Ratio > 0 {
				args["seedRatioLimit"], args["seedRatioMode"] = r.Ratio, 1
			}
			if r.IdleMins > 0 {
				args["seedIdleLimit"], args["seedIdleMode"] = r.IdleMins, 1
			}
			if r.UpLimitKB > 0 {
				args["uploadLimit"], args["uploadLimited"] = r.UpLimitKB, true
			}
			_, err := d.rpcCall("torrent-set", args, transmissionLogin())
			e.mu.Lock()
			if err != nil {
				e.event("error", fmt.Sprintf("tracker rule for %s: %v", t.Name, err))
			} else {
				e.tracked[t.Hash] = time.Now().Unix()
				changed = true
			}
			e.mu.Unlock()
			break
		}
	}
	if changed {
		e.mu.Lock()
		e.saveState()
		e.mu.Unlock()
	}
}

// --- cross-seed ------------------------------------------------------------------

// crossRound checks a few finished torrents not checked before.
func (e *autoEngine) crossRound(d *daemon, lists ...*roundList) {
	list, err := listOr(d, lists, "id", "hashString", "name", "percentDone", "leftUntilDone", "status", "doneDate")
	if err != nil {
		return
	}
	n := 0
	for _, t := range list {
		if !t.finished() {
			continue
		}
		e.mu.Lock()
		if e.crossed == nil {
			e.crossed = map[string]int64{}
		}
		at, done := e.crossed[t.Hash]
		if at < 0 { // the search failed: again once its hour is over
			done = time.Now().Unix() < -at
		}
		e.mu.Unlock()
		if done {
			continue
		}
		if n++; n > 3 { // a few per round: indexers have rate limits
			break
		}
		e.crossSeed(d, t.ID)
	}
}

// crossStart starts the cross-seeds whose check found every piece, and
// leaves the others paused with a note. A torrent that is neither being
// checked nor complete may simply not have been checked yet (the request
// was lost, Transmission restarted): it is sent for checking once more
// before it is given up on.
func (e *autoEngine) crossStart(d *daemon) {
	e.mu.Lock()
	n := len(e.crossWait)
	e.mu.Unlock()
	if n == 0 {
		return
	}
	e.mu.Lock()
	waiting := make([]string, 0, len(e.crossWait))
	for h := range e.crossWait {
		waiting = append(waiting, h)
	}
	e.mu.Unlock()
	// Only the ones waiting, every 20 seconds, not the whole list.
	list, err := d.torrentsFullIDs(waiting, "id", "hashString", "name", "status", "leftUntilDone")
	if err != nil {
		return
	}
	by := map[string]trFull{}
	for _, t := range list {
		by[strings.ToLower(t.Hash)] = t
	}
	now := time.Now().Unix()
	var start, verify []trFull
	e.mu.Lock()
	changed := false
	for h, at := range e.crossWait {
		t, ok := by[h]
		age := crossAge(now, at)
		switch {
		case !ok || age > 7*86400:
			delete(e.crossWait, h)
			changed = true
		case t.Status == 1 || t.Status == 2: // waiting to check, checking
		case t.LeftUntilDone == 0:
			start = append(start, t)
		case age < 60: // the check may not have been queued yet
		case at > 0:
			verify = append(verify, t)
			e.crossWait[h] = -now
			changed = true
		default:
			e.event("crossseed", t.Name+": the cross-seed's files turned out not to be identical, so it was left paused and nothing was written. Remove it from the list.")
			delete(e.crossWait, h)
			changed = true
		}
	}
	if changed {
		e.saveState()
	}
	e.mu.Unlock()
	for _, t := range verify {
		_, _ = d.rpcCall("torrent-verify", map[string]any{"ids": []int{t.ID}}, transmissionLogin())
	}
	if len(start) == 0 {
		return
	}
	ids := make([]int, len(start))
	for i, t := range start {
		ids[i] = t.ID
	}
	if _, err := d.rpcCall("torrent-start", map[string]any{"ids": ids}, transmissionLogin()); err != nil {
		return // still waiting: tried again next round
	}
	e.mu.Lock()
	for _, t := range start {
		delete(e.crossWait, strings.ToLower(t.Hash))
	}
	e.saveState()
	e.mu.Unlock()
}

// crossAge: how long a cross-seed has been waiting. A negative time marks
// one that was sent for checking a second time, counted from then.
func crossAge(now, at int64) int64 {
	if at < 0 {
		return now + at
	}
	return now - at
}

// crossSeed searches the indexers for other copies of a torrent with exactly
// the same files and adds them, seeding from the files already here.
func (e *autoEngine) crossSeed(d *daemon, id int) (added int, err error) {
	ts, err := d.torrentsFull([]int{id}, "id", "hashString", "name", "downloadDir", "labels", "files", "totalSize")
	if err != nil || len(ts) == 0 {
		return 0, fmt.Errorf("torrent not found")
	}
	t := ts[0]
	searched := false
	defer func() {
		e.mu.Lock()
		if e.crossed == nil {
			e.crossed = map[string]int64{}
		}
		e.crossed[t.Hash] = time.Now().Unix()
		if !searched { // a search that failed is tried again in an hour
			e.crossed[t.Hash] = -(time.Now().Unix() + 3600)
		}
		if added > 0 {
			e.event("crossseed", fmt.Sprintf("%s: %d cross-seed(s) added", t.Name, added))
		}
		e.saveState()
		e.mu.Unlock()
	}()
	results, err := e.search(t.Name)
	if err != nil {
		return 0, err
	}
	searched = true
	have := map[string]int64{}
	for _, f := range t.Files {
		have[f.Name] = f.Length
	}
	tried := 0
	for _, r := range results {
		if r.Size != t.TotalSize || strings.HasPrefix(r.Link, "magnet:") || r.Link == "" {
			continue
		}
		if tried++; tried > 8 {
			break
		}
		b, err := fetchTorrentFile(r.Link)
		if err != nil {
			continue
		}
		m, err := parseTorrent(b)
		if err != nil || strings.EqualFold(m.Hash, t.Hash) || len(m.Files) != len(have) {
			continue
		}
		same := true
		for _, f := range m.Files {
			if n, ok := have[f.Path]; !ok || n != f.Length {
				same = false
				break
			}
		}
		if !same {
			continue
		}
		labels := append(append([]string{}, t.Labels...), "cross-seed")
		// Added paused and checked first: it starts only when every piece is
		// already here, so nothing is ever written into the shared files.
		out, err := d.rpcCall("torrent-add", map[string]any{
			"metainfo": base64.StdEncoding.EncodeToString(b), "download-dir": t.DownloadDir, "labels": labels, "paused": true,
		}, transmissionLogin())
		if err != nil {
			continue
		}
		if a, ok := out["torrent-added"].(map[string]any); ok {
			if nid, ok := a["id"].(float64); ok {
				_, _ = d.rpcCall("torrent-verify", map[string]any{"ids": []int{int(nid)}}, transmissionLogin())
			}
			e.mu.Lock()
			if e.crossWait == nil {
				e.crossWait = map[string]int64{}
			}
			e.crossWait[strings.ToLower(m.Hash)] = time.Now().Unix()
			e.mu.Unlock()
			added++
		}
	}
	return added, nil
}

func fetchTorrentFile(link string) ([]byte, error) {
	c := &http.Client{Timeout: 30 * time.Second, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if strings.HasPrefix(req.URL.String(), "magnet:") || len(via) > 5 {
			return http.ErrUseLastResponse
		}
		return nil
	}}
	resp, err := c.Get(link)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil || !bytes.HasPrefix(b, []byte("d")) {
		return nil, errBencode
	}
	return b, nil
}

// --- the extra round -----------------------------------------------------------------

// roundList: the torrent list for one 10-minute round, fetched once with
// every field the round's jobs need (instead of once per job).
type roundList struct {
	fields []string
	list   []trFull
	err    error
	done   bool
}

func (r *roundList) want(fields ...string) {
	for _, f := range fields {
		if !slices.Contains(r.fields, f) {
			r.fields = append(r.fields, f)
		}
	}
}

// listOr: the round's shared list when there is one, else a fresh fetch.
func listOr(d *daemon, lists []*roundList, fields ...string) ([]trFull, error) {
	if len(lists) == 0 || lists[0] == nil {
		return d.torrentsFull(nil, fields...)
	}
	r := lists[0]
	if !r.done {
		r.want(fields...)
		r.list, r.err = d.torrentsFull(nil, r.fields...)
		r.done = true
	}
	return r.list, r.err
}

func (e *autoEngine) extraRound(d *daemon, cfg AutoConfig) {
	shared := &roundList{}
	shared.want("id", "hashString", "name", "status", "labels")
	if cfg.DeadOn {
		shared.want("downloadDir", "error", "errorString", "trackerStats")
	}
	if cfg.StallOn {
		shared.want("percentDone", "downloadedEver")
	}
	if len(cfg.TrackerRules) > 0 {
		shared.want("trackerStats")
	}
	if cfg.CrossSeed && cfg.SearchKind != "" {
		shared.want("percentDone", "leftUntilDone", "doneDate")
	}
	if cfg.DeadOn {
		_, _ = e.deadRound(d, cfg.DeadData, false, shared)
	} else {
		// Switched off: the day of waiting starts afresh when it is switched on.
		e.mu.Lock()
		if len(e.deadSince) > 0 || e.deadHeld {
			e.deadSince, e.deadHeld = nil, false
			e.saveState()
		}
		e.mu.Unlock()
	}
	if cfg.StallOn {
		h := cfg.StallHours
		if h <= 0 {
			h = 6
		}
		e.stallRound(d, h, shared)
	}
	if len(cfg.TrackerRules) > 0 {
		e.trackerRound(d, cfg.TrackerRules, shared)
	}
	if cfg.CrossSeed && cfg.SearchKind != "" {
		e.crossRound(d, shared)
	}
	e.backupRound(d, cfg)
}

func fileExists(p string) bool { _, err := os.Stat(p); return err == nil }

func remarshal(in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(b, out)
}
