package main

// Updates the Transmissionic web UI from the web UI itself: the helper runs
// as root and knows Transmission's web folder, so "Update now" needs no SSH
// and no scheduled task. Same steps as Transmissionic's webui-updater.sh:
// download the release, check it, keep default.json and vpn.json, then swap
// folders with two renames so the page is never half-installed.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"time"
)

const webuiRepo = "dtheofilopoulos/Transmissionic"

var webuiBase = envOr("NORDVPND_WEBUI_RELEASES", "https://github.com/"+webuiRepo+"/releases")

type WebUIState struct {
	Running   bool      `json:"running"`
	Step      string    `json:"step,omitempty"`
	Installed string    `json:"installed,omitempty"`
	Latest    string    `json:"latest,omitempty"`
	Error     string    `json:"error,omitempty"`
	Done      time.Time `json:"done,omitzero"`
}

type webuiUpdater struct {
	mu         sync.Mutex
	st         WebUIState
	restoreTry time.Time // last automatic reinstall (tried at most every 30 minutes)
	archiveTry time.Time // last time a stray default web UI was archived
}

var webui = &webuiUpdater{}

var tagRe = regexp.MustCompile(`^v?\d+(\.\d+){1,3}([-.][0-9A-Za-z.]+)?$`)

func (u *webuiUpdater) state(dir string) WebUIState {
	u.mu.Lock()
	defer u.mu.Unlock()
	s := u.st
	if dir != "" {
		s.Installed = installedWebUI(dir)
	}
	return s
}

func (u *webuiUpdater) step(s string) {
	u.mu.Lock()
	u.st.Step = s
	u.mu.Unlock()
}

func installedWebUI(dir string) string {
	b, err := os.ReadFile(filepath.Join(dir, "version.txt"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// latestWebUI reads the tag the "latest release" page redirects to.
func latestWebUI() (string, error) {
	c := &http.Client{Timeout: 30 * time.Second}
	resp, err := c.Get(webuiBase + "/latest")
	if err != nil {
		return "", fmt.Errorf("couldn't reach GitHub: %v", err)
	}
	resp.Body.Close()
	tag := path.Base(resp.Request.URL.Path)
	if !tagRe.MatchString(tag) {
		return "", errors.New("couldn't read the latest release from GitHub")
	}
	return tag, nil
}

// start runs the update in the background; the web UI polls the state.
func (u *webuiUpdater) start(dir string) error {
	if dir == "" {
		return errors.New("Transmission's web folder wasn't found (is Transmission running?)")
	}
	if _, err := os.Stat(dir + ".keep-original"); err == nil {
		return errors.New("Transmission's original web UI was restored on purpose; reinstall Transmissionic with the updater's --force")
	}
	u.mu.Lock()
	if u.st.Running {
		u.mu.Unlock()
		return errors.New("an update is already running")
	}
	u.st = WebUIState{Running: true, Step: "checking"}
	u.mu.Unlock()
	go func() {
		tag, err := u.install(dir)
		u.mu.Lock()
		u.st.Running, u.st.Step, u.st.Done, u.st.Latest = false, "", time.Now(), tag
		if err != nil {
			u.st.Error = err.Error()
			log.Printf("web UI update failed: %v", err)
		} else {
			log.Printf("web UI updated to %s", tag)
		}
		u.mu.Unlock()
	}()
	return nil
}

func (u *webuiUpdater) install(dir string) (string, error) {
	tag, err := latestWebUI()
	if err != nil {
		return "", err
	}
	u.step("downloading")
	url := fmt.Sprintf("%s/download/%s/Transmissionic-webui-%s.tar.gz", webuiBase, tag, tag)
	c := &http.Client{Timeout: 5 * time.Minute}
	resp, err := c.Get(url)
	if err != nil {
		return tag, fmt.Errorf("download failed: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return tag, fmt.Errorf("download failed: HTTP %d", resp.StatusCode)
	}
	parent := filepath.Dir(dir)
	tmp, err := os.MkdirTemp(parent, ".transmissionic.")
	if err != nil {
		return tag, fmt.Errorf("couldn't create a work folder next to %s: %v", dir, err)
	}
	defer os.RemoveAll(tmp)
	newDir := filepath.Join(tmp, "new")
	u.step("unpacking")
	if err := untarGz(io.LimitReader(resp.Body, 200<<20), newDir); err != nil {
		return tag, fmt.Errorf("couldn't unpack the download: %v", err)
	}
	if fi, err := os.Stat(filepath.Join(newDir, "index.html")); err != nil || fi.IsDir() {
		return tag, errors.New("the download doesn't contain index.html")
	}
	u.step("installing")
	// Keep Transmission's own web UI the first time.
	if b, _ := os.ReadFile(filepath.Join(dir, "index.html")); !strings.Contains(strings.ToLower(string(b)), "transmissionic") {
		if _, err := os.Stat(dir + ".original"); os.IsNotExist(err) {
			if err := copyTree(dir, dir+".original"); err != nil {
				return tag, fmt.Errorf("couldn't back up the original web UI: %v", err)
			}
		}
	}
	// A customised default.json, and the VPN status file.
	// (Transmission's user owns that folder: only plain JSON files are taken,
	// never what a link points at.)
	if b := readPlainFile(filepath.Join(dir, "default.json"), 1<<20); b != nil && json.Valid(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))) && strings.Join(strings.Fields(string(b)), "") != "{}" {
		_ = os.WriteFile(filepath.Join(newDir, "default.json"), b, 0644)
	}
	if b := readPlainFile(filepath.Join(dir, "vpn.json"), 1<<20); b != nil && json.Valid(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf"))) {
		_ = os.WriteFile(filepath.Join(newDir, "vpn.json"), b, 0644)
	}
	// Same owner as the current folder.
	uid, gid := ownerOf(dir)
	_ = filepath.Walk(newDir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return nil
		}
		mode := os.FileMode(0644)
		if fi.IsDir() {
			mode = 0755
		}
		_ = os.Chmod(p, mode)
		if uid >= 0 {
			_ = os.Lchown(p, uid, gid)
		}
		return nil
	})
	prev := dir + ".previous"
	_ = os.RemoveAll(prev)
	if err := os.Rename(dir, prev); err != nil {
		return tag, fmt.Errorf("couldn't replace %s: %v", dir, err)
	}
	if err := os.Rename(newDir, dir); err != nil {
		_ = os.Rename(prev, dir)
		return tag, fmt.Errorf("couldn't install into %s; the previous version was kept: %v", dir, err)
	}
	_ = os.RemoveAll(prev)
	_ = os.RemoveAll(dir + ".transmissionic")
	status := fmt.Sprintf(`{"installed":%q,"lastRun":%d,"repo":%q}`+"\n", tag, time.Now().Unix(), webuiRepo)
	_ = os.WriteFile(filepath.Join(dir, "updater.json"), []byte(status), 0644)
	if uid >= 0 {
		_ = os.Lchown(filepath.Join(dir, "updater.json"), uid, gid)
	}
	return tag, nil
}

