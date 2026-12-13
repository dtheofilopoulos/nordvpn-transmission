package main

// Tools for the web UI: logs, leftover files, creating a torrent, server
// latency, backups and the automation previews.

import (
	"bytes"
	"crypto/sha1"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// --- logs --------------------------------------------------------------------------

// tailFile returns up to n last lines of a file (reading at most 512 KB).
func tailFile(path string, n int) ([]string, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, _ := f.Stat()
	const max = 512 << 10
	off := int64(0)
	if fi != nil && fi.Size() > max {
		off = fi.Size() - max
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}
	b, _ := io.ReadAll(f)
	lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
	if off > 0 && len(lines) > 0 {
		lines = lines[1:] // the first one is cut
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines, nil
}

// transmissionLog finds Transmission's log file from its command line
// (--logfile / -e), else the usual place next to its settings.
func (d *daemon) transmissionLog() string {
	d.mu.Lock()
	t := d.tr
	d.mu.Unlock()
	if t == nil {
		return ""
	}
	args := strings.Split(readProc(t.PID, "cmdline"), "\x00")
	for i, a := range args {
		if (a == "--logfile" || a == "-e") && i+1 < len(args) {
			return d.hostPath(args[i+1])
		}
		if v, ok := strings.CutPrefix(a, "--logfile="); ok {
			return d.hostPath(v)
		}
	}
	for _, p := range []string{filepath.Join(filepath.Dir(t.Settings), "transmission.log"), filepath.Join(filepath.Dir(filepath.Dir(t.Settings)), "transmission.log")} {
		if fileExists(p) {
			return p
		}
	}
	return ""
}

// --- leftover files ---------------------------------------------------------------

type Orphan struct {
	Path string `json:"path"` // as Transmission sees it
	Size int64  `json:"size"`
	Dir  bool   `json:"dir"`
}

var orphanScan struct {
	sync.Mutex
	found map[string]bool
	at    time.Time
}

// scanOrphans lists what sits in Transmission's download folders without
// belonging to any torrent.
func (d *daemon) scanOrphans() ([]Orphan, error) {
	list, err := d.torrentsFull(nil, "id", "name", "downloadDir", "status", "files")
	if err != nil {
		return nil, err
	}
	sess, _ := d.rpcCall("session-get", map[string]any{"fields": []string{"download-dir", "incomplete-dir", "incomplete-dir-enabled"}}, transmissionLogin())
	dirs := map[string]bool{}
	owned := map[string]bool{}
	for _, t := range list {
		dir := cleanDir(t.DownloadDir)
		dirs[dir] = true
		for _, n := range topNames(t) {
			owned[dir+"/"+n] = true
			owned[dir+"/"+n+".part"] = true
		}
	}
	skipDirs := map[string]bool{}
	if v, _ := sess["download-dir"].(string); v != "" {
		dirs[cleanDir(v)] = true
	}
	if inc, _ := sess["incomplete-dir"].(string); inc != "" {
		skipDirs[cleanDir(inc)] = true // partial downloads live there
	}
	auto.mu.Lock()
	if auto.cfg.BackupDir != "" {
		skipDirs[cleanDir(auto.cfg.BackupDir)] = true // the backups live there
	}
	// Folders sorting moves finished torrents into are libraries: what stays
	// there after a torrent is removed is kept on purpose.
	own, _ := sess["download-dir"].(string)
	for _, r := range auto.cfg.Sort {
		skipDirs[cleanDir(r.Folder)] = true
	}
	auto.mu.Unlock()
	if own != "" {
		delete(skipDirs, cleanDir(own)) // Transmission's own download folder is always looked at
	}
	out := []Orphan{}
	found := map[string]bool{}
	for dir := range dirs {
		if dir == "" || dir == "/" || skipDirs[dir] {
			continue
		}
		ents, err := os.ReadDir(d.hostPath(dir))
		if err != nil {
			continue
		}
		for _, e := range ents {
			n := e.Name()
			p := dir + "/" + n
			if owned[p] || strings.HasSuffix(strings.ToLower(n), ".torrent") || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "@") || strings.HasPrefix(n, "#") || dirs[p] || skipDirs[p] {
				continue
			}
			o := Orphan{Path: p, Dir: e.IsDir()}
			o.Size = dirSize(d.hostPath(p))
			out = append(out, o)
			found[p] = true
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Size > out[j].Size })
	orphanScan.Lock()
	orphanScan.found, orphanScan.at = found, time.Now()
	orphanScan.Unlock()
	return out, nil
}

// topNames: what a torrent keeps in its download folder. Its name, and the
// first part of each of its files' paths: Transmission makes names safe on
// disk ("Show: S1" is saved as "Show_ S1"), so the name alone can miss it.
func topNames(t trFull) []string {
	seen := map[string]bool{}
	var out []string
	add := func(n string) {
		if n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	add(t.Name)
	for _, f := range t.Files {
		add(strings.SplitN(filepath.ToSlash(f.Name), "/", 2)[0])
	}
	return out
}

func dirSize(p string) int64 {
	var n int64
	count := 0
	_ = filepath.WalkDir(p, func(_ string, e fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if count++; count > 200000 {
			return filepath.SkipAll
		}
		if !e.IsDir() {
			if fi, err := e.Info(); err == nil {
				n += fi.Size()
			}
		}
		return nil
	})
	return n
}

// deleteOrphans removes leftovers found by the last scan: into the shared
// folder's #recycle when it has one (DSM's Recycle Bin), else for good.
func (d *daemon) deleteOrphans(paths []string) (int, []string, error) {
	orphanScan.Lock()
	found, at := orphanScan.found, orphanScan.at
	orphanScan.Unlock()
	done := 0
	var recycled []string
	if time.Since(at) > 15*time.Minute {
		return 0, nil, errors.New("That list is more than 15 minutes old. Scan again, then delete.")
	}
	// Anything a torrent has started using since the scan stays.
	list, err := d.torrentsFull(nil, "id", "name", "downloadDir", "files")
	if err != nil {
		return 0, nil, err
	}
	inUse := map[string]bool{}
	for _, t := range list {
		dir := cleanDir(t.DownloadDir)
		inUse[dir] = true
		for _, n := range topNames(t) {
			inUse[dir+"/"+n], inUse[dir+"/"+n+".part"] = true, true
		}
	}
	for _, p := range paths {
		if !found[p] {
			return done, recycled, fmt.Errorf("%s wasn't in the last scan; scan again", p)
		}
		for dir := range inUse { // also a torrent that now lives in a folder below it
			if strings.HasPrefix(dir+"/", p+"/") {
				inUse[p] = true
				break
			}
		}
		if inUse[p] {
			return done, recycled, fmt.Errorf("%s now belongs to a torrent, so it was kept. Scan again.", filepath.Base(p))
		}
		hp := d.hostPath(p)
		parts := strings.SplitN(strings.TrimPrefix(p, "/"), "/", 3) // volume1, share, rest
		if len(parts) == 3 && strings.HasPrefix(parts[0], "volume") {
			bin := d.hostPath("/" + parts[0] + "/" + parts[1] + "/#recycle")
			if fi, err := os.Stat(bin); err == nil && fi.IsDir() {
				dst := filepath.Join(bin, parts[2])
				if fileExists(dst) {
					dst += "." + time.Now().Format("20060102-150405")
				}
				_ = os.MkdirAll(filepath.Dir(dst), 0777)
				if err := os.Rename(hp, dst); err == nil {
					done++
					recycled = append(recycled, p)
					continue
				}
			}
		}
		if err := os.RemoveAll(hp); err != nil {
			return done, recycled, err
		}
		done++
	}
	log.Printf("leftover files: %d removed (%d to the Recycle Bin)", done, len(recycled))
	return done, recycled, nil
}

// --- create a torrent -----------------------------------------------------------------

type MakeJob struct {
	Running bool    `json:"running"`
	Name    string  `json:"name,omitempty"`
	Done    float64 `json:"done"` // 0..1
	Error   string  `json:"error,omitempty"`
	File    string  `json:"file,omitempty"` // where the .torrent was saved
	Added   bool    `json:"added"`
}

var makeJob struct {
	sync.Mutex
	MakeJob
}

func pieceSize(total int64) int64 {
	// About 1,000-2,000 pieces, between 256 KiB and 16 MiB.
	ps := int64(256 << 10)
	for ps < 16<<20 && total/ps > 2000 {
		ps *= 2
	}
	return ps
}

type MakeRequest struct {
	Path     string   `json:"path"`
	Trackers []string `json:"trackers"`
	Private  bool     `json:"private"`
	Comment  string   `json:"comment"`
	Seed     bool     `json:"seed"`
}

func (d *daemon) startMake(in MakeRequest) error {
	p := filepath.Clean(in.Path)
	if !strings.HasPrefix(p, "/volume") || strings.Contains(in.Path, "..") {
		return errors.New("choose a file or folder on a volume, like /volume1/video/My film")
	}
	hp := d.hostPath(p)
	fi, err := os.Stat(hp)
	if err != nil {
		return fmt.Errorf("%s: not found", p)
	}
	for _, t := range in.Trackers {
		if t = strings.TrimSpace(t); t != "" && !strings.Contains(t, "://") {
			return fmt.Errorf("%q isn't a tracker address", t)
		}
	}
	makeJob.Lock()
	if makeJob.Running {
		makeJob.Unlock()
		return errors.New("a torrent is being created already")
	}
	makeJob.MakeJob = MakeJob{Running: true, Name: filepath.Base(p)}
	makeJob.Unlock()
	go func() {
		file, err := d.makeTorrent(p, hp, fi, in)
		makeJob.Lock()
		defer makeJob.Unlock()
		makeJob.Running = false
		if err != nil {
			makeJob.Error = err.Error()
			return
		}
		makeJob.Done, makeJob.File = 1, file
		makeJob.Added = in.Seed
	}()
	return nil
}

func (d *daemon) makeTorrent(p, hp string, fi os.FileInfo, in MakeRequest) (string, error) {
	type fileEntry struct {
		rel  []string
		full string
		size int64
	}
	var files []fileEntry
	var total int64
	if fi.IsDir() {
		err := filepath.WalkDir(hp, func(fp string, e fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			n := e.Name()
			if e.IsDir() {
				if fp != hp && (strings.HasPrefix(n, "@") || strings.HasPrefix(n, ".") || strings.HasPrefix(n, "#")) {
					return filepath.SkipDir
				}
				return nil
			}
			if strings.HasPrefix(n, ".") || !e.Type().IsRegular() {
				return nil
			}
			info, err := e.Info()
			if err != nil {
				return err
			}
			rel, _ := filepath.Rel(hp, fp)
			files = append(files, fileEntry{strings.Split(filepath.ToSlash(rel), "/"), fp, info.Size()})
			total += info.Size()
			return nil
		})
		if err != nil {
			return "", err
		}
		sort.Slice(files, func(i, j int) bool { return strings.Join(files[i].rel, "/") < strings.Join(files[j].rel, "/") })
	} else {
		files = []fileEntry{{nil, hp, fi.Size()}}
		total = fi.Size()
	}
	if total == 0 {
		return "", errors.New("nothing to put in the torrent (no files, or only empty ones)")
	}
	ps := pieceSize(total)
	var pieces bytes.Buffer
	h := sha1.New()
	inPiece := int64(0)
	var hashed int64
	buf := make([]byte, 1<<20)
	for _, f := range files {
		r, err := os.Open(f.full)
		if err != nil {
			return "", err
		}
		for {
			want := int64(len(buf))
			if left := ps - inPiece; left < want {
				want = left
			}
			n, err := io.ReadFull(r, buf[:want])
			if n > 0 {
				h.Write(buf[:n])
				inPiece += int64(n)
				hashed += int64(n)
				if inPiece == ps {
					pieces.Write(h.Sum(nil))
					h.Reset()
					inPiece = 0
				}
				makeJob.Lock()
				makeJob.Done = float64(hashed) / float64(total)
				makeJob.Unlock()
			}
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				break
			}
			if err != nil {
				r.Close()
				return "", err
			}
		}
		r.Close()
	}
	if inPiece > 0 {
		pieces.Write(h.Sum(nil))
	}
	name := filepath.Base(p)
	info := map[string]any{"name": name, "piece length": ps, "pieces": pieces.Bytes()}
	if in.Private {
		info["private"] = 1
	}
	if fi.IsDir() {
		var list []any
		for _, f := range files {
			var path []any
			for _, s := range f.rel {
				path = append(path, s)
			}
			list = append(list, map[string]any{"length": f.size, "path": path})
		}
		info["files"] = list
	} else {
		info["length"] = total
	}
	meta := map[string]any{"info": info, "creation date": time.Now().Unix(), "created by": "NordVPN Transmission " + version}
	var trackers []string
	for _, t := range in.Trackers {
		if t = strings.TrimSpace(t); t != "" {
			trackers = append(trackers, t)
		}
	}
	if len(trackers) > 0 {
		meta["announce"] = trackers[0]
		var tiers []any
		for _, t := range trackers {
			tiers = append(tiers, []any{t})
		}
		meta["announce-list"] = tiers
	}
	if c := strings.TrimSpace(in.Comment); c != "" {
		meta["comment"] = c
	}
	var out bytes.Buffer
	bencode(&out, meta)
	// Saved next to what it describes.
	dst := filepath.Join(filepath.Dir(hp), name+".torrent")
	uid, gid := -1, -1
	if pfi, err := os.Stat(filepath.Dir(hp)); err == nil {
		uid, gid = statOwner(pfi)
	}
	if err := writeFileAtomic(dst, out.Bytes(), 0644, uid, gid); err != nil {
		return "", err
	}
	shown := filepath.Join(filepath.Dir(p), name+".torrent")
	if in.Seed {
		_, err := d.rpcCall("torrent-add", map[string]any{
			"metainfo": base64.StdEncoding.EncodeToString(out.Bytes()), "download-dir": filepath.Dir(p),
		}, transmissionLogin())
		if err != nil {
			return shown, fmt.Errorf("the .torrent was saved as %s, but Transmission didn't add it: %v", shown, err)
		}
	}
	log.Printf("created %s (%d files, %d pieces)", shown, len(files), pieces.Len()/20)
	return shown, nil
}

// --- server latency ------------------------------------------------------------------

type ServerTest struct {
	Host    string `json:"host"`
	City    string `json:"city"`
	Load    int    `json:"load"`
	Ms      int64  `json:"ms"` // 0 = no answer
	Current bool   `json:"current"`
	Pinned  bool   `json:"pinned"`
}

func (d *daemon) testServers(country string) ([]ServerTest, error) {
	list, err := servers(country)
	if err != nil {
		return nil, err
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Load < list[j].Load })
	if len(list) > 12 {
		list = list[:12]
	}
	var wg sync.WaitGroup
	for i := range list {
		wg.Add(1)
		go func(s *Server) { defer wg.Done(); s.ping = rtt(s.IP) }(&list[i])
	}
	wg.Wait()
	cfg, _ := loadConfig()
	d.mu.Lock()
	cur := d.snap.Server
	d.mu.Unlock()
	out := make([]ServerTest, 0, len(list))
	for _, s := range list {
		out = append(out, ServerTest{Host: s.Hostname, City: s.City, Load: s.Load, Ms: s.ping.Milliseconds(), Current: s.Hostname == cur, Pinned: s.Hostname == cfg.Server})
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i].Ms, out[j].Ms
		if a == 0 {
			a = 1 << 30
		}
		if b == 0 {
			b = 1 << 30
		}
		return a < b
	})
	return out, nil
}

