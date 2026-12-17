package main

// Automation that runs on the NAS, so it works with every browser closed:
//
//   - Sorting: a finished download with a label moves to that label's folder
//     (Transmission moves it and keeps seeding from there), then Jellyfin is
//     asked to rescan its libraries.
//   - Streaming guard: while Jellyfin is playing something, Transmission
//     switches to its slow speeds (or pauses), and goes back afterwards.
//   - Cleanup: finished torrents are removed after a ratio or a number of days
//     of seeding, per label, optionally with their files.
//   - Usage: what Transmission downloaded and uploaded, per day.
//
// Settings are in varDir/automation.json; the Jellyfin and search keys in
// rootDir, readable by root only. Everything talks to Transmission with the
// login saved for RSS (if Transmission asks for one).

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

type SortRule struct {
	Label  string `json:"label"`
	Folder string `json:"folder"`
}

type CleanRule struct {
	Label      string  `json:"label"` // "" = any torrent
	Ratio      float64 `json:"ratio"` // 0 = not a condition
	Days       int     `json:"days"`  // days seeding; 0 = not a condition
	DeleteData bool    `json:"delete_data"`
	// Only once the files are no longer in the library: none of them has a
	// hard link elsewhere (Radarr, Sonarr or Jellyfin's copy was removed).
	Unlinked bool `json:"unlinked,omitempty"`
}

// TrackerRule labels a torrent from a tracker and sets its seeding goals.
type TrackerRule struct {
	Match     string  `json:"match"`               // part of the tracker's address, like "example.org"
	Label     string  `json:"label,omitempty"`     // added when missing
	Ratio     float64 `json:"ratio,omitempty"`     // stop seeding at this ratio (0 = Transmission's default)
	IdleMins  int     `json:"idle_mins,omitempty"` // stop after this long without uploading
	UpLimitKB int     `json:"up_kbps,omitempty"`   // upload limit in kB/s
}

type AutoConfig struct {
	SortOn     bool        `json:"sort_on"`
	Sort       []SortRule  `json:"sort"`
	JellyURL   string      `json:"jellyfin_url,omitempty"`
	Rescan     bool        `json:"jellyfin_rescan"`
	Guard      string      `json:"stream_guard,omitempty"` // "", "slow" or "pause"
	CleanOn    bool        `json:"cleanup_on"`
	Cleanup    []CleanRule `json:"cleanup"`
	SearchKind string      `json:"search_kind,omitempty"` // "prowlarr" or "jackett"
	SearchURL  string      `json:"search_url,omitempty"`
	// Radarr (movies) and Sonarr (TV): searched from the web UI; what's
	// picked is added with this quality profile and root folder (0 / "" =
	// the first one Radarr or Sonarr lists), and searched for right away.
	RadarrURL     string `json:"radarr_url,omitempty"`
	RadarrProfile int    `json:"radarr_profile,omitempty"`
	RadarrRoot    string `json:"radarr_root,omitempty"`
	SonarrURL     string `json:"sonarr_url,omitempty"`
	SonarrProfile int    `json:"sonarr_profile,omitempty"`
	SonarrRoot    string `json:"sonarr_root,omitempty"`

	// Torrents the tracker no longer knows (deleted, unregistered).
	DeadOn   bool `json:"dead_on,omitempty"`
	DeadData bool `json:"dead_delete_data,omitempty"`
	// Downloads with no progress for StallHours: Radarr or Sonarr's are
	// swapped for another release, others reported.
	StallOn    bool `json:"stall_on,omitempty"`
	StallHours int  `json:"stall_hours,omitempty"`
	// Labels and seeding goals by tracker.
	TrackerRules []TrackerRule `json:"tracker_rules,omitempty"`
	// Cross-seed: look for finished torrents on the other indexers.
	CrossSeed bool `json:"cross_seed,omitempty"`
	// Backups of these settings to a NAS folder.
	BackupDir     string `json:"backup_dir,omitempty"`
	BackupDays    int    `json:"backup_days,omitempty"` // every N days; 0 = only by hand
	BackupKeep    int    `json:"backup_keep,omitempty"`
	BackupSecrets bool   `json:"backup_secrets,omitempty"`
	// DNS filter for Transmission's lookups: "" (NordVPN) or "adguard".
	DNSFilter string `json:"dns_filter,omitempty"`
	DiskMinGB int    `json:"disk_min_gb,omitempty"` // pause downloads below this much free space; 0 = off
}

type autoSecrets struct {
	JellyKey    string `json:"jellyfin_key,omitempty"`
	SearchKey   string `json:"search_key,omitempty"`
	RadarrKey   string `json:"radarr_key,omitempty"`
	SonarrKey   string `json:"sonarr_key,omitempty"`
	ShortcutKey string `json:"shortcut_key,omitempty"`
}