// untarGz unpacks regular files and folders only, and nothing outside dst.
func untarGz(r io.Reader, dst string) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return err
	}
	tr := tar.NewReader(gz)
	if err := os.MkdirAll(dst, 0755); err != nil {
		return err
	}
	files := 0
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		name := path.Clean(strings.TrimPrefix(h.Name, "./"))
		if name == "." {
			continue
		}
		if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return fmt.Errorf("unsafe path %q in the archive", h.Name)
		}
		p := filepath.Join(dst, filepath.FromSlash(name))
		switch h.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(p, 0755); err != nil {
				return err
			}
		case tar.TypeReg:
			if files++; files > 5000 {
				return errors.New("too many files in the archive")
			}
			if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
				return err
			}
			f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, io.LimitReader(tr, 50<<20))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
		default:
			// links and devices: not part of a web UI, skipped
		}
	}
	if files == 0 {
		return errors.New("the archive is empty")
	}
	return nil
}

func copyTree(src, dst string) error {
	return filepath.Walk(src, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		t := filepath.Join(dst, rel)
		switch {
		case fi.IsDir():
			return os.MkdirAll(t, fi.Mode().Perm()|0700)
		case fi.Mode().IsRegular():
			b := readPlainFile(p, 64<<20)
			if b == nil {
				return nil // replaced by a link meanwhile, or too big: not copied
			}
			return os.WriteFile(t, b, fi.Mode().Perm())
		}
		return nil
	})
}

// readPlainFile: a regular file's content (never through a link), at most
// max bytes, or nil.
func readPlainFile(p string, max int64) []byte {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, max+1))
	if err != nil || int64(len(b)) > max {
		return nil
	}
	return b
}

func ownerOf(p string) (int, int) {
	if fi, err := os.Stat(p); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return int(st.Uid), int(st.Gid)
		}
	}
	return -1, -1
}

