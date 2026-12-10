package main

import (
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
)

// What automation removes can be put back: the torrent itself (its .torrent
// file, or its magnet link) is kept for two weeks, with where it was and its
// labels. Files deleted with it are DSM's Recycle Bin's business, not ours;
// a torrent put back without them downloads again.

type RemovedTorrent struct {
	Hash        string    `json:"hash"`
	Name        string    `json:"name"`
	Dir         string    `json:"dir"`
	Labels      []string  `json:"labels,omitempty"`
	Why         string    `json:"why"`
	DataDeleted bool      `json:"data_deleted"`
	Magnet      string    `json:"magnet,omitempty"`
	HasFile     bool      `json:"has_file"`
	At          time.Time `json:"at"`
}

const (
	removedKeep    = 14 * 24 * time.Hour
	removedMax     = 100
	removedMaxFile = 8 << 20
)

var hashRe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)

func removedDir() string { return filepath.Join(rootDir, "removed") }
func removedFile(hash string) string {
	return filepath.Join(removedDir(), hash+".torrent")
}

// keepRemoved remembers a torrent that is about to be removed. Best effort:
// a torrent that can't be remembered is still removed.
func (e *autoEngine) keepRemoved(d *daemon, id int, why string, dataDeleted bool) {
	ts, err := d.torrentsFull([]int{id}, "id", "hashString", "name", "downloadDir", "labels", "torrentFile", "magnetLink")
	if err != nil || len(ts) == 0 {
		return
	}
	t := ts[0]
	hash := strings.ToLower(t.Hash)
	if !hashRe.MatchString(hash) {
		return
	}
	r := RemovedTorrent{Hash: hash, Name: t.Name, Dir: t.DownloadDir, Labels: t.Labels, Why: why, DataDeleted: dataDeleted,
		Magnet: t.MagnetLink, At: time.Now().UTC().Truncate(time.Second)}
	if t.TorrentFile != "" {
		// Read as root from a folder Transmission's user owns: never through
		// a link, never more than a .torrent's worth, and kept only when it
		// really is this torrent (its info hash matches). Anything else that
		// was put in its place is ignored and the magnet link is used.
		if b := readTorrentFile(d.hostPath(t.TorrentFile)); b != nil {
			if m, err := parseTorrent(b); err == nil && strings.EqualFold(m.Hash, hash) {
				_ = os.MkdirAll(removedDir(), 0700)
				r.HasFile = writeFileAtomic(removedFile(hash), b, 0600, 0, 0) == nil
			}
		}
	}
	if !r.HasFile && r.Magnet == "" {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	out := e.removedLog[:0:0]
	for _, x := range e.removedLog {
		if x.Hash != hash {
			out = append(out, x)
		}
	}
	e.removedLog = append(out, r)
	e.pruneRemoved()
}

// readTorrentFile: a regular file's content, at most removedMaxFile, or nil.
func readTorrentFile(p string) []byte {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi, err := f.Stat(); err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(f, removedMaxFile+1))
	if err != nil || len(b) > removedMaxFile {
		return nil
	}
	return b
}

// forgetRemoved drops a remembered torrent (its removal didn't happen).
// Called with the lock held.
func (e *autoEngine) forgetRemoved(hash string) {
	hash = strings.ToLower(hash)
	keep := e.removedLog[:0:0]
	for _, x := range e.removedLog {
		if x.Hash != hash {
			keep = append(keep, x)
		}
	}
	e.removedLog = keep
	if hashRe.MatchString(hash) {
		_ = os.Remove(removedFile(hash))
	}
}

// pruneRemoved drops what is older than two weeks or beyond the newest
// hundred, with its file. Called with the lock held; the caller saves.
func (e *autoEngine) pruneRemoved() {
	cut := time.Now().Add(-removedKeep)
	keep := e.removedLog[:0:0]
	for i, x := range e.removedLog {
		if x.At.Before(cut) || len(e.removedLog)-i > removedMax {
			_ = os.Remove(removedFile(x.Hash))
			continue
		}
		keep = append(keep, x)
	}
	e.removedLog = keep
}

// restoreRemoved adds a remembered torrent back where it was, with its labels.
func (e *autoEngine) restoreRemoved(d *daemon, hash string) (RemovedTorrent, error) {
	hash = strings.ToLower(strings.TrimSpace(hash))
	if !hashRe.MatchString(hash) {
		return RemovedTorrent{}, errors.New("Pick a torrent from the list.")
	}
	e.mu.Lock()
	var r *RemovedTorrent
	for i := range e.removedLog {
		if e.removedLog[i].Hash == hash {
			x := e.removedLog[i]
			r = &x
		}
	}
	e.mu.Unlock()
	if r == nil {
		return RemovedTorrent{}, errors.New("That torrent is no longer kept (they are kept for two weeks). Add it again from its site.")
	}
	args := map[string]any{"download-dir": r.Dir, "paused": false}
	if len(r.Labels) > 0 {
		args["labels"] = r.Labels
	}
	if b, err := os.ReadFile(removedFile(hash)); err == nil && r.HasFile {
		args["metainfo"] = base64.StdEncoding.EncodeToString(b)
	} else if r.Magnet != "" {
		args["filename"] = r.Magnet
	} else {
		return *r, errors.New("The kept copy of that torrent is gone. Add it again from its site.")
	}
	// (Already in the list again counts as put back.)
	if _, err := d.rpcCall("torrent-add", args, transmissionLogin()); err != nil {
		return *r, fmt.Errorf("Transmission didn't take it back: %v", err)
	}
	e.mu.Lock()
	e.forgetRemoved(hash)
	e.event("undo", r.Name+" put back")
	e.saveState()
	e.mu.Unlock()
	return *r, nil
}

func (d *daemon) undoRoutes(mux *http.ServeMux, guard guardFunc) {
	mux.HandleFunc("/vpn/auto/removed", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		auto.mu.Lock()
		auto.load()
		auto.pruneRemoved()
		list := append([]RemovedTorrent{}, auto.removedLog...)
		auto.mu.Unlock()
		for i := range list {
			list[i].Magnet = "" // may carry a tracker passkey; the page doesn't need it
		}
		for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 { // newest first
			list[i], list[j] = list[j], list[i]
		}
		reply(w, 200, map[string]any{"removed": list})
	}))
	mux.HandleFunc("/vpn/auto/removed/restore", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Hash string `json:"hash"`
		}
		if err := readJSON(r, &in, 4<<10); err != nil {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		t, err := auto.restoreRemoved(d, in.Hash)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"ok": true, "name": t.Name, "data_deleted": t.DataDeleted})
	}))
}
