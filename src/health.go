package main

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"
)

// The health line: everything that keeps this setup working, checked in
// one go, so the web UI can say "everything is fine" or name the one thing
// to fix (and where).

type HealthCheck struct {
	ID   string `json:"id"`
	OK   bool   `json:"ok"`
	Text string `json:"text"`          // what was found
	Fix  string `json:"fix,omitempty"` // what to do, when not ok
	// For the web UI's own wording in its language: which case this is,
	// and the number in it (days, bytes), if any.
	State string `json:"state"`
	Value int64  `json:"value,omitempty"`
}

type Health struct {
	OK     bool          `json:"ok"`
	Checks []HealthCheck `json:"checks"`
	At     time.Time     `json:"at"`
}

// bootUnit: the systemd unit root-helper.sh installs.
var bootUnit = "/etc/systemd/system/nordvpnd.service"

// pkgInfo: present when running as the Synology package (not in Docker).
var pkgInfo = pkgDir + "/INFO"

func (d *daemon) health() Health {
	d.mu.Lock()
	s, tr := d.snap, d.tr
	d.mu.Unlock()
	h := Health{At: time.Now().UTC().Truncate(time.Second)}
	add := func(id, state string, ok bool, text, fix string, value ...int64) {
		c := HealthCheck{ID: id, State: state, OK: ok, Text: text}
		if !ok {
			c.Fix = fix
		}
		if len(value) > 0 {
			c.Value = value[0]
		}
		h.Checks = append(h.Checks, c)
	}

	// The VPN
	switch {
	case !s.Enabled:
		add("vpn", "off", true, "The VPN is switched off.", "")
	case s.Secure:
		add("vpn", "ok", true, "Connected and Transmission is protected.", "")
	default:
		why := s.Error
		if why == "" {
			why = "Not connected yet."
		}
		add("vpn", "down", false, why, "Wait a minute; if it stays like this, check the NordVPN token in the package's settings window.")
	}

	// Started at every boot (a Synology package only: in Docker the
	// container's own restart policy does that)
	if _, err := os.Stat(pkgInfo); err == nil {
		if _, err := os.Stat(bootUnit); err == nil {
			add("boot", "ok", true, "Starts by itself after a restart of the NAS.", "")
		} else {
			add("boot", "missing", false, "Doesn't start by itself after a restart of the NAS.", "Run the Transmissionic updater task (or your own root-helper.sh boot task) once in Control Panel → Task Scheduler.")
		}
	}

	// Transmission and the login saved for automation
	auto.mu.Lock()
	auto.load()
	cfg := auto.cfg
	auto.mu.Unlock()
	trOK := false
	if tr == nil && s.Updated.IsZero() {
		// The helper has only just started and hasn't looked yet: no
		// verdict rather than a false "isn't running".
	} else if tr == nil {
		add("transmission", "not-running", false, "Transmission isn't running.", "Start it in Package Center.")
	} else if _, err := d.rpcCall("session-get", map[string]any{"fields": []string{"version"}}, transmissionLogin()); err != nil {
		msg := err.Error()
		if strings.Contains(msg, "login") {
			add("transmission", "login", false, "Transmission refuses the login saved on the NAS, so RSS and automation can't work.", "Enter it again: Settings → On the NAS → RSS feeds → Transmission login.")
		} else {
			add("transmission", "no-answer", false, "Transmission didn't answer: "+msg, "Check that Transmission is running in Package Center.")
		}
	} else {
		trOK = true
		add("transmission", "ok", true, "Transmission answers.", "")
	}

	// Backups, when they are on a schedule
	if cfg.BackupDir != "" && cfg.BackupDays > 0 {
		list := listBackups(cfg.BackupDir)
		late := time.Duration(cfg.BackupDays)*24*time.Hour + 6*time.Hour
		switch {
		case len(list) == 0:
			add("backup", "none", false, "No backup has been made yet.", "Settings → On the NAS → Backups → Back up now.")
		case time.Since(list[0].At) > late:
			days := int64(time.Since(list[0].At).Hours() / 24)
			text := fmt.Sprintf("The last backup was made %d days ago.", days)
			if days == 1 {
				text = "The last backup was made a day ago."
			}
			add("backup", "late", false, text, "Check the backup folder in Settings → On the NAS → Backups, then Back up now.", days)
		default:
			add("backup", "ok", true, "Backups are up to date.", "")
		}
	}

	// Room on the download volume
	if trOK {
		if free, err := d.freeSpace(); err == nil {
			// The low-disk guard's own limit; with the guard off, only a
			// volume that is all but full (under 1 GB) counts as low.
			min := int64(cfg.DiskMinGB) << 30
			if min == 0 {
				min = 1 << 30
			}
			if free < min {
				add("disk", "low", false, "Only "+gbText(free)+" free on the download volume.", "Free some space, or remove finished torrents with their files.", free)
			} else {
				add("disk", "ok", true, gbText(free)+" free on the download volume.", "", free)
			}
		}
	}

	h.OK = true
	for _, c := range h.Checks {
		h.OK = h.OK && c.OK
	}
	return h
}

func (d *daemon) healthRoutes(mux *http.ServeMux, guard guardFunc) {
	mux.HandleFunc("/vpn/health", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, d.health())
	}))
}
