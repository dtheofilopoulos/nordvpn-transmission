package main

// Updates the Transmissionic web UI from the web UI itself: the helper runs
// as root and knows Transmission's web folder, so "Update now" needs no SSH
// and no scheduled task. Same steps as Transmissionic's webui-updater.sh:
// download the release, check it, keep default.json and vpn.json, then swap
// folders with two renames so the page is never half-installed.

import (
	"archive/tar"
	"compress/gzip"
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
	mu sync.Mutex
	st WebUIState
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
	if b, err := os.ReadFile(filepath.Join(dir, "default.json")); err == nil && strings.Join(strings.Fields(string(b)), "") != "{}" {
		_ = os.WriteFile(filepath.Join(newDir, "default.json"), b, 0644)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "vpn.json")); err == nil {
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
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			return os.WriteFile(t, b, fi.Mode().Perm())
		}
		return nil
	})
}

func ownerOf(p string) (int, int) {
	if fi, err := os.Stat(p); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return int(st.Uid), int(st.Gid)
		}
	}
	return -1, -1
}
