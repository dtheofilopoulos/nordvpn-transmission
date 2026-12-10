package main

// Notifications: on the DSM desktop (DSM's own notifications) and by email,
// for example to a Pushover address that puts them on your phone.
//
// Events: the VPN connection was lost (the kill switch holds Transmission
// back) and came back; downloads that finished. Finished downloads are read
// from Transmission's own resume files, so no Transmission login is needed.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// NotifyStatus is what the settings window shows (the token itself isn't).
type NotifyStatus struct {
	DSM          bool   `json:"dsm"`
	DSMAvailable bool   `json:"dsm_available"`
	VPN          bool   `json:"vpn"`
	Downloads    bool   `json:"downloads"`
	MailTo       string `json:"mail_to,omitempty"`
	MailHost     string `json:"smtp_host,omitempty"`
	MailPort     int    `json:"smtp_port,omitempty"`
	MailUser     string `json:"smtp_user,omitempty"`
	MailFrom     string `json:"smtp_from,omitempty"`
	MailPassword bool   `json:"smtp_password,omitempty"`
}

type notifyPrefs struct {
	DSM       bool
	VPN       bool
	Downloads bool
	Mail      MailConfig
}

func prefsOf(c Config) notifyPrefs {
	on := func(b *bool) bool { return b == nil || *b }
	return notifyPrefs{DSM: on(c.NotifyDSM), VPN: on(c.NotifyVPN), Downloads: on(c.NotifyDownloads), Mail: c.MailConfig}
}

