package main

// Backups of the helper's settings (and a copy of Transmission's) to a NAS
// folder: by hand, or every few days, keeping the newest few. Logins, API
// keys and the NordVPN token go in only when asked for, and then the file is
// readable by root only.

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

const backupPrefix = "nordvpn-transmission-"

type backupItem struct {
	name   string // name inside the archive
	path   string
	secret bool
}

func backupItems() []backupItem {
	return []backupItem{
		{"config.json", filepath.Join(varDir, "config.json"), false}, // token removed unless secrets
		{"rss.json", rssFeedsPath(), false},
		{"automation.json", autoPath(), false},
		{"automation-keys.json", autoSecPath(), true},
		{"transmission-login", rssLoginPath(), true},
		{"smtp-password", mailPasswordPath(), true},
		{"push-key.json", pushKeyPath(), true},
		{"push-devices.json", pushSubsPath(), true},
	}
}

type BackupFile struct {
	Name    string    `json:"name"`
	Size    int64     `json:"size"`
	At      time.Time `json:"at"`
	Secrets bool      `json:"secrets"`
}

// makeBackup writes one archive into dir.
func (d *daemon) makeBackup(dir string, secrets bool) (BackupFile, error) {
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		if err := os.MkdirAll(dir, 0755); err != nil {
			return BackupFile{}, err
		}
		// Owned like the folder it's in, so the person who chose it can open it.
		if pfi, err := os.Stat(filepath.Dir(dir)); err == nil {
			uid, gid := statOwner(pfi)
			_ = os.Chown(dir, uid, gid)
		}
	}
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	add := func(name string, b []byte) error {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0600, Size: int64(len(b)), ModTime: time.Now()}); err != nil {
			return err
		}
		_, err := tw.Write(b)
		return err
	}
	for _, it := range backupItems() {
		if it.secret && !secrets {
			continue
		}
		b, err := os.ReadFile(it.path)
		if err != nil {
			continue
		}
		if it.name == "config.json" && !secrets {
			var m map[string]any
			if json.Unmarshal(b, &m) == nil {
				delete(m, "token")
				b, _ = json.MarshalIndent(m, "", "  ")
			}
		}
		if err := add(it.name, b); err != nil {
			return BackupFile{}, err
		}
	}
	// Transmission's own settings, for reference or to put back by hand.
	d.mu.Lock()
	t := d.tr
	d.mu.Unlock()
	if t != nil {
		if b, err := os.ReadFile(t.Settings); err == nil {
			if !secrets {
				var m map[string]any
				if json.Unmarshal(b, &m) == nil {
					delete(m, "rpc-password")
					b, _ = json.MarshalIndent(m, "", "    ")
				}
			}
			_ = add("transmission/settings.json", b)
		}
	}
	if err := tw.Close(); err != nil {
		return BackupFile{}, err
	}
	if err := gz.Close(); err != nil {
		return BackupFile{}, err
	}
	now := time.Now()
	kind := ""
	if secrets {
		kind = "-with-keys"
	}
	name := backupPrefix + now.Format("2006-01-02-1504") + kind + ".tar.gz"
	mode, uid, gid := os.FileMode(0644), -1, -1
	if secrets {
		mode, uid, gid = 0600, 0, 0
	} else if fi, err := os.Stat(dir); err == nil {
		// Owned like the folder, so the person who made it can open the file.
		uid, gid = statOwner(fi)
	}
	if err := writeFileAtomic(filepath.Join(dir, name), buf.Bytes(), mode, uid, gid); err != nil {
		return BackupFile{}, err
	}
	return BackupFile{Name: name, Size: int64(buf.Len()), At: now, Secrets: secrets}, nil
}

func listBackups(dir string) []BackupFile {
	out := []BackupFile{}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, backupPrefix) || !strings.HasSuffix(n, ".tar.gz") {
			continue
		}
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, BackupFile{Name: n, Size: fi.Size(), At: fi.ModTime(), Secrets: strings.Contains(n, "-with-keys")})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name > out[j].Name })
	return out
}