// AutoEvent is one thing the automation did, for the activity list.
type AutoEvent struct {
	At   time.Time `json:"at"`
	Kind string    `json:"kind"` // sort, cleanup, guard, error
	Text string    `json:"text"`
}

type UsageDay struct {
	Date string `json:"date"`
	Down int64  `json:"down"`
	Up   int64  `json:"up"`
}

type autoEngine struct {
	mu      sync.Mutex
	cfg     AutoConfig
	sec     autoSecrets
	loaded  bool
	moved   map[string]int64 // torrent hash -> when it was sorted (never moved twice)
	events  []AutoEvent
	errText string // the last problem, shown in the settings

	guardOn      bool      // our streaming guard is applied
	guardTurtle  bool      // we switched slow speeds on (to switch them off again)
	guardStopped []string  // torrents we paused, by hash (ids change when Transmission restarts)
	guardErrAt   time.Time // since when Jellyfin hasn't answered while the guard is on
	lastPlay     time.Time
	playing      string // what Jellyfin is playing, for the status

	usage        map[string]*UsageDay
	usageDown    int64 // Transmission's cumulative counters at the last sample
	usageUp      int64
	usageSaved   time.Time
	usageSampled time.Time

	lastClean   time.Time
	lastFull    time.Time // the last time the whole list was fetched for sorting
	lastDisk    time.Time
	diskLow     bool             // the low-space guard has paused downloads
	diskStopped []string         // what it paused, by hash
	removedLog  []RemovedTorrent // what automation removed, to put back
	lastExtra   time.Time
	stall       map[string]*stallMark // downloads watched for progress
	tracked     map[string]int64      // torrents a tracker rule was applied to
	crossed     map[string]int64      // torrents checked for cross-seeds
	crossWait   map[string]int64      // cross-seeds added paused, being verified
	deadSince   map[string]int64      // when a torrent's trackers first said it was gone
	deadHeld    bool                  // too many at once: removal is on hold
	rescanAt    time.Time             // a Jellyfin rescan is due at this time
	lastRescan  time.Time
}

var auto = &autoEngine{}

func autoPath() string      { return filepath.Join(varDir, "automation.json") }
func autoSecPath() string   { return filepath.Join(rootDir, "automation-keys.json") }
func autoStatePath() string { return filepath.Join(rootDir, "automation-state.json") }
func usagePath() string     { return filepath.Join(rootDir, "usage.json") }

func (e *autoEngine) load() {
	if e.loaded {
		return
	}
	e.loaded = true
	e.moved, e.usage = map[string]int64{}, map[string]*UsageDay{}
	if b, err := os.ReadFile(autoPath()); err == nil {
		_ = json.Unmarshal(b, &e.cfg)
	}
	dnsFilter.Store(e.cfg.DNSFilter)
	if b, err := os.ReadFile(autoSecPath()); err == nil {
		_ = json.Unmarshal(b, &e.sec)
	}
	if b, err := os.ReadFile(autoStatePath()); err == nil {
		var st struct {
			Moved        map[string]int64 `json:"moved"`
			Events       []AutoEvent      `json:"events"`
			Tracked      map[string]int64 `json:"tracked"`
			Crossed      map[string]int64 `json:"crossed"`
			CrossWait    map[string]int64 `json:"cross_wait"`
			DiskLow      bool             `json:"disk_low"`
			DiskStopped  []string         `json:"disk_stopped"`
			Removed      []RemovedTorrent `json:"removed"`
			GuardOn      bool             `json:"guard_on"`
			GuardTurtle  bool             `json:"guard_turtle"`
			GuardStopped []string         `json:"guard_stopped"`
			DeadSince    map[string]int64 `json:"dead_since"`
		}
		if json.Unmarshal(b, &st) == nil {
			if st.Moved != nil {
				e.moved = st.Moved
			}
			e.events = st.Events
			e.tracked, e.crossed = st.Tracked, st.Crossed
			e.crossWait, e.deadSince = st.CrossWait, st.DeadSince
			// What the streaming guard did survives a restart of the helper,
			// so it is always undone.
			e.guardOn, e.guardTurtle, e.guardStopped = st.GuardOn, st.GuardTurtle, st.GuardStopped
			e.diskLow, e.diskStopped, e.removedLog = st.DiskLow, st.DiskStopped, st.Removed
		}
	}
	if b, err := os.ReadFile(usagePath()); err == nil {
		var u struct {
			Days []UsageDay `json:"days"`
			Down int64      `json:"last_down"`
			Up   int64      `json:"last_up"`
		}
		if json.Unmarshal(b, &u) == nil {
			for i := range u.Days {
				d := u.Days[i]
				e.usage[d.Date] = &d
			}
			e.usageDown, e.usageUp = u.Down, u.Up
		}
	}
}