// --- keeping Transmissionic after Transmission updates -------------------------

// A Transmission package update replaces its web folder, Transmissionic and
// everything next to it included. The helper notices within a minute and
// installs Transmissionic again, if it's in use here: it remembers seeing it
// (in its own folder, which updates don't touch), or DSM's Task Scheduler
// has a Transmissionic updater task.

func webuiMarker() string { return filepath.Join(rootDir, "webui-in-use") }

var schedulerDB = "/usr/syno/etc/esynoscheduler/esynoscheduler.db"

func schedulerHasUpdater() bool {
	b, err := os.ReadFile(schedulerDB)
	if err != nil {
		return false
	}
	s := strings.ToLower(string(b))
	return strings.Contains(s, "webui-updater") || strings.Contains(s, "transmissionic")
}

func isTransmissionic(dir string) (bool, error) {
	b, err := os.ReadFile(filepath.Join(dir, "index.html"))
	if err != nil {
		return false, err
	}
	return strings.Contains(strings.ToLower(string(b)), "transmissionic"), nil
}

// keep checks the web folder and puts Transmissionic back when needed.
// keepWatch: the wait for a reinstall to finish (tests wait for it too).
var keepWatch sync.WaitGroup

func (u *webuiUpdater) keep(dir string) {
	if dir == "" {
		return
	}
	ours, err := isTransmissionic(dir)
	if err != nil {
		return
	}
	if ours {
		if _, err := os.Stat(webuiMarker()); os.IsNotExist(err) {
			_ = os.MkdirAll(rootDir, 0700)
			_ = os.WriteFile(webuiMarker(), []byte(time.Now().UTC().Format(time.RFC3339)+"\n"), 0600)
		}
		return
	}
	if _, err := os.Stat(dir + ".keep-original"); err == nil {
		return // the original web UI was put back on purpose
	}
	_, err = os.Stat(webuiMarker())
	if err != nil && !schedulerHasUpdater() {
		return // Transmissionic isn't used here
	}
	u.mu.Lock()
	recent := !u.restoreTry.IsZero() && time.Since(u.restoreTry) < 30*time.Minute
	if u.st.Running || recent {
		u.mu.Unlock()
		return
	}
	u.restoreTry = time.Now()
	u.mu.Unlock()
	log.Printf("Transmission's web folder has its own web UI again (a Transmission update?): installing Transmissionic")
	// The stock UI there now is the new Transmission's: that's the one to keep
	// as the original, not the old copy.
	_ = os.RemoveAll(dir + ".original")
	if err := u.start(dir); err != nil {
		log.Printf("couldn't start installing Transmissionic: %v", err)
		return
	}
	keepWatch.Add(1)
	go func() {
		defer keepWatch.Done()
		for i := 0; i < 600; i++ {
			time.Sleep(time.Second)
			if s := u.state(""); !s.Running {
				cfg, _ := loadConfig()
				if s.Error == "" {
					restoredNotify(cfg, "download", "Transmissionic is back", "Transmission was updated and replaced its web UI; Transmissionic "+s.Latest+" is installed again.")
				} else {
					log.Printf("reinstalling Transmissionic failed: %s (trying again in 30 minutes)", s.Error)
				}
				return
			}
		}
	}()
}

// restoredNotify is replaced in tests (no real notifications from them).
var restoredNotify = logNotify

func (d *daemon) watchWebUI() {
	time.Sleep(45 * time.Second)
	var goneChecked time.Time // zero until GitHub gave a clear answer
	var goneTried time.Time
	for {
		// The Transmission the VPN loop already found (it looks every few
		// seconds); a scan of its own only when that one isn't known yet.
		d.mu.Lock()
		known := d.tr
		d.mu.Unlock()
		if cfg, err := loadConfig(); err == nil {
			t := known
			if t == nil {
				t, _ = findTransmission(cfg)
			}
			if t != nil {
				dirs := webDirsFound(t)
				if moved := webui.archiveStray(dirs); len(moved) > 0 {
					d.afterArchive(cfg, t, moved)
				} else if len(dirs) > 0 {
					webui.keep(dirs[0])
					// Until GitHub gives a clear answer (no release yet,
					// offline, rate-limited), asked again hourly.
					if goneChecked.IsZero() && time.Since(goneTried) > time.Hour {
						goneTried = time.Now()
						if webui.replaceIfGone(dirs[0]) {
							goneChecked = time.Now()
						}
					}
				}
			}
		}
		time.Sleep(time.Minute)
	}
}