// notify sends to every enabled channel. kind is "vpn" or "download".
func notify(c Config, kind, title, msg string) error {
	p := prefsOf(c)
	if (kind == "vpn" && !p.VPN) || (kind == "download" && !p.Downloads) {
		return nil
	}
	var errs []error
	if p.DSM {
		if err := dsmNotify(kind, title, msg); err != nil {
			errs = append(errs, err)
		}
	}
	if p.Mail.To != "" {
		if err := sendMail(p.Mail, mailPassword(), title, msg); err != nil {
			errs = append(errs, err)
		}
	}
	// Phones and computers that turned notifications on in the web UI.
	if push.Count() > 0 {
		tag := kind + "-" + title
		if kind == "vpn" {
			tag = "vpn" // "back" replaces "lost" on the lock screen
		}
		urgent := kind == "vpn" && strings.Contains(strings.ToLower(title), "lost")
		if err := push.Send(PushMsg{Title: title, Body: msg, Tag: tag}, urgent); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// dsmNotify shows a notification to DSM's administrators. DSM 7 refuses plain
// text: the title has to be a "mail string" (ui/texts/enu/mails, merged by the
// sysnotify resource while the package runs) or an i18n key (ui/texts/*/strings,
// preloaded by the app config). The mail string carries our own words through
// %TITLE% and %MESSAGE%; the i18n keys are fixed sentences, kept as a fallback
// for a DSM that hasn't merged the mail strings.
func dsmNotify(kind, title, msg string) error {
	bin := which("synodsmnotify")
	if bin == "synodsmnotify" {
		return nil // not on DSM
	}
	dsmMu.Lock()
	defer dsmMu.Unlock()
	var last string
	for _, way := range dsmOrder() {
		out, err := run(bin, dsmArgs(way, kind, title, msg)...)
		if err == nil && !dsmRefused(out) {
			dsmWay = way
			return nil
		}
		last = strings.TrimSpace(out)
		if last == "" && err != nil {
			last = err.Error()
		}
	}
	dsmWay = -1
	return fmt.Errorf("DSM refused the desktop notification (%s); restart NordVPN Transmission in Package Center so DSM loads its notification texts", last)
}

const (
	dsmMail      = iota // mail string with variables and the app's icon
	dsmMailPlain        // mail string with variables only
	dsmI18n             // fixed i18n sentences
)

var (
	dsmMu  sync.Mutex
	dsmWay = -1 // the way that worked last, tried first next time
)

func dsmOrder() []int {
	all := []int{dsmMail, dsmMailPlain, dsmI18n}
	if dsmWay < 0 {
		return all
	}
	out := []int{dsmWay}
	for _, w := range all {
		if w != dsmWay {
			out = append(out, w)
		}
	}
	return out
}

const dsmApp = "SYNO.SDS.NordVPNTransmission.Instance"

func dsmArgs(way int, kind, title, msg string) []string {
	if way == dsmI18n {
		return []string{"-c", dsmApp, "@administrators", "NordVPNTransmission:notify:title", "NordVPNTransmission:notify:" + dsmKey(kind, title)}
	}
	key := "NordVPNTransmissionInfo"
	if kind == "vpn" && strings.Contains(strings.ToLower(title), "lost") {
		key = "NordVPNTransmissionWarn"
	}
	vars := map[string]string{"%TITLE%": dsmClean(title), "%MESSAGE%": dsmClean(msg)}
	if way == dsmMail {
		vars["DESKTOP_NOTIFY_TITLE"] = "NordVPNTransmission:notify:title"
		vars["DESKTOP_NOTIFY_CLASSNAME"] = dsmApp
	}
	b, _ := json.Marshal(vars)
	return []string{"@administrators", key, string(b)}
}

// dsmClean keeps a variable on one line and short; % would start another variable.
func dsmClean(s string) string {
	s = strings.Join(strings.Fields(strings.ReplaceAll(s, "%", " percent")), " ")
	if r := []rune(s); len(r) > 300 {
		s = string(r[:299]) + "…"
	}
	return s
}

// dsmRefused: synodsmnotify sometimes says no on stdout and still exits 0.
func dsmRefused(out string) bool {
	o := strings.ToLower(out)
	return strings.Contains(o, "neither mail string") || strings.Contains(o, "i18n format")
}

// dsmKey picks the fixed sentence closest to a message, for the i18n fallback.
func dsmKey(kind, title string) string {
	t := strings.ToLower(title)
	switch {
	case strings.Contains(t, "test"), strings.Contains(t, "nordvpn transmission"):
		return "test"
	case kind == "vpn" && strings.Contains(t, "lost"):
		return "vpn_lost"
	case kind == "vpn":
		return "vpn_back"
	case strings.Contains(t, "finished"):
		return "download_done"
	case strings.HasPrefix(t, "added from"):
		return "download_added"
	case strings.HasPrefix(t, "moved to"):
		return "moved"
	case strings.Contains(t, "cleanup"):
		return "cleanup"
	case strings.Contains(t, "transmissionic"):
		return "webui"
	}
	return "generic"
}

// dsmNotifyWay names the way DSM notifications currently go, for the panel.
func dsmNotifyWay() string {
	dsmMu.Lock()
	defer dsmMu.Unlock()
	switch dsmWay {
	case dsmMail, dsmMailPlain:
		return "full"
	case dsmI18n:
		return "fixed"
	}
	return ""
}

// vpnWatch turns the status into "lost" and "back" notifications: lost only
// after it has been down for a while (a server switch isn't news), back once.
type vpnWatch struct {
	wasSecure bool
	lostAt    time.Time
	alerted   bool
}

const lostAfter = 90 * time.Second

func (w *vpnWatch) update(c Config, s *Status) {
	switch {
	case s.Enabled && s.Secure:
		if w.alerted {
			where := strings.TrimSpace(flagOf(s.ServerCountry) + " " + strings.Split(s.ServerCity, ",")[0])
			go logNotify(c, "vpn", "VPN back on", "Transmission is protected again"+map[bool]string{true: " · " + where, false: ""}[where != ""]+".")
		}
		w.wasSecure, w.alerted, w.lostAt = true, false, time.Time{}
	case s.Enabled && w.wasSecure:
		if w.lostAt.IsZero() {
			w.lostAt = time.Now()
		}
		if !w.alerted && time.Since(w.lostAt) > lostAfter {
			w.alerted = true
			msg := "The VPN connection is down. The kill switch holds Transmission back while it reconnects."
			if s.Error != "" {
				msg += " " + s.Error
			}
			go logNotify(c, "vpn", "VPN connection lost", msg)
		}
	default: // turned off: nothing to report
		w.wasSecure, w.alerted, w.lostAt = false, false, time.Time{}
	}
}

func logNotify(c Config, kind, title, msg string) {
	if err := notify(c, kind, title, msg); err != nil {
		authLog("notification not sent: " + err.Error())
	}
}

// flagOf: a country's flag emoji from its two letters.
func flagOf(cc string) string {
	if len(cc) != 2 {
		return ""
	}
	r := []rune(strings.ToUpper(cc))
	if r[0] < 'A' || r[0] > 'Z' || r[1] < 'A' || r[1] > 'Z' {
		return ""
	}
	return string([]rune{0x1F1A5 + r[0], 0x1F1A5 + r[1]})
}

// --- finished downloads --------------------------------------------------------

type doneWatch struct {
	mu    sync.Mutex
	known map[string]bool      // resume file -> complete when last seen
	mtime map[string]time.Time // resume file -> when it last changed (unchanged files aren't read again)
	ready bool
	since time.Time
}

// scan looks at Transmission's resume files and returns the names of
// downloads that finished since the last scan. The first scan only learns.
// Complete means every block is there ("blocks" is "all"), or Transmission
// recorded a completion time; a download finishes when it turns complete.
func (w *doneWatch) scan(dir string) []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.known == nil {
		w.known, w.mtime, w.since = map[string]bool{}, map[string]time.Time{}, time.Now()
	}
	files, _ := filepath.Glob(filepath.Join(dir, "*.resume"))
	var done []string
	present := map[string]bool{}
	for _, f := range files {
		present[f] = true
		fi, err := os.Stat(f)
		if err != nil || fi.Size() > 64<<20 {
			continue
		}
		if _, seen := w.known[f]; seen && fi.ModTime().Equal(w.mtime[f]) {
			continue // unchanged since the last look
		}
		w.mtime[f] = fi.ModTime()
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		m, ok := bdecodeDict(b)
		if !ok {
			continue
		}
		dd, _ := m["done-date"].(int64)
		complete := dd > 0 || bytes.Contains(b, []byte("6:blocks3:all"))
		was, seen := w.known[f]
		w.known[f] = complete
		finished := w.ready && complete && ((seen && !was) || (!seen && dd >= w.since.Unix()))
		if finished {
			name, _ := m["name"].(string)
			if name == "" {
				name = strings.TrimSuffix(filepath.Base(f), ".resume")
			}
			done = append(done, name)
		}
	}
	for f := range w.known {
		if !present[f] {
			delete(w.known, f) // removed torrents
			delete(w.mtime, f)
		}
	}
	w.ready = true
	return done
}

// bdecodeDict reads the top level of a bencoded dictionary: integers and
// strings are returned, nested lists and dictionaries are skipped.
func bdecodeDict(b []byte) (map[string]any, bool) {
	if len(b) == 0 || b[0] != 'd' {
		return nil, false
	}
	out := map[string]any{}
	i := 1
	for i < len(b) && b[i] != 'e' {
		k, n, ok := bstring(b, i)
		if !ok {
			return nil, false
		}
		i = n
		v, n, ok := bvalue(b, i, 0)
		if !ok {
			return nil, false
		}
		if v != nil {
			out[k] = v
		}
		i = n
	}
	return out, true
}

func bstring(b []byte, i int) (string, int, bool) {
	j := i
	for j < len(b) && b[j] >= '0' && b[j] <= '9' {
		j++
	}
	if j == i || j >= len(b) || b[j] != ':' {
		return "", 0, false
	}
	n := 0
	for _, c := range b[i:j] {
		n = n*10 + int(c-'0')
		if n > len(b) {
			return "", 0, false
		}
	}
	if j+1+n > len(b) {
		return "", 0, false
	}
	return string(b[j+1 : j+1+n]), j + 1 + n, true
}

// bvalue parses one value at i; containers are walked but returned as nil.
func bvalue(b []byte, i, depth int) (any, int, bool) {
	if i >= len(b) || depth > 64 {
		return nil, 0, false
	}
	switch c := b[i]; {
	case c == 'i':
		j := i + 1
		for j < len(b) && b[j] != 'e' {
			j++
		}
		if j >= len(b) {
			return nil, 0, false
		}
		var v int64
		neg := false
		for k, d := range b[i+1 : j] {
			if k == 0 && d == '-' {
				neg = true
				continue
			}
			if d < '0' || d > '9' {
				return nil, 0, false
			}
			v = v*10 + int64(d-'0')
		}
		if neg {
			v = -v
		}
		return v, j + 1, true
	case c >= '0' && c <= '9':
		s, n, ok := bstring(b, i)
		return s, n, ok
	case c == 'l' || c == 'd':
		j := i + 1
		for j < len(b) && b[j] != 'e' {
			if c == 'd' {
				_, n, ok := bstring(b, j)
				if !ok {
					return nil, 0, false
				}
				j = n
			}
			_, n, ok := bvalue(b, j, depth+1)
			if !ok {
				return nil, 0, false
			}
			j = n
		}
		if j >= len(b) {
			return nil, 0, false
		}
		return nil, j + 1, true
	}
	return nil, 0, false
}

// watchDownloads reports finished downloads every 30 seconds.
func (d *daemon) watchDownloads() {
	for {
		d.mu.Lock()
		t := d.tr
		d.mu.Unlock()
		if t != nil {
			dir := filepath.Join(filepath.Dir(t.Settings), "resume")
			if names := d.done.scan(dir); len(names) > 0 {
				cfg, _ := loadConfig()
				for _, n := range names {
					log.Printf("download finished: %s", n)
					go logNotify(cfg, "download", "Download finished", n)
				}
			}
		}
		time.Sleep(30 * time.Second)
	}
}