func (e *autoEngine) saveState() {
	// Sorted torrents are remembered for a year (so a torrent moved back by
	// hand isn't moved again), the activity list for its last 100 entries.
	cut := time.Now().AddDate(-1, 0, 0).Unix()
	for _, m := range []map[string]int64{e.moved, e.tracked, e.crossed} {
		for h, t := range m {
			if t < cut && t > -cut { // (a negative time: "not before", see crossRound)
				delete(m, h)
			}
		}
	}
	e.pruneRemoved()
	if len(e.events) > 100 {
		e.events = e.events[len(e.events)-100:]
	}
	b, _ := json.Marshal(map[string]any{"moved": e.moved, "events": e.events, "tracked": e.tracked, "crossed": e.crossed, "cross_wait": e.crossWait, "dead_since": e.deadSince,
		"disk_low": e.diskLow, "disk_stopped": e.diskStopped, "removed": e.removedLog,
		"guard_on": e.guardOn, "guard_turtle": e.guardTurtle, "guard_stopped": e.guardStopped})
	_ = os.MkdirAll(rootDir, 0700)
	_ = writeFileAtomic(autoStatePath(), b, 0600, 0, 0)
}

func (e *autoEngine) saveUsage() {
	days := make([]UsageDay, 0, len(e.usage))
	cut := time.Now().AddDate(0, 0, -800).Format("2006-01-02")
	for k, d := range e.usage {
		if k < cut {
			delete(e.usage, k)
			continue
		}
		days = append(days, *d)
	}
	sort.Slice(days, func(i, j int) bool { return days[i].Date < days[j].Date })
	b, _ := json.Marshal(map[string]any{"days": days, "last_down": e.usageDown, "last_up": e.usageUp})
	_ = os.MkdirAll(rootDir, 0700)
	_ = writeFileAtomic(usagePath(), b, 0600, 0, 0)
	e.usageSaved = time.Now()
}

func (e *autoEngine) event(kind, text string) {
	e.events = append(e.events, AutoEvent{At: time.Now().UTC().Truncate(time.Second), Kind: kind, Text: text})
	log.Printf("automation: %s", text)
}

// --- Transmission ------------------------------------------------------------

type trTorrent struct {
	ID             int      `json:"id"`
	Hash           string   `json:"hashString"`
	Name           string   `json:"name"`
	Labels         []string `json:"labels"`
	PercentDone    float64  `json:"percentDone"`
	LeftUntilDone  int64    `json:"leftUntilDone"`
	DownloadDir    string   `json:"downloadDir"`
	Status         int      `json:"status"`
	UploadRatio    float64  `json:"uploadRatio"`
	DoneDate       int64    `json:"doneDate"`
	SecondsSeeding int64    `json:"secondsSeeding"`
	RateDownload   int64    `json:"rateDownload"`
	RateUpload     int64    `json:"rateUpload"`
	Eta            int64    `json:"eta"`
	SizeWhenDone   int64    `json:"sizeWhenDone"`
}

func (d *daemon) torrents(fields ...string) ([]trTorrent, error) {
	return d.torrentsOf(nil, fields...)
}

// torrentsOf: ids is nil for all, a list of ids, or "recently-active".
func (d *daemon) torrentsOf(ids any, fields ...string) ([]trTorrent, error) {
	if len(fields) == 0 {
		fields = []string{"id", "hashString", "name", "labels", "percentDone", "leftUntilDone", "downloadDir", "status",
			"uploadRatio", "doneDate", "secondsSeeding"}
	}
	args := map[string]any{"fields": fields}
	if ids != nil {
		args["ids"] = ids
	}
	var out struct {
		Torrents []trTorrent `json:"torrents"`
	}
	err := d.rpcInto("torrent-get", args, transmissionLogin(), &out)
	return out.Torrents, err
}

// finished: downloaded completely and not being checked.
func (t trTorrent) finished() bool {
	return t.LeftUntilDone == 0 && t.PercentDone >= 1 && t.Status != 1 && t.Status != 2
}

func hasLabel(t trTorrent, label string) bool {
	for _, l := range t.Labels {
		if strings.EqualFold(l, label) {
			return true
		}
	}
	return false
}

func cleanDir(p string) string { return strings.TrimRight(filepath.Clean(p), "/") }

// --- Jellyfin -------------------------------------------------------------------