// archiveStray handles a stock web interface that Transmission finds before
// Transmissionic: Transmission serves the first folder in its search order
// that has an index.html, so a copy of the default interface in its home
// folder (~/.local/share/transmission/public_html, left by an update or an
// older install) or in /usr/local/share hides Transmissionic in the package
// folder. Those copies are renamed to <folder>.stock-<date>, so they are kept
// but no longer found. dirs is webDirsFound's list, served first.
func (u *webuiUpdater) archiveStray(dirs []string) []string {
	if len(dirs) < 2 {
		return nil
	}
	ours := -1
	for i, d := range dirs {
		if ok, _ := isTransmissionic(d); ok {
			ours = i
			break
		}
	}
	if ours <= 0 {
		return nil // nothing hidden: keep() handles the served folder
	}
	u.mu.Lock()
	if !u.archiveTry.IsZero() && time.Since(u.archiveTry) < 30*time.Minute {
		u.mu.Unlock()
		return nil
	}
	u.archiveTry = time.Now()
	u.mu.Unlock()
	var moved []string
	for _, d := range dirs[:ours] {
		if _, err := os.Stat(d + ".keep-original"); err == nil {
			return moved // the stock interface there is wanted
		}
		to := d + ".stock-" + time.Now().Format("20060102")
		for i := 2; ; i++ {
			if _, err := os.Lstat(to); os.IsNotExist(err) {
				break
			}
			to = d + ".stock-" + time.Now().Format("20060102") + fmt.Sprintf("-%d", i)
		}
		if err := os.Rename(d, to); err != nil {
			log.Printf("couldn't archive the default web UI in %s: %v", d, err)
			return moved
		}
		log.Printf("archived the default web UI that hid Transmissionic: %s -> %s", procPath(d), filepath.Base(to))
		moved = append(moved, procPath(d))
	}
	return moved
}

// procPath drops the /proc/<pid>/root prefix, for messages.
func procPath(p string) string {
	if m := procRootRe.FindString(p); m != "" {
		return "/" + strings.TrimPrefix(p, m)
	}
	return p
}

var procRootRe = regexp.MustCompile(`^/proc/\d+/root/`)

// afterArchive restarts Transmission, which picks its web folder when it
// starts, so it serves Transmissionic.
func (d *daemon) afterArchive(cfg Config, t *Transmission, moved []string) {
	if !t.canRestart() {
		log.Printf("restart Transmission to see Transmissionic again")
		return
	}
	go func() {
		err := t.restart(func(string) error { return nil })
		if err != nil {
			log.Printf("couldn't restart Transmission after archiving its default web UI: %v", err)
			return
		}
		restoredNotify(cfg, "download", "Transmissionic is back", "Transmission was serving its default web UI from "+strings.Join(moved, ", ")+". That copy was archived (renamed to .stock-<date>) and Transmission restarted.")
	}()
}

// replaceIfGone installs the latest web UI when the one installed belongs to
// a release that no longer exists (the releases were renumbered, so the web
// UI's own update check, which only offers higher numbers, would never offer
// the new one). It reports whether it got a clear answer: done or nothing to
// do. On false (GitHub unreachable, no release yet) it is asked again later.
func (u *webuiUpdater) replaceIfGone(dir string) bool {
	if _, err := os.Stat(dir + ".keep-original"); err == nil {
		return true // the original web UI was put back on purpose
	}
	if ok, _ := isTransmissionic(dir); !ok {
		return true
	}
	cur := installedWebUI(dir)
	if cur == "" || !tagRe.MatchString(cur) {
		return true
	}
	latest, err := latestWebUI()
	if err != nil {
		return false
	}
	if strings.TrimPrefix(latest, "v") == strings.TrimPrefix(cur, "v") {
		return true
	}
	c := &http.Client{Timeout: 30 * time.Second}
	resp, err := c.Get(webuiBase + "/tag/v" + strings.TrimPrefix(cur, "v"))
	if err != nil {
		return false
	}
	resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
	case resp.StatusCode < 300:
		return true // still released: the web UI's own check handles it
	default:
		return false
	}
	log.Printf("web UI %s is no longer released; installing %s", cur, latest)
	if err := u.start(dir); err != nil {
		log.Printf("web UI replacement didn't start: %v", err)
		return false
	}
	return true
}
