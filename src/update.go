package main

// Self-update. Package Center doesn't reliably notice new versions in a
// third-party source, so the helper (which runs as root) checks the same
// source itself and installs newer versions with synopkg.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	updateIndex = "https://dtheofilopoulos.github.io/nordvpn-transmission/index.json"
	updateEvery = 3 * time.Hour
)

type UpdateInfo struct {
	Auto       bool   `json:"auto"`
	Latest     string `json:"latest,omitempty"`
	Available  bool   `json:"available,omitempty"`
	Checked    string `json:"checked,omitempty"`
	Installing bool   `json:"installing,omitempty"`
	Error      string `json:"error,omitempty"`
}

var (
	updMu   sync.Mutex
	updInfo UpdateInfo
	updNow  = make(chan struct{}, 1)
)

func autoUpdateOn(c Config) bool { return c.AutoUpdate == nil || *c.AutoUpdate }

func updateStatus() UpdateInfo {
	updMu.Lock()
	defer updMu.Unlock()
	u := updInfo
	c, _ := loadConfig()
	u.Auto = autoUpdateOn(c)
	u.Available = u.Latest != "" && versionLess(version, u.Latest)
	return u
}

func checkUpdateSoon() {
	select {
	case updNow <- struct{}{}:
	default:
	}
}

// versionLess compares versions such as "1.2.6-0011" field by field.
func versionLess(a, b string) bool {
	split := func(s string) []int {
		var out []int
		for _, f := range strings.FieldsFunc(s, func(r rune) bool { return r == '.' || r == '-' }) {
			n, _ := strconv.Atoi(f)
			out = append(out, n)
		}
		return out
	}
	x, y := split(a), split(b)
	for i := 0; i < len(x) || i < len(y); i++ {
		var p, q int
		if i < len(x) {
			p = x[i]
		}
		if i < len(y) {
			q = y[i]
		}
		if p != q {
			return p < q
		}
	}
	return false
}

type indexPkg struct {
	Package string `json:"package"`
	Version string `json:"version"`
	Link    string `json:"link"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
}

func fetchIndex() (indexPkg, error) {
	var idx struct {
		Packages []indexPkg `json:"packages"`
	}
	cl := &http.Client{Timeout: 30 * time.Second}
	req, _ := http.NewRequest("GET", updateIndex+"?t="+strconv.FormatInt(time.Now().Unix(), 10), nil)
	req.Header.Set("Cache-Control", "no-cache")
	resp, err := cl.Do(req)
	if err != nil {
		return indexPkg{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return indexPkg{}, fmt.Errorf("update source: HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&idx); err != nil {
		return indexPkg{}, err
	}
	for _, p := range idx.Packages {
		if p.Package == pkgName {
			return p, nil
		}
	}
	return indexPkg{}, errors.New("update source doesn't list this package")
}

func download(p indexPkg) (string, error) {
	if !strings.HasPrefix(p.Link, "https://github.com/dtheofilopoulos/nordvpn-transmission/") {
		return "", errors.New("unexpected download address")
	}
	if len(p.SHA256) != 64 {
		return "", errors.New("update source has no checksum")
	}
	cl := &http.Client{Timeout: 10 * time.Minute}
	resp, err := cl.Get(p.Link)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("download: HTTP %d", resp.StatusCode)
	}
	f, err := os.CreateTemp("", "nordvpn-transmission-*.spk")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, err = io.Copy(io.MultiWriter(f, h), io.LimitReader(resp.Body, 200<<20))
	f.Close()
	if err == nil && hex.EncodeToString(h.Sum(nil)) != strings.ToLower(p.SHA256) {
		err = errors.New("download checksum doesn't match; not installing it")
	}
	if err != nil {
		os.Remove(f.Name())
		return "", err
	}
	return f.Name(), nil
}

func updateOnce(force bool) {
	c, _ := loadConfig()
	if !force && !autoUpdateOn(c) {
		return
	}
	p, err := fetchIndex()
	updMu.Lock()
	updInfo.Checked = time.Now().UTC().Format(time.RFC3339)
	if err != nil {
		updInfo.Error = err.Error()
		updMu.Unlock()
		return
	}
	updInfo.Latest, updInfo.Error = p.Version, ""
	updMu.Unlock()
	if !versionLess(version, p.Version) || (!force && !autoUpdateOn(c)) {
		return
	}
	log.Printf("installing update %s (running %s)", p.Version, version)
	updMu.Lock()
	updInfo.Installing = true
	updMu.Unlock()
	err = install(p)
	updMu.Lock()
	updInfo.Installing = false
	if err != nil {
		updInfo.Error = err.Error()
	}
	updMu.Unlock()
	if err != nil {
		log.Printf("update failed: %v", err)
	}
	// On success the main loop sees the new binary and restarts into it.
}

func install(p indexPkg) error {
	file, err := download(p)
	if err != nil {
		return err
	}
	defer os.Remove(file)
	wasOn := wantedOn()
	if out, err := run("synopkg", "install", file); err != nil {
		return fmt.Errorf("synopkg install: %s", firstLine(out, err))
	}
	// synopkg leaves an upgraded package stopped on some DSM builds.
	if wasOn {
		_, _ = run("synopkg", "start", pkgName)
	}
	log.Printf("update %s installed", p.Version)
	return nil
}

func firstLine(out string, err error) string {
	if out == "" {
		return err.Error()
	}
	if len(out) > 300 {
		out = out[:300]
	}
	return out
}

func runUpdater() {
	if os.Getenv("NORDVPND_VARDIR") != "" {
		return // test or container run: nothing to update
	}
	if _, err := exec.LookPath("synopkg"); err != nil {
		if _, err := os.Stat("/usr/syno/bin/synopkg"); err != nil {
			return
		}
	}
	time.Sleep(2 * time.Minute) // let the tunnel come up first
	for {
		updateOnce(false)
		select {
		case <-updNow:
			updateOnce(true)
		case <-time.After(updateEvery):
		}
	}
}
