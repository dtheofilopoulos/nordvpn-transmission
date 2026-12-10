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
}

func (d *daemon) torrentsFull(ids []int, fields ...string) ([]trFull, error) {
	args := map[string]any{"fields": fields}
	if ids != nil {
		args["ids"] = ids
	}
	out, err := d.rpcCall("torrent-get", args, transmissionLogin())
	if err != nil {
		return nil, err
	}
	var list []trFull
	err = remarshal(out["torrents"], &list)
	return list, err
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
func (e *autoEngine) deadRound(d *daemon, deleteData, preview bool) ([]map[string]any, error) {
	list, err := d.torrentsFull(nil, "id", "hashString", "name", "downloadDir", "error", "errorString", "trackerStats", "status")
	if err != nil {
		return nil, err
	}
	shared := map[string]int{}
	for _, t := range list {
		shared[cleanDir(t.DownloadDir)+"/"+t.Name]++
	}
	out := []map[string]any{}
	removed := 0
	for _, t := range list {
		why := deadReason(t)
		if why == "" {
			continue
		}
		withData := deleteData && shared[cleanDir(t.DownloadDir)+"/"+t.Name] == 1
		out = append(out, map[string]any{"id": t.ID, "name": t.Name, "why": why, "delete_data": withData})
		if preview {
			continue
		}
		_, err := d.rpcCall("torrent-remove", map[string]any{"ids": []int{t.ID}, "delete-local-data": withData}, transmissionLogin())
		e.mu.Lock()
		if err != nil {
			e.event("error", fmt.Sprintf("couldn't remove %s: %v", t.Name, err))
		} else {
			removed++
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
}

func (e *autoEngine) stallRound(d *daemon, hours int) {
	list, err := d.torrentsFull(nil, "id", "hashString", "name", "status", "percentDone", "downloadedEver", "labels")
	if err != nil {
		return
	}
	now := time.Now()
	seen := map[string]bool{}
	var stuck []trFull
	e.mu.Lock()
	if e.stall == nil {
		e.stall = map[string]*stallMark{}
	}
	for _, t := range list {
		if t.Status != 4 || t.PercentDone >= 1 { // only downloading ones
			continue
		}
		seen[t.Hash] = true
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

func (e *autoEngine) trackerRound(d *daemon, rules []TrackerRule) {
	list, err := d.torrentsFull(nil, "id", "hashString", "name", "labels", "trackerStats")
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
func (e *autoEngine) crossRound(d *daemon) {
	list, err := d.torrentsFull(nil, "id", "hashString", "name", "percentDone", "leftUntilDone", "status", "doneDate")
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
		_, done := e.crossed[t.Hash]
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

// crossSeed searches the indexers for other copies of a torrent with exactly
// the same files and adds them, seeding from the files already here.
func (e *autoEngine) crossSeed(d *daemon, id int) (added int, err error) {
	ts, err := d.torrentsFull([]int{id}, "id", "hashString", "name", "downloadDir", "labels", "files", "totalSize")
	if err != nil || len(ts) == 0 {
		return 0, fmt.Errorf("torrent not found")
	}
	t := ts[0]
	defer func() {
		e.mu.Lock()
		if e.crossed == nil {
			e.crossed = map[string]int64{}
		}
		e.crossed[t.Hash] = time.Now().Unix()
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
		out, err := d.rpcCall("torrent-add", map[string]any{
			"metainfo": base64.StdEncoding.EncodeToString(b), "download-dir": t.DownloadDir, "labels": labels,
		}, transmissionLogin())
		if err != nil {
			continue
		}
		if a, ok := out["torrent-added"].(map[string]any); ok {
			if nid, ok := a["id"].(float64); ok {
				_, _ = d.rpcCall("torrent-verify", map[string]any{"ids": []int{int(nid)}}, transmissionLogin())
			}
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

func (e *autoEngine) extraRound(d *daemon, cfg AutoConfig) {
	if cfg.DeadOn {
		_, _ = e.deadRound(d, cfg.DeadData, false)
	}
	if cfg.StallOn {
		h := cfg.StallHours
		if h <= 0 {
			h = 6
		}
		e.stallRound(d, h)
	}
	if len(cfg.TrackerRules) > 0 {
		e.trackerRound(d, cfg.TrackerRules)
	}
	if cfg.CrossSeed && cfg.SearchKind != "" {
		e.crossRound(d)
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