// pruneBackups keeps the newest keep archives.
func pruneBackups(dir string, keep int) {
	if keep <= 0 {
		return
	}
	for i, b := range listBackups(dir) {
		if i >= keep {
			_ = os.Remove(filepath.Join(dir, b.Name))
		}
	}
}

// restoreBackup puts the helper's settings back from an archive. The
// NordVPN token and the logins are kept when the archive has none.
// Transmission's own settings are not touched: the archive has a copy.
func (d *daemon) restoreBackup(dir, name string) ([]string, error) {
	if strings.ContainsAny(name, "/\\") || !strings.HasPrefix(name, backupPrefix) {
		return nil, errors.New("not one of the backups")
	}
	f, err := os.Open(filepath.Join(dir, name))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	tr := tar.NewReader(gz)
	where := map[string]backupItem{}
	for _, it := range backupItems() {
		where[it.name] = it
	}
	var restored []string
	// Whatever got written is taken into use, even if the backup breaks off
	// part-way: otherwise the running helper would write its old settings
	// back over the restored ones.
	defer func() {
		if len(restored) == 0 {
			return
		}
		auto.mu.Lock()
		auto.loaded = false
		auto.load()
		auto.mu.Unlock()
		rss.mu.Lock()
		rss.loaded = false
		rss.mu.Unlock()
		d.reconnect.Store(true)
		d.kick()
	}()
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return restored, err
		}
		it, ok := where[h.Name]
		if !ok || h.Size > 4<<20 {
			continue
		}
		b, err := io.ReadAll(io.LimitReader(tr, 4<<20))
		if err != nil {
			return restored, err
		}
		uid, gid, mode := 0, 0, os.FileMode(0600)
		if !it.secret {
			uid, gid = varOwner()
		}
		if it.name == "config.json" {
			var m map[string]any
			if json.Unmarshal(b, &m) != nil {
				continue
			}
			cur, curErr := loadConfig()
			if _, ok := m["token"]; !ok && curErr == nil && cur.Token != "" {
				m["token"] = cur.Token
			}
			// The control port stays as it is now: the helper is listening
			// on it, and the DSM window and the web UI are using it.
			delete(m, "api_port")
			if curErr == nil && cur.APIPort > 0 {
				m["api_port"] = cur.APIPort
			}
			b, _ = json.MarshalIndent(m, "", "  ")
		}
		if err := writeFileAtomic(it.path, b, mode, uid, gid); err != nil {
			return restored, err
		}
		restored = append(restored, it.name)
	}
	return restored, nil
}

// lastBackup: the newest automatic backup's time, for the folder it's in.
// Only the automation round uses it.
var lastBackup struct {
	dir string
	at  time.Time
}

func (e *autoEngine) backupRound(d *daemon, cfg AutoConfig) {
	if cfg.BackupDir == "" || cfg.BackupDays <= 0 {
		return
	}
	// When the newest backup was made is remembered, so the backup folder
	// (on the volume) is read once, not every 10 minutes.
	every := time.Duration(cfg.BackupDays) * 24 * time.Hour
	if lastBackup.dir != cfg.BackupDir {
		lastBackup.dir, lastBackup.at = cfg.BackupDir, time.Time{}
		if list := listBackups(cfg.BackupDir); len(list) > 0 {
			lastBackup.at = list[0].At
		}
	}
	if !lastBackup.at.IsZero() && time.Since(lastBackup.at) < every {
		return
	}
	b, err := d.makeBackup(cfg.BackupDir, cfg.BackupSecrets)
	if err == nil {
		lastBackup.at = time.Now()
	} else {
		lastBackup.at = time.Now().Add(-every + time.Hour) // a failed one is tried again in an hour
	}
	e.mu.Lock()
	if err != nil {
		e.event("error", "backup: "+err.Error())
	} else {
		e.event("backup", fmt.Sprintf("backed up to %s", filepath.Join(cfg.BackupDir, b.Name)))
	}
	e.saveState()
	e.mu.Unlock()
	keep := cfg.BackupKeep
	if keep <= 0 {
		keep = 10
	}
	pruneBackups(cfg.BackupDir, keep)
}

func statOwner(fi os.FileInfo) (int, int) {
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		return int(st.Uid), int(st.Gid)
	}
	return -1, -1
}