func (e *autoEngine) jellyfin(method, path string) ([]byte, error) {
	if e.cfg.JellyURL == "" || e.sec.JellyKey == "" {
		return nil, errors.New("Jellyfin isn't set up")
	}
	req, err := http.NewRequest(method, strings.TrimRight(e.cfg.JellyURL, "/")+path, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", `MediaBrowser Client="NordVPN Transmission", Device="NAS", DeviceId="nordvpnd", Version="1", Token="`+e.sec.JellyKey+`"`)
	req.Header.Set("X-Emby-Token", e.sec.JellyKey)
	c := &http.Client{Timeout: 15 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return nil, reachErr("Jellyfin", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return nil, errors.New("Jellyfin didn't accept the API key")
	case resp.StatusCode/100 != 2:
		return nil, fmt.Errorf("Jellyfin reported an error (%d). Check the address and the API key", resp.StatusCode)
	}
	return b, nil
}

// nowPlaying: what Jellyfin is playing (not paused), or "".
func (e *autoEngine) nowPlaying() (string, error) {
	b, err := e.jellyfin("GET", "/Sessions?activeWithinSeconds=120")
	if err != nil {
		return "", err
	}
	var sessions []struct {
		UserName       string `json:"UserName"`
		NowPlayingItem *struct {
			Name       string `json:"Name"`
			SeriesName string `json:"SeriesName"`
		} `json:"NowPlayingItem"`
		PlayState struct {
			IsPaused bool `json:"IsPaused"`
		} `json:"PlayState"`
	}
	if err := json.Unmarshal(b, &sessions); err != nil {
		return "", errors.New("unexpected answer from Jellyfin")
	}
	for _, s := range sessions {
		if s.NowPlayingItem != nil && !s.PlayState.IsPaused {
			name := s.NowPlayingItem.Name
			if s.NowPlayingItem.SeriesName != "" {
				name = s.NowPlayingItem.SeriesName + " · " + name
			}
			if s.UserName != "" {
				name += " (" + s.UserName + ")"
			}
			return name, nil
		}
	}
	return "", nil
}

// --- the loop -----------------------------------------------------------------------

func (d *daemon) runAutomation() {
	time.Sleep(30 * time.Second)
	tick := time.NewTicker(20 * time.Second)
	defer tick.Stop()
	for {
		auto.round(d)
		<-tick.C
	}
}

func (e *autoEngine) round(d *daemon) {
	e.mu.Lock()
	e.load()
	cfg := e.cfg
	e.mu.Unlock()
	if d.rpcURL() == "" {
		return // Transmission isn't running
	}
	e.guard(d, cfg)
	e.crossStart(d)
	now := time.Now()
	sortDue := cfg.SortOn && len(cfg.Sort) > 0
	cleanDue := cfg.CleanOn && len(cfg.Cleanup) > 0 && now.Sub(e.lastClean) >= 10*time.Minute
	if now.Sub(e.lastDisk) >= time.Minute {
		e.lastDisk = now
		e.diskRound(d, cfg)
	}
	if sortDue || cleanDue {
		// The whole list every 10 minutes; in between only what Transmission
		// reports as recently active, which is where a torrent that has just
		// finished shows up. With thousands of torrents that is the
		// difference between megabytes every 20 seconds and a few lines.
		full := cleanDue || now.Sub(e.lastFull) >= 10*time.Minute
		var list []trTorrent
		var err error
		if full {
			if list, err = d.torrents(); err == nil {
				e.lastFull = now
			}
		} else {
			list, err = d.torrentsOf("recently-active")
		}
		e.mu.Lock()
		if err != nil {
			e.errText = err.Error()
			e.mu.Unlock()
		} else {
			e.errText = ""
			e.mu.Unlock()
			if sortDue {
				e.sortRound(d, cfg, list, full)
			}
			if cleanDue {
				e.lastClean = now
				e.cleanRound(d, cfg, list, false)
			}
		}
	}
	if now.Sub(e.lastExtra) >= 10*time.Minute {
		e.lastExtra = now
		e.extraRound(d, cfg)
	}
	e.mu.Lock()
	if !e.rescanAt.IsZero() && now.After(e.rescanAt) {
		e.rescanAt = time.Time{}
		snap := &autoEngine{cfg: e.cfg, sec: e.sec}
		e.mu.Unlock()
		if _, err := snap.jellyfin("POST", "/Library/Refresh"); err != nil {
			e.mu.Lock()
			e.event("error", "Jellyfin rescan: "+err.Error())
		} else {
			e.mu.Lock()
			e.lastRescan = time.Now()
			e.event("sort", "Jellyfin is rescanning its libraries")
		}
		e.saveState()
	}
	e.mu.Unlock()
	e.usageRound(d)
}

func (e *autoEngine) sortRound(d *daemon, cfg AutoConfig, list []trTorrent, full bool) {
	moved := 0
	// Torrents sharing files with a moved one: looked for in the whole list
	// (a round may only have the recently active ones; an idle cross-seed
	// isn't among them).
	var all []trTorrent
	everyone := func() []trTorrent {
		if full {
			return list
		}
		if all == nil {
			if l, err := d.torrents(); err == nil {
				all = l
			} else {
				all = list
			}
		}
		return all
	}
	for _, t := range list {
		if !t.finished() {
			continue
		}
		e.mu.Lock()
		_, done := e.moved[t.Hash]
		e.mu.Unlock()
		if done {
			continue
		}
		for _, r := range cfg.Sort {
			if !hasLabel(t, r.Label) {
				continue
			}
			if cleanDir(t.DownloadDir) == cleanDir(r.Folder) {
				break // already there
			}
			_, err := d.rpcCall("torrent-set-location", map[string]any{"ids": []int{t.ID}, "location": r.Folder, "move": true}, transmissionLogin())
			if err != nil && isTimeout(err) {
				// A move to another volume copies the files and can outlast
				// the request; Transmission carries on with it.
				err = nil
			}
			var sharers []trTorrent
			if err == nil {
				// Torrents using the same files (cross-seeds) follow them:
				// the files moved, so they are pointed at the new place.
				for _, o := range everyone() {
					if o.ID != t.ID && o.Name == t.Name && cleanDir(o.DownloadDir) == cleanDir(t.DownloadDir) {
						if _, err := d.rpcCall("torrent-set-location", map[string]any{"ids": []int{o.ID}, "location": r.Folder, "move": false}, transmissionLogin()); err == nil {
							sharers = append(sharers, o)
						}
					}
				}
			}
			e.mu.Lock()
			for _, o := range sharers {
				e.moved[o.Hash] = time.Now().Unix()
			}
			if err != nil {
				e.event("error", fmt.Sprintf("couldn't move %s: %v", t.Name, err))
			} else {
				e.moved[t.Hash] = time.Now().Unix()
				e.event("sort", fmt.Sprintf("%s → %s", t.Name, r.Folder))
				moved++
				c, _ := loadConfig()
				go logNotify(c, "download", "Moved to "+filepath.Base(cleanDir(r.Folder)), t.Name)
			}
			e.mu.Unlock()
			break
		}
	}
	if moved > 0 {
		e.mu.Lock()
		if cfg.Rescan && cfg.JellyURL != "" {
			// After Transmission has had time to move the files.
			e.rescanAt = time.Now().Add(2 * time.Minute)
		}
		e.saveState()
		e.mu.Unlock()
	}
}

// cleanRound removes (or, with preview, lists) torrents a rule says are done.
func (e *autoEngine) cleanRound(d *daemon, cfg AutoConfig, list []trTorrent, preview bool) []map[string]any {
	var out []map[string]any
	removed := 0
	// Files another torrent also uses (a cross-seed) stay: removing one of
	// them with its files would take them from the other too.
	shared := map[string]int{}
	for _, t := range list {
		shared[cleanDir(t.DownloadDir)+"/"+t.Name]++
	}
	for _, t := range list {
		if !t.finished() {
			continue
		}
		for _, r := range cfg.Cleanup {
			if r.Label != "" && !hasLabel(t, r.Label) {
				continue
			}
			why := ""
			days := float64(t.SecondsSeeding) / 86400
			if r.Ratio > 0 && t.UploadRatio >= r.Ratio {
				why = fmt.Sprintf("ratio %.2f", t.UploadRatio)
			} else if r.Days > 0 && days >= float64(r.Days) {
				why = fmt.Sprintf("%.0f days seeding", days)
			}
			if why == "" {
				continue
			}
			if r.Unlinked {
				full, err := d.torrentsFull([]int{t.ID}, "id", "name", "downloadDir", "files")
				if err != nil || len(full) == 0 || d.hasLinks(full[0]) {
					continue // still in the library (or can't tell)
				}
				why += ", no longer in the library"
			}
			key := cleanDir(t.DownloadDir) + "/" + t.Name
			withData := r.DeleteData
			if withData && shared[key] > 1 {
				withData = false
				why += ", files kept: another torrent uses them"
			}
			out = append(out, map[string]any{"id": t.ID, "name": t.Name, "why": why, "delete_data": withData})
			if preview {
				shared[key]-- // the last of them takes the files
			} else {
				e.keepRemoved(d, t.ID, why, withData)
				_, err := d.rpcCall("torrent-remove", map[string]any{"ids": []int{t.ID}, "delete-local-data": withData}, transmissionLogin())
				e.mu.Lock()
				if err != nil {
					e.forgetRemoved(t.Hash)
					e.event("error", fmt.Sprintf("couldn't remove %s: %v", t.Name, err))
				} else {
					shared[key]--
					what := "removed"
					if withData {
						what = "removed with its files"
					}
					e.event("cleanup", fmt.Sprintf("%s %s (%s)", t.Name, what, why))
					removed++
				}
				e.mu.Unlock()
			}
			break
		}
	}
	if removed > 0 {
		e.mu.Lock()
		e.saveState()
		e.mu.Unlock()
		c, _ := loadConfig()
		go logNotify(c, "download", "Cleanup", fmt.Sprintf("%d finished torrent(s) removed", removed))
	}
	return out
}

// guard slows or pauses Transmission while Jellyfin plays, and undoes
// exactly what it did once playback has stopped for a minute and a half.
func (e *autoEngine) guard(d *daemon, cfg AutoConfig) {
	if cfg.Guard == "" || cfg.JellyURL == "" {
		e.mu.Lock()
		on := e.guardOn
		e.mu.Unlock()
		if on {
			e.release(d)
		}
		return
	}
	e.mu.Lock()
	snap := &autoEngine{cfg: e.cfg, sec: e.sec}
	e.mu.Unlock()
	playing, err := snap.nowPlaying() // network: not under the lock
	e.mu.Lock()
	if err != nil {
		e.errText = err.Error()
		// Jellyfin gone quiet mid-film (crashed, stopped, updating): don't
		// hold Transmission back for ever.
		if e.guardErrAt.IsZero() {
			e.guardErrAt = time.Now()
		}
		giveUp := e.guardOn && time.Since(e.guardErrAt) > 5*time.Minute
		e.mu.Unlock()
		if giveUp {
			e.release(d)
		}
		return
	}
	e.guardErrAt = time.Time{}
	e.playing = playing
	if playing != "" {
		e.lastPlay = time.Now()
	}
	on := e.guardOn
	e.mu.Unlock()
	switch {
	case playing != "" && !on:
		e.apply(d, cfg.Guard, playing)
	case playing == "" && on && time.Since(e.lastPlay) > 90*time.Second:
		e.release(d)
	}
}

// apply and release talk to Transmission without holding the engine's
// lock (a slow Transmission must not stall the settings page or the VPN
// loop); they run only from the automation round, one at a time.
func (e *autoEngine) apply(d *daemon, mode, playing string) {
	login := transmissionLogin()
	fail := func(err error) {
		e.mu.Lock()
		e.errText = err.Error()
		e.mu.Unlock()
	}
	var stopped []string
	turtle := false
	if mode == "pause" {
		list, err := d.torrents("id", "hashString", "status")
		if err != nil {
			fail(err)
			return
		}
		for _, t := range list {
			if t.Status == 4 || t.Status == 6 || t.Status == 3 || t.Status == 5 { // downloading, seeding, queued
				stopped = append(stopped, t.Hash)
			}
		}
		if len(stopped) > 0 {
			if _, err := d.rpcCall("torrent-stop", map[string]any{"ids": stopped}, login); err != nil {
				fail(err)
				return
			}
		}
	} else {
		out, err := d.rpcCall("session-get", map[string]any{"fields": []string{"alt-speed-enabled"}}, login)
		if err != nil {
			fail(err)
			return
		}
		if on, _ := out["alt-speed-enabled"].(bool); !on {
			if _, err := d.rpcCall("session-set", map[string]any{"alt-speed-enabled": true}, login); err != nil {
				fail(err)
				return
			}
			turtle = true
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if mode == "pause" {
		e.guardStopped = stopped
		e.event("guard", fmt.Sprintf("Jellyfin is playing %s: %d torrent(s) paused", playing, len(stopped)))
	} else {
		e.guardTurtle = turtle
		e.event("guard", "Jellyfin is playing "+playing+": slow speeds on")
	}
	e.guardOn = true
	e.saveState()
}

func (e *autoEngine) release(d *daemon) {
	login := transmissionLogin()
	e.mu.Lock()
	stopped := append([]string(nil), e.guardStopped...)
	turtle := e.guardTurtle
	e.mu.Unlock()
	fail := func(err error) {
		e.mu.Lock()
		e.errText = err.Error()
		e.mu.Unlock()
	}
	if len(stopped) > 0 {
		if _, err := d.rpcCall("torrent-start", map[string]any{"ids": stopped}, login); err != nil {
			fail(err)
			return
		}
	}
	if turtle {
		if _, err := d.rpcCall("session-set", map[string]any{"alt-speed-enabled": false}, login); err != nil {
			fail(err)
			return
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(stopped) > 0 {
		e.event("guard", fmt.Sprintf("Playback stopped: %d torrent(s) resumed", len(stopped)))
	}
	if turtle {
		e.event("guard", "Playback stopped: normal speeds again")
	}
	e.guardOn, e.guardTurtle, e.guardStopped, e.playing, e.guardErrAt = false, false, nil, "", time.Time{}
	e.saveState()
}

// usageRound adds what Transmission moved since the last sample to today,
// every 10 minutes, and saves hourly (the file is on the volume).
func (e *autoEngine) usageRound(d *daemon) {
	e.mu.Lock()
	due := e.usageSampled.IsZero() || time.Since(e.usageSampled) >= 10*time.Minute
	e.mu.Unlock()
	if !due {
		return
	}
	out, err := d.rpcCall("session-stats", nil, transmissionLogin())
	if err != nil {
		return
	}
	cum, _ := out["cumulative-stats"].(map[string]any)
	down, _ := cum["downloadedBytes"].(float64)
	up, _ := cum["uploadedBytes"].(float64)
	e.mu.Lock()
	defer e.mu.Unlock()
	dd, du := int64(down)-e.usageDown, int64(up)-e.usageUp
	if e.usageDown == 0 && e.usageUp == 0 {
		dd, du = 0, 0 // first sample: only the starting point
	}
	if dd < 0 || du < 0 { // Transmission's statistics were reset
		dd, du = 0, 0
	}
	e.usageDown, e.usageUp = int64(down), int64(up)
	e.usageSampled = time.Now()
	k := time.Now().Format("2006-01-02")
	day := e.usage[k]
	if day == nil {
		day = &UsageDay{Date: k}
		e.usage[k] = day
	}
	day.Down += dd
	day.Up += du
	if e.usageSaved.IsZero() || time.Since(e.usageSaved) >= time.Hour {
		e.saveUsage()
	}
}

// Usage returns the last n days (oldest first), with empty days filled in.
func (e *autoEngine) Usage(n int) []UsageDay {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.load()
	out := make([]UsageDay, 0, n)
	for i := n - 1; i >= 0; i-- {
		k := time.Now().AddDate(0, 0, -i).Format("2006-01-02")
		if d := e.usage[k]; d != nil {
			out = append(out, *d)
		} else {
			out = append(out, UsageDay{Date: k})
		}
	}
	return out
}

// --- settings ------------------------------------------------------------------------

func validAuto(c *AutoConfig) error {
	for i := range c.Sort {
		r := &c.Sort[i]
		r.Label, r.Folder = strings.TrimSpace(r.Label), strings.TrimSpace(r.Folder)
		if r.Label == "" || !strings.HasPrefix(r.Folder, "/") {
			return errors.New("each sorting rule needs a label and a full folder path, like /volume1/video/Movies")
		}
	}
	for i := range c.Cleanup {
		r := &c.Cleanup[i]
		r.Label = strings.TrimSpace(r.Label)
		if r.Ratio <= 0 && r.Days <= 0 {
			return errors.New("each cleanup rule needs a ratio or a number of days")
		}
		if r.Ratio < 0 || r.Ratio > 1000 || r.Days < 0 || r.Days > 3650 {
			return errors.New("a cleanup rule's ratio or days is out of range")
		}
	}
	for _, u := range []*string{&c.JellyURL, &c.SearchURL, &c.RadarrURL, &c.SonarrURL} {
		*u = strings.TrimRight(strings.TrimSpace(*u), "/")
		if *u == "" {
			continue
		}
		p, err := url.Parse(*u)
		if err != nil || (p.Scheme != "http" && p.Scheme != "https") || p.Host == "" {
			return fmt.Errorf("%q: use the full address, like http://192.168.1.10:8096", *u)
		}
	}
	if c.Guard != "" && c.Guard != "slow" && c.Guard != "pause" {
		return errors.New("stream guard must be slow or pause")
	}
	c.RadarrRoot, c.SonarrRoot = strings.TrimSpace(c.RadarrRoot), strings.TrimSpace(c.SonarrRoot)
	if c.RadarrProfile < 0 || c.SonarrProfile < 0 {
		return errors.New("bad quality profile")
	}
	for i := range c.TrackerRules {
		r := &c.TrackerRules[i]
		r.Match, r.Label = strings.ToLower(strings.TrimSpace(r.Match)), strings.TrimSpace(r.Label)
		if r.Match == "" || (r.Label == "" && r.Ratio <= 0 && r.IdleMins <= 0 && r.UpLimitKB <= 0) {
			return errors.New("each tracker rule needs part of a tracker's address and a label or a limit")
		}
		if r.Ratio < 0 || r.Ratio > 1000 || r.IdleMins < 0 || r.UpLimitKB < 0 {
			return errors.New("a tracker rule's limit is out of range")
		}
	}
	if c.StallOn && (c.StallHours < 1 || c.StallHours > 24*14) {
		c.StallHours = 6
	}
	c.BackupDir = strings.TrimRight(strings.TrimSpace(c.BackupDir), "/")
	if c.BackupDir != "" && (!strings.HasPrefix(c.BackupDir, "/volume") || strings.Contains(c.BackupDir, "..")) {
		return errors.New("choose a backup folder on a volume, like /volume1/backup/transmission")
	}
	if c.BackupDays < 0 || c.BackupDays > 365 || c.BackupKeep < 0 || c.BackupKeep > 365 {
		return errors.New("backup schedule out of range")
	}
	if c.DiskMinGB < 0 || c.DiskMinGB > 100000 {
		return errors.New("The free space to keep is a number of GB, 0 to switch it off.")
	}
	if c.DNSFilter != "" && c.DNSFilter != "adguard" {
		return errors.New("DNS filter must be off or adguard")
	}
	if c.SearchKind != "" && c.SearchKind != "prowlarr" && c.SearchKind != "jackett" {
		return errors.New("search must be Prowlarr or Jackett")
	}
	return nil
}

// autoKeys: API keys sent with a save; nil = keep the saved one.
type autoKeys struct {
	Jelly, Search, Radarr, Sonarr *string
}

func (e *autoEngine) setConfig(c AutoConfig, k autoKeys) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.load()
	b, _ := json.MarshalIndent(c, "", "  ")
	uid, gid := varOwner()
	if err := writeFileAtomic(autoPath(), append(b, '\n'), 0600, uid, gid); err != nil {
		return err
	}
	old := e.cfg
	e.cfg = c
	dnsFilter.Store(c.DNSFilter)
	changed := false
	for _, kv := range []struct {
		in       *string
		dst      *string
		was, now string
	}{{k.Jelly, &e.sec.JellyKey, old.JellyURL, c.JellyURL}, {k.Search, &e.sec.SearchKey, old.SearchURL, c.SearchURL},
		{k.Radarr, &e.sec.RadarrKey, old.RadarrURL, c.RadarrURL}, {k.Sonarr, &e.sec.SonarrKey, old.SonarrURL, c.SonarrURL}} {
		switch {
		case kv.in != nil:
			*kv.dst, changed = strings.TrimSpace(*kv.in), true
		case *kv.dst != "" && kv.now != "" && !sameHost(kv.was, kv.now):
			// The address moved to another machine: the key isn't sent there.
			*kv.dst, changed = "", true
		}
	}
	if changed {
		if err := e.saveSecrets(); err != nil {
			return err
		}
	}
	return nil
}

// sameHost: do two addresses point at the same machine (host and port)?
// localhost, 127.0.0.1 and the NAS's own addresses all count as this NAS.
func sameHost(a, b string) bool {
	ua, err1 := url.Parse(strings.TrimSpace(a))
	ub, err2 := url.Parse(strings.TrimSpace(b))
	if err1 != nil || err2 != nil || ua.Host == "" || ub.Host == "" {
		return false
	}
	if strings.EqualFold(ua.Host, ub.Host) {
		return true
	}
	return ua.Port() == ub.Port() && isThisNAS(ua.Hostname()) && isThisNAS(ub.Hostname())
}

// isThisNAS: is the name localhost, or an address of this machine?
func isThisNAS(h string) bool {
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}

func (e *autoEngine) saveSecrets() error {
	b, _ := json.Marshal(e.sec)
	_ = os.MkdirAll(rootDir, 0700)
	return writeFileAtomic(autoSecPath(), b, 0600, 0, 0)
}

type autoView struct {
	Config    AutoConfig `json:"config"`
	JellyKey  bool       `json:"jellyfin_key"`
	SearchKey bool       `json:"search_key"`
	RadarrKey bool       `json:"radarr_key"`
	SonarrKey bool       `json:"sonarr_key"`
	// The last characters of each saved key, so the page can show which one it is.
	KeyHints    map[string]string `json:"key_hints"`
	Login       bool              `json:"login"`
	Events      []AutoEvent       `json:"events"`
	Error       string            `json:"error,omitempty"`
	Playing     string            `json:"playing,omitempty"`
	GuardActive bool              `json:"guard_active"`
}

func (e *autoEngine) view() autoView {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.load()
	ev := append([]AutoEvent{}, e.events...)
	if len(ev) > 30 {
		ev = ev[len(ev)-30:]
	}
	// newest first
	for i, j := 0, len(ev)-1; i < j; i, j = i+1, j-1 {
		ev[i], ev[j] = ev[j], ev[i]
	}
	return autoView{Config: e.cfg, JellyKey: e.sec.JellyKey != "", SearchKey: e.sec.SearchKey != "",
		RadarrKey: e.sec.RadarrKey != "", SonarrKey: e.sec.SonarrKey != "",
		KeyHints: map[string]string{"jellyfin": keyHint(e.sec.JellyKey), "search": keyHint(e.sec.SearchKey), "radarr": keyHint(e.sec.RadarrKey), "sonarr": keyHint(e.sec.SonarrKey)}, Login: transmissionLogin() != "",
		Events: ev, Error: e.errText, Playing: e.playing, GuardActive: e.guardOn}
}

// testJellyfin checks the address and key, and says what's playing.
func (e *autoEngine) testJellyfin(u, key string) (string, error) {
	t := &autoEngine{cfg: AutoConfig{JellyURL: strings.TrimRight(strings.TrimSpace(u), "/")}, sec: autoSecrets{JellyKey: strings.TrimSpace(key)}}
	if key == "" {
		e.mu.Lock()
		if sameHost(e.cfg.JellyURL, u) { // the saved key, only to the saved machine
			t.sec.JellyKey = e.sec.JellyKey
		}
		e.mu.Unlock()
	}
	b, err := t.jellyfin("GET", "/System/Info")
	if err != nil {
		return "", err
	}
	var info struct {
		ServerName string `json:"ServerName"`
		Version    string `json:"Version"`
	}
	_ = json.Unmarshal(b, &info)
	return strings.TrimSpace(info.ServerName + " " + info.Version), nil
}

// keyHint: the last four characters of a key, or "" (short keys show nothing).
func keyHint(k string) string {
	r := []rune(k)
	if len(r) < 16 {
		return ""
	}
	return string(r[len(r)-4:])
}