// --- routes ---------------------------------------------------------------------------

func (d *daemon) toolRoutes(mux *http.ServeMux, guard guardFunc) {
	mux.HandleFunc("/vpn/logs", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		src := r.URL.Query().Get("src")
		path := logPath
		if src == "stops" {
			path = filepath.Join(varDir, "stop-events.log")
			if _, err := os.Stat(path); err != nil {
				reply(w, 200, map[string]any{"lines": []string{"The package hasn't been stopped since this was added."}, "path": path})
				return
			}
		} else if src == "transmission" {
			path = d.transmissionLog()
			if path == "" {
				reply(w, 404, map[string]string{"error": "couldn't find Transmission's log file"})
				return
			}
		}
		lines, err := tailFile(path, 500)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"lines": lines})
	}))
	mux.HandleFunc("/vpn/orphans", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		list, err := d.scanOrphans()
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"files": list})
	}))
	mux.HandleFunc("/vpn/orphans/delete", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Paths []string `json:"paths"`
		}
		if err := readJSON(r, &in, 256<<10); err != nil || len(in.Paths) == 0 {
			reply(w, 400, map[string]string{"error": "choose what to delete"})
			return
		}
		n, recycled, err := d.deleteOrphans(in.Paths)
		if err != nil {
			reply(w, 502, map[string]any{"error": err.Error(), "deleted": n})
			return
		}
		reply(w, 200, map[string]any{"deleted": n, "recycled": len(recycled)})
	}))
	mux.HandleFunc("/vpn/create-torrent", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in MakeRequest
		if err := readJSON(r, &in, 64<<10); err != nil {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		if err := d.startMake(in); err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/vpn/create-torrent/status", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		makeJob.Lock()
		j := makeJob.MakeJob
		makeJob.Unlock()
		reply(w, 200, j)
	}))
	mux.HandleFunc("/vpn/servers/test", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		cc := strings.ToUpper(r.URL.Query().Get("country"))
		if cc != "" && !ccRe.MatchString(cc) {
			reply(w, 400, map[string]string{"error": "Pick a country from the list."})
			return
		}
		if cc == "" {
			cfg, _ := loadConfig()
			cc = cfg.Country
		}
		list, err := d.testServers(cc)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"servers": list})
	}))
	mux.HandleFunc("/vpn/server", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Host string `json:"host"`
		}
		if err := readJSON(r, &in, 4096); err != nil || (in.Host != "" && !nordHostRe.MatchString(in.Host)) {
			reply(w, 400, map[string]string{"error": "Pick a server from the list."})
			return
		}
		if err := updateConfig(func(m map[string]any) error {
			if in.Host == "" {
				delete(m, "server")
			} else {
				m["server"] = in.Host
			}
			return nil
		}); err != nil {
			reply(w, 500, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("web UI chose server %q", in.Host)
		d.reconnect.Store(true)
		d.kick()
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/vpn/backups", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		auto.mu.Lock()
		dir := auto.cfg.BackupDir
		auto.mu.Unlock()
		reply(w, 200, map[string]any{"dir": dir, "backups": listBackups(dir)})
	}))
	mux.HandleFunc("/vpn/backups/now", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		auto.mu.Lock()
		cfg := auto.cfg
		auto.mu.Unlock()
		if cfg.BackupDir == "" {
			reply(w, 400, map[string]string{"error": "choose a backup folder first, and save"})
			return
		}
		b, err := d.makeBackup(cfg.BackupDir, cfg.BackupSecrets)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		if cfg.BackupKeep > 0 {
			pruneBackups(cfg.BackupDir, cfg.BackupKeep)
		}
		reply(w, 200, b)
	}))
	mux.HandleFunc("/vpn/backups/restore", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Name string `json:"name"`
		}
		if err := readJSON(r, &in, 4096); err != nil {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		auto.mu.Lock()
		dir := auto.cfg.BackupDir
		auto.mu.Unlock()
		done, err := d.restoreBackup(dir, in.Name)
		if err != nil {
			reply(w, 502, map[string]any{"error": err.Error(), "restored": done})
			return
		}
		log.Printf("settings restored from %s: %s", in.Name, strings.Join(done, ", "))
		reply(w, 200, map[string]any{"restored": done})
	}))
	mux.HandleFunc("/vpn/auto/dead-preview", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		auto.mu.Lock()
		del := auto.cfg.DeadData
		auto.mu.Unlock()
		list, err := auto.deadRound(d, del, true)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"torrents": list})
	}))
	mux.HandleFunc("/vpn/auto/found", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]any{"found": detectCached()})
	}))
	mux.HandleFunc("/vpn/auto/detect", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		found := detectServices()
		detectMu.Lock()
		detectList, detectAt = found, time.Now()
		detectMu.Unlock()
		if err := auto.applyDetected(found); err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"found": found, "auto": auto.view()})
	}))
	mux.HandleFunc("/vpn/crossseed", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			ID int `json:"id"`
		}
		if err := readJSON(r, &in, 4096); err != nil || in.ID <= 0 {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		n, err := auto.crossSeed(d, in.ID)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]int{"added": n})
	}))
}

var nordHostRe = regexp.MustCompile(`^[a-z0-9-]+(\.[a-z0-9-]+)*\.nordvpn\.com$`)
