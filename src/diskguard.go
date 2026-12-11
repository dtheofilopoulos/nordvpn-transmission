package main

import (
	"fmt"
	"sync"
	"time"
)

// dlDir: Transmission's download folder, as last asked (automation round only).
var dlDir struct {
	sync.Mutex
	dir string
	at  time.Time
}

// The low-disk guard: when the download folder's volume runs low, downloads
// are paused (seeding goes on) before the volume fills up and DSM, Jellyfin
// and everything else on it start failing. They start again by themselves
// once there is room. Only what the guard paused is started again.

// diskResumeAt: free space at which downloads start again. Above the limit
// by a tenth and at least 1 GB, so it doesn't switch back and forth.
func diskResumeAt(minGB int) int64 {
	gb := int64(1) << 30
	extra := int64(minGB) * gb / 10
	if extra < gb {
		extra = gb
	}
	return int64(minGB)*gb + extra
}

func (d *daemon) freeSpace() (int64, error) {
	// The download folder is asked for every 10 minutes, not every minute
	// (the automation round and the health check both use it).
	dlDir.Lock()
	dir, fresh := dlDir.dir, time.Since(dlDir.at) <= 10*time.Minute
	dlDir.Unlock()
	if dir == "" || !fresh {
		sess, err := d.rpcCall("session-get", map[string]any{"fields": []string{"download-dir"}}, transmissionLogin())
		if err != nil {
			return 0, err
		}
		dir, _ = sess["download-dir"].(string)
		dlDir.Lock()
		dlDir.dir, dlDir.at = dir, time.Now()
		dlDir.Unlock()
	}
	out, err := d.rpcCall("free-space", map[string]any{"path": dir}, transmissionLogin())
	if err != nil {
		return 0, err
	}
	n, ok := out["size-bytes"].(float64)
	if !ok || n < 0 {
		return 0, fmt.Errorf("Transmission couldn't tell the free space of %s", dir)
	}
	return int64(n), nil
}

func gbText(n int64) string { return fmt.Sprintf("%.1f GB", float64(n)/float64(1<<30)) }

func (e *autoEngine) diskRound(d *daemon, cfg AutoConfig) {
	e.mu.Lock()
	active := e.diskLow
	e.mu.Unlock()
	if cfg.DiskMinGB <= 0 {
		if active {
			e.diskRelease(d, "the low-space guard was switched off")
		}
		return
	}
	free, err := d.freeSpace()
	if err != nil {
		return // can't tell: nothing is changed on a guess
	}
	low := free < int64(cfg.DiskMinGB)<<30
	switch {
	case low:
		list, err := d.torrents("id", "hashString", "status")
		if err != nil {
			return
		}
		var ids []int
		var hashes []string
		for _, t := range list {
			if t.Status == 4 || t.Status == 3 { // downloading, waiting to download
				ids = append(ids, t.ID)
				hashes = append(hashes, t.Hash)
			}
		}
		if len(ids) > 0 {
			if _, err := d.rpcCall("torrent-stop", map[string]any{"ids": ids}, transmissionLogin()); err != nil {
				return
			}
		}
		e.mu.Lock()
		first := !e.diskLow
		e.diskLow = true
		have := map[string]bool{}
		for _, h := range e.diskStopped {
			have[h] = true
		}
		for _, h := range hashes {
			if !have[h] {
				e.diskStopped = append(e.diskStopped, h)
			}
		}
		if first {
			e.event("disk", fmt.Sprintf("Only %s free: downloads are paused (%d) until there is room again. Seeding goes on.", gbText(free), len(ids)))
		}
		if first || len(ids) > 0 {
			e.saveState()
		}
		e.mu.Unlock()
		if first {
			c, _ := loadConfig()
			go logNotify(c, "download", "Disk almost full", fmt.Sprintf("Only %s free, so downloads are paused until there is room again.", gbText(free)))
		}
	case active && free >= diskResumeAt(cfg.DiskMinGB):
		e.diskRelease(d, gbText(free)+" free again")
	}
}

// diskRelease starts what the guard paused, except what the streaming guard
// is holding (that one starts its own when playback ends).
func (e *autoEngine) diskRelease(d *daemon, why string) {
	e.mu.Lock()
	held := map[string]bool{}
	for _, h := range e.guardStopped {
		held[h] = true
	}
	var start []string
	for _, h := range e.diskStopped {
		if held[h] {
			continue
		}
		if e.guardOn && e.cfg.Guard == "pause" {
			// A film is playing with downloads paused: these wait for it
			// too, and start when the streaming guard lets go.
			e.guardStopped = append(e.guardStopped, h)
			continue
		}
		start = append(start, h)
	}
	e.mu.Unlock()
	if len(start) > 0 {
		if _, err := d.rpcCall("torrent-start", map[string]any{"ids": start}, transmissionLogin()); err != nil {
			return // tried again next round
		}
	}
	e.mu.Lock()
	e.diskLow, e.diskStopped = false, nil
	e.event("disk", fmt.Sprintf("Downloads started again (%s): %d", why, len(start)))
	e.saveState()
	e.mu.Unlock()
}
