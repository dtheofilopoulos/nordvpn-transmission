package main

// Connection history: per day, how long Transmission was protected, how often
// the VPN moved to another server or dropped, and what went through the
// tunnel. Thirty days are kept, in the helper's own folder.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"
)

type Day struct {
	Date       string `json:"date"`       // YYYY-MM-DD, NAS time
	Protected  int64  `json:"protected"`  // seconds
	On         int64  `json:"on"`         // seconds the VPN was switched on
	Reconnects int    `json:"reconnects"` // moves to another server
	Drops      int    `json:"drops"`      // times protection was lost
	Rx         int64  `json:"rx"`
	Tx         int64  `json:"tx"`
}

type history struct {
	mu     sync.Mutex
	days   map[string]*Day
	last   time.Time
	rx, tx int64  // tunnel counters at the last step
	server string // server at the last step
	secure bool
	saved  time.Time
	loaded bool
}

func historyPath() string { return filepath.Join(rootDir, "history.json") }

func (h *history) load() {
	h.days = map[string]*Day{}
	b, err := os.ReadFile(historyPath())
	if err != nil {
		return
	}
	var list []Day
	if json.Unmarshal(b, &list) == nil {
		for i := range list {
			d := list[i]
			h.days[d.Date] = &d
		}
	}
}

// record adds one step's worth of status to today's figures.
func (h *history) record(s *Status, rx, tx int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.loaded {
		h.load()
		h.loaded = true
	}
	now := time.Now()
	day := h.day(now)
	if !h.last.IsZero() {
		dt := int64(now.Sub(h.last).Seconds())
		if dt > 0 && dt < 120 { // a long gap means the helper wasn't running
			if s.Enabled {
				day.On += dt
			}
			if s.Secure {
				day.Protected += dt
			}
		}
	}
	// Traffic: the tunnel's counters restart with every server.
	if s.Connected {
		if s.Server == h.server && rx >= h.rx && tx >= h.tx {
			day.Rx += rx - h.rx
			day.Tx += tx - h.tx
		} else {
			day.Rx += rx
			day.Tx += tx
		}
		if h.server != "" && s.Server != h.server {
			day.Reconnects++
		}
		h.rx, h.tx, h.server = rx, tx, s.Server
	}
	if h.secure && !s.Secure && s.Enabled {
		day.Drops++
	}
	h.secure, h.last = s.Secure, now
	// Saved hourly (and when the helper stops and at midnight), not every
	// minute: the file is on the volume, and writing it keeps the disks awake.
	if now.Sub(h.saved) > time.Hour || now.Format("2006-01-02") != h.saved.Format("2006-01-02") {
		h.save()
		h.saved = now
	}
}

func (h *history) day(t time.Time) *Day {
	k := t.Format("2006-01-02")
	d, ok := h.days[k]
	if !ok {
		d = &Day{Date: k}
		h.days[k] = d
		cut := t.AddDate(0, 0, -30).Format("2006-01-02")
		for k := range h.days {
			if k < cut {
				delete(h.days, k)
			}
		}
	}
	return d
}

func (h *history) list() []Day {
	out := make([]Day, 0, len(h.days))
	for _, d := range h.days {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	return out
}

func (h *history) save() {
	b, _ := json.Marshal(h.list())
	_ = os.MkdirAll(rootDir, 0700)
	_ = writeFileAtomic(historyPath(), b, 0600, 0, 0)
}

// Recent returns the last n days, oldest first, with empty days filled in.
func (h *history) Recent(n int) []Day {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.loaded {
		h.load()
		h.loaded = true
	}
	out := make([]Day, 0, n)
	now := time.Now()
	for i := n - 1; i >= 0; i-- {
		k := now.AddDate(0, 0, -i).Format("2006-01-02")
		if d, ok := h.days[k]; ok {
			out = append(out, *d)
		} else {
			out = append(out, Day{Date: k})
		}
	}
	return out
}
