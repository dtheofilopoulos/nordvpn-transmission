package main

// The control service and status file used by the Transmissionic web UI.
//
// Status: written as vpn.json into Transmission's own web folder, so the web
// UI can read it from the same address as Transmission, from anywhere.
//
// Control: a small HTTP service (default port 9095). A request is accepted
// only if Transmission itself accepts the same login, so it is exactly as
// open or as closed as Transmission's web interface.

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

func apiPort(c Config) int {
	if c.APIPort > 0 && c.APIPort < 65536 {
		return c.APIPort
	}
	return defaultAPIPort
}

// webDir finds the folder Transmission serves its web interface from, as a
// path we can write to (through /proc/<pid>/root for containers).
// webDirs lists where Transmission looks for its web interface, in its own
// order (libtransmission's tr_getWebClientDir): CLUTCH_HOME and
// TRANSMISSION_WEB_HOME, then $XDG_DATA_HOME/transmission/public_html
// (default ~/.local/share), then the share folder it was built for
// (PACKAGE_DATA_DIR, the package's own folder on DSM), then each of
// $XDG_DATA_DIRS, /usr/local/share and /usr/share. The first one with an
// index.html is what it serves, so a leftover copy of the default interface
// in Transmission's home folder wins over Transmissionic in the package folder.
func webDirs(env map[string]string, exe string) []string {
	var c []string
	for _, k := range []string{"CLUTCH_HOME", "TRANSMISSION_WEB_HOME"} {
		if v := env[k]; v != "" {
			c = append(c, v)
		}
	}
	var shares []string
	dataHome := env["XDG_DATA_HOME"]
	if dataHome == "" && env["HOME"] != "" {
		dataHome = filepath.Join(env["HOME"], ".local/share")
	}
	if dataHome != "" {
		shares = append(shares, dataHome)
	}
	if exe != "" {
		shares = append(shares, pkgDataDirs(exe)...)
	}
	shares = append(shares, strings.Split(env["XDG_DATA_DIRS"], ":")...)
	shares = append(shares, "/usr/local/share", "/usr/share")
	seen := map[string]bool{}
	for _, d := range shares {
		d = filepath.Clean(d)
		if d == "." || seen[d] {
			continue
		}
		seen[d] = true
		c = append(c, filepath.Join(d, "transmission/public_html"))
		if exe != "" && d == filepath.Join(filepath.Dir(filepath.Dir(exe)), "share") {
			c = append(c, filepath.Join(d, "transmission/web")) // Transmission 3
		}
	}
	return c
}

// pkgDataDirs guesses PACKAGE_DATA_DIR: the share folder next to the binary
// (where a package installs it), and any ".../share" path built into it.
func pkgDataDirs(exe string) []string {
	out := []string{filepath.Join(filepath.Dir(filepath.Dir(exe)), "share")}
	fi, err := os.Stat(exe)
	if err != nil {
		return out
	}
	pkgDataMu.Lock()
	defer pkgDataMu.Unlock()
	if c, ok := pkgDataCache[exe]; ok && c.mod.Equal(fi.ModTime()) {
		return append(out, c.dirs...)
	}
	var found []string
	if fi.Size() < 64<<20 {
		if b, err := os.ReadFile(exe); err == nil {
			for _, m := range shareLitRe.FindAll(b, 8) {
				d := string(bytes.TrimRight(m, "\x00"))
				if !strings.Contains(d, "/.") { // not a "~/.local/share" piece
					found = append(found, d)
				}
			}
		}
	}
	pkgDataCache[exe] = pkgDataHit{fi.ModTime(), found}
	return append(out, found...)
}

var (
	shareLitRe   = regexp.MustCompile(`/[A-Za-z0-9_.@/-]{0,200}/share\x00`)
	pkgDataMu    sync.Mutex
	pkgDataCache = map[string]pkgDataHit{}
)

type pkgDataHit struct {
	mod  time.Time
	dirs []string
}

func procEnv(pid int) map[string]string {
	env := map[string]string{}
	for _, kv := range strings.Split(readProc(pid, "environ"), "\x00") {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
}

// webDir is the folder the running Transmission serves its web interface from.
func webDir(t *Transmission) string {
	if d := webDirsFound(t); len(d) > 0 {
		return d[0]
	}
	return ""
}

// webDirsFound: every folder with a web interface in it that Transmission
// would consider, the one it serves first, as paths we can write to (through
// /proc/<pid>/root for containers).
func webDirsFound(t *Transmission) []string {
	if t == nil {
		return nil
	}
	root := fmt.Sprintf("/proc/%d/root", t.PID)
	exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", t.PID))
	var out []string
	seen := map[string]bool{}
	for _, c := range webDirs(procEnv(t.PID), exe) {
		p := filepath.Join(root, c)
		if seen[p] {
			continue
		}
		seen[p] = true
		if fi, err := os.Stat(filepath.Join(p, "index.html")); err == nil && !fi.IsDir() {
			out = append(out, p)
		}
	}
	return out
}

//go:embed panel.html
var panelHTML []byte

//go:embed icon.png
var iconPNG []byte

// Manrope, the typeface Transmissionic uses (SIL Open Font License).
//
//go:embed manrope.woff2
var manropeWOFF2 []byte

//go:embed manrope-greek.woff2
var manropeGreekWOFF2 []byte

var lastPublished []byte
var lastPublishedAt time.Time

// publishToWebUI writes vpn.json for the web UI; nil removes it.
func publishToWebUI(t *Transmission, s *Status) {
	dir := webDir(t)
	if dir == "" {
		return
	}
	path := filepath.Join(dir, "vpn.json")
	if s == nil {
		_ = os.Remove(path)
		lastPublished = nil
		return
	}
	pub := *s
	pub.Updated = time.Time{}
	pub.HandshakeAgo = 0
	pub.RxBytes, pub.TxBytes = 0, 0
	pub.Notify = nil // settings, not status
	pub.Source = ""
	cmp, _ := json.Marshal(pub)
	cmp = append(cmp, controlKey()...)
	if bytes.Equal(cmp, lastPublished) && time.Since(lastPublishedAt) < heartbeat {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	pub.Updated = s.Updated.Truncate(time.Second)
	pub.HandshakeAgo = s.HandshakeAgo
	pub.RxBytes, pub.TxBytes = s.RxBytes, s.TxBytes
	// The control key goes only into this file, which Transmission serves
	// behind its own login: whoever can read it may use the controls. This
	// is how the web UI signs in when the browser, not the page, holds
	// Transmission's password.
	b, _ := json.Marshal(struct {
		Status
		ControlKey string `json:"control_key"`
	}{pub, controlKey()})
	uid, gid := -1, -1
	if fi, err := os.Stat(filepath.Join(dir, "index.html")); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	}
	if err := writeFileAtomic(path, b, 0644, uid, gid); err == nil {
		lastPublished, lastPublishedAt = cmp, time.Now()
	}
}

// ---------------------------------------------------------------------------

type authCache struct {
	mu   sync.Mutex
	ok   map[string]time.Time // accepted, no need to ask again until then
	good map[string]time.Time // last time Transmission accepted it
}

var auths = &authCache{ok: map[string]time.Time{}, good: map[string]time.Time{}}

// allowed asks Transmission whether it accepts this request's login.
func (d *daemon) allowed(r *http.Request) bool {
	// The DSM settings window, through index.cgi on this machine: check the
	// DSM session it forwards.
	if c := r.Header.Get("X-Dsm-Cookie"); c != "" || r.Header.Get("X-Dsm-User") != "" {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
			return false
		}
		// index.cgi ran DSM's own sign-in check inside the page request and
		// proves it with the key only it and this helper can read.
		if u, k := r.Header.Get("X-Dsm-User"), r.Header.Get("X-Dsm-Key"); u != "" && k != "" && subtle.ConstantTimeCompare([]byte(k), []byte(cgiKey())) == 1 {
			if isDSMAdmin(u) {
				return true
			}
			authLog("settings window: " + u + " isn't in DSM's administrators group")
			return false
		}
		if dsmAdmin(c, r.Header.Get("X-Dsm-Token"), r.Header.Get("X-Dsm-Remote"), r.Header.Get("X-Dsm-Server")) {
			return true
		}
		why := r.Header.Get("X-Dsm-Why")
		if why == "" {
			why = "DSM didn't confirm the sign-in"
		}
		authLog("settings window refused: " + why)
		return false
	}
	// Transmission's own address whitelist applies here too.
	if !d.whitelisted(r) {
		authLog("control service: " + r.RemoteAddr + " isn't in Transmission's rpc-whitelist")
		return false
	}
	if k := r.Header.Get("X-Vpn-Key"); k != "" && validControlKey(k) {
		return true
	}
	h := r.Header.Get("Authorization")
	auths.mu.Lock()
	if exp, ok := auths.ok[h]; ok && time.Now().Before(exp) {
		auths.mu.Unlock()
		return true
	}
	auths.mu.Unlock()

	rpc := d.rpcURL()
	if rpc == "" {
		return false
	}
	req, _ := http.NewRequest("POST", rpc, strings.NewReader(`{"method":"session-get","arguments":{"fields":["version"]}}`))
	if h != "" {
		req.Header.Set("Authorization", h)
	}
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		// Transmission is restarting (for example being moved onto the
		// VPN): a login it accepted within the last hour still counts.
		auths.mu.Lock()
		defer auths.mu.Unlock()
		if seen, ok := auths.good[h]; ok && time.Since(seen) < time.Hour {
			return true
		}
		return false
	}
	resp.Body.Close()
	if resp.StatusCode == 200 || resp.StatusCode == 409 {
		auths.mu.Lock()
		auths.ok[h] = time.Now().Add(time.Minute)
		auths.good[h] = time.Now()
		pruneTimes(auths.ok, 0)
		pruneTimes(auths.good, time.Hour)
		auths.mu.Unlock()
		return true
	}
	return false
}

// The control key: random, renewed daily; the previous one stays valid for
// a day so open pages keep working across the change.
var ctlKey struct {
	sync.Mutex
	cur, prev string
	at        time.Time
}

func controlKey() string {
	ctlKey.Lock()
	defer ctlKey.Unlock()
	if ctlKey.cur == "" || time.Since(ctlKey.at) > 24*time.Hour {
		b := make([]byte, 24)
		if _, err := rand.Read(b); err != nil {
			return ctlKey.cur
		}
		ctlKey.prev, ctlKey.cur, ctlKey.at = ctlKey.cur, hex.EncodeToString(b), time.Now()
	}
	return ctlKey.cur
}

func validControlKey(k string) bool {
	cur := controlKey()
	ctlKey.Lock()
	prev := ctlKey.prev
	ctlKey.Unlock()
	return subtle.ConstantTimeCompare([]byte(k), []byte(cur)) == 1 ||
		(prev != "" && subtle.ConstantTimeCompare([]byte(k), []byte(prev)) == 1)
}

func transmissionUp(rpc string) bool {
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Post(rpc, "application/json", strings.NewReader("{}"))
	if err != nil {
		return false
	}
	resp.Body.Close()
	return true
}

// whitelisted applies Transmission's rpc-whitelist (when it's on) to the
// request's address. Requests from the NAS itself (a login proxy) pass, as
// they do in Transmission.
func (d *daemon) whitelisted(r *http.Request) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return false
	}
	ip := net.ParseIP(host)
	if ip == nil {
		return false
	}
	if ip.IsLoopback() {
		return true
	}
	d.mu.Lock()
	t := d.tr
	d.mu.Unlock()
	if t == nil {
		return true
	}
	st, err := readSettings(t.Settings)
	if err != nil {
		return true
	}
	if v := str(st.m["rpc-whitelist-enabled"]); v != "true" {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	}
	for _, pat := range strings.FieldsFunc(str(st.m["rpc-whitelist"]), func(r rune) bool { return r == ',' || r == ' ' || r == ';' }) {
		if wildcardMatch(strings.ToLower(pat), strings.ToLower(ip.String())) {
			return true
		}
	}
	return false
}

// wildcardMatch: Transmission's whitelist patterns, where * matches anything
// and ? one character (for example 192.168.*.*).
func wildcardMatch(pat, s string) bool {
	if pat == "" {
		return s == ""
	}
	switch pat[0] {
	case '*':
		for i := 0; i <= len(s); i++ {
			if wildcardMatch(pat[1:], s[i:]) {
				return true
			}
		}
		return false
	case '?':
		return s != "" && wildcardMatch(pat[1:], s[1:])
	}
	return s != "" && pat[0] == s[0] && wildcardMatch(pat[1:], s[1:])
}

var lastRPC struct {
	sync.Mutex
	url string
}

// rpcURL is Transmission's RPC address on this machine. The last one seen is
// kept, so a login check doesn't fail while Transmission restarts or its
// settings file is being rewritten.
func (d *daemon) rpcURL() string {
	d.mu.Lock()
	t := d.tr
	d.mu.Unlock()
	if t == nil {
		t, _ = findTransmission(mustConfig())
	}
	if t != nil {
		if st, err := readSettings(t.Settings); err == nil {
			port := str(st.m["rpc-port"])
			if port == "" {
				port = "9091"
			}
			base := str(st.m["rpc-url"])
			if base == "" {
				base = "/transmission/"
			}
			u := "http://127.0.0.1:" + port + strings.TrimSuffix(base, "/") + "/rpc"
			lastRPC.Lock()
			lastRPC.url = u
			lastRPC.Unlock()
			return u
		}
	}
	lastRPC.Lock()
	defer lastRPC.Unlock()
	return lastRPC.url
}

func (d *daemon) kick() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

var countryCache struct {
	sync.Mutex
	list []map[string]string
	at   time.Time
}

func countries() ([]map[string]string, error) {
	countryCache.Lock()
	defer countryCache.Unlock()
	if countryCache.list != nil && time.Since(countryCache.at) < 24*time.Hour {
		return countryCache.list, nil
	}
	var raw []struct {
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if err := apiGet("/servers/countries", "", &raw); err != nil {
		return nil, err
	}
	out := make([]map[string]string, 0, len(raw))
	for _, c := range raw {
		out = append(out, map[string]string{"code": strings.ToUpper(c.Code), "name": c.Name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["name"] < out[j]["name"] })
	countryCache.list, countryCache.at = out, time.Now()
	return out, nil
}

func setCountry(code string) error {
	return updateConfig(func(m map[string]any) error { m["country"] = code; delete(m, "server"); return nil })
}

func setEnabled(on bool) error {
	v := "off"
	if on {
		v = "on"
	}
	cfgMu.Lock()
	defer cfgMu.Unlock()
	// Atomic, and owned by the package user, so Package Center's own Start
	// and Stop (which run as that user) can still change it.
	uid, gid := varOwner()
	return writeFileAtomic(filepath.Join(varDir, "state"), []byte(v+"\n"), 0644, uid, gid)
}

func varOwner() (int, int) {
	if fi, err := os.Stat(varDir); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			return int(st.Uid), int(st.Gid)
		}
	}
	return -1, -1
}

var ccRe = regexp.MustCompile(`^([A-Z]{2})?$`)

// NordVPN access tokens are long hexadecimal strings.
var tokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]{20,256}$`)

var srvMu sync.Mutex
var curSrv *http.Server
var curPort int

// serveAPI starts the control service on port, retrying while the port is
// taken (for example by a program that hasn't released it yet at boot).
func (d *daemon) serveAPI(port int) {
	for {
		ln, err := net.Listen("tcp", ":"+strconv.Itoa(port))
		if err == nil {
			d.serveOn(ln)
			return
		}
		authLog(fmt.Sprintf("control service: %v; retrying (the settings window and web UI controls need it)", err))
		time.Sleep(30 * time.Second)
		srvMu.Lock()
		moved := curSrv != nil
		srvMu.Unlock()
		if moved {
			return
		}
	}
}

// serveOn moves the control service to a listener that is already open, so
// a port change can't leave it listening nowhere.
func (d *daemon) serveOn(ln net.Listener) {
	srv := &http.Server{Handler: d.routes(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	srvMu.Lock()
	old := curSrv
	curSrv = srv
	curPort, _ = strconv.Atoi(portOf(ln.Addr()))
	srvMu.Unlock()
	if old != nil {
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			_ = old.Shutdown(ctx)
		}()
	}
	log.Printf("control service and settings panel on port %s", portOf(ln.Addr()))
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		log.Printf("control service stopped: %v", err)
	}
}

func portOfHost(h string) string {
	_, p, err := net.SplitHostPort(h)
	if err != nil {
		return ""
	}
	return p
}

func portOf(a net.Addr) string {
	_, p, _ := net.SplitHostPort(a.String())
	return p
}

// reply sends JSON.
func reply(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	b, _ := json.Marshal(v)
	writeMaybeGzip(w, code, append(b, '\n'))
}

// gzipOK: set by the routes when the browser accepts gzip.
type gzipOK interface{ acceptsGzip() bool }

type gzWriter struct {
	http.ResponseWriter
	gz bool
}

func (g gzWriter) acceptsGzip() bool { return g.gz }

// writeMaybeGzip compresses a large answer for a browser that takes it
// (logs, usage, lists: a fifth of the size over QuickConnect).
func writeMaybeGzip(w http.ResponseWriter, code int, b []byte) {
	if g, ok := w.(gzipOK); ok && g.acceptsGzip() && len(b) > 1400 {
		var buf bytes.Buffer
		zw, _ := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
		_, _ = zw.Write(b)
		_ = zw.Close()
		w.Header().Set("Content-Encoding", "gzip")
		w.Header().Add("Vary", "Accept-Encoding")
		w.WriteHeader(code)
		_, _ = w.Write(buf.Bytes())
		return
	}
	w.WriteHeader(code)
	_, _ = w.Write(b)
}

func (d *daemon) routes() http.Handler {
	mux := http.NewServeMux()
	guard := func(method string, h func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			// Only pages from this NAS may use the service from a browser:
			// another website must not be able to switch the VPN off.
			if !sameSite(r) {
				reply(w, 403, map[string]string{"error": "requests from other websites aren't allowed"})
				return
			}
			if o := r.Header.Get("Origin"); o != "" {
				w.Header().Set("Access-Control-Allow-Origin", o)
				w.Header().Set("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Vpn-Key")
				w.Header().Set("Access-Control-Max-Age", "600")
				if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
					w.Header().Set("Access-Control-Allow-Private-Network", "true")
				}
			}
			if r.Method == "OPTIONS" {
				w.WriteHeader(204)
				return
			}
			if r.Method != method {
				reply(w, 405, map[string]string{"error": "method not allowed"})
				return
			}
			// JSON only: a plain HTML form on another site can't send it.
			if method == "POST" && !strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/json") {
				reply(w, 415, map[string]string{"error": "This page is out of date. Reload it."})
				return
			}
			if !d.allowed(r) {
				msg := "Transmission didn't accept this login"
				if d.rpcURL() == "" || !transmissionUp(d.rpcURL()) {
					msg = "Transmission isn't answering right now (it may be restarting). Try again in a moment."
				}
				if r.Header.Get("X-Dsm-Cookie") != "" || r.Header.Get("X-Dsm-User") != "" {
					msg = dsmRefusal(r)
				}
				reply(w, 401, map[string]string{"error": msg})
				return
			}
			h(w, r)
		}
	}
	var body = func(r *http.Request, v any) error {
		return json.NewDecoder(io.LimitReader(r.Body, 4096)).Decode(v)
	}
	mux.HandleFunc("/vpn/status", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		s := d.snap
		d.mu.Unlock()
		reply(w, 200, s)
	}))
	mux.HandleFunc("/vpn/countries", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		list, err := countries()
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, list)
	}))
	mux.HandleFunc("/vpn/state", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Enabled *bool `json:"enabled"`
		}
		if err := body(r, &in); err != nil || in.Enabled == nil {
			reply(w, 400, map[string]string{"error": "Choose on or off."})
			return
		}
		if err := setEnabled(*in.Enabled); err != nil {
			reply(w, 500, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("web UI turned the VPN %s", map[bool]string{true: "on", false: "off"}[*in.Enabled])
		d.kick()
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/vpn/country", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Country string `json:"country"`
		}
		if err := body(r, &in); err != nil || !ccRe.MatchString(strings.ToUpper(in.Country)) {
			reply(w, 400, map[string]string{"error": "use a two-letter country code, or an empty one for the fastest server"})
			return
		}
		if err := setCountry(strings.ToUpper(in.Country)); err != nil {
			reply(w, 500, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("web UI chose country %q", strings.ToUpper(in.Country))
		d.reconnect.Store(true)
		d.kick()
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/vpn/reconnect", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		d.avoidCur.Store(true)
		d.reconnect.Store(true)
		d.kick()
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/vpn/settings", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Token           *string     `json:"token"`
			APIPort         *int        `json:"api_port"`
			NotifyDSM       *bool       `json:"notify_dsm"`
			NotifyVPN       *bool       `json:"notify_vpn"`
			NotifyDownloads *bool       `json:"notify_downloads"`
			Mail            *MailConfig `json:"mail"`
			MailPassword    *string     `json:"smtp_password"`
		}
		if err := body(r, &in); err != nil {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		// Checked before anything is changed, so a refusal leaves no half-saved settings.
		if p := in.MailPassword; p != nil && (len(*p) > 500 || strings.ContainsAny(*p, "\r\n")) {
			reply(w, 400, map[string]string{"error": "That password can't be used: it is too long or has a line break in it."})
			return
		}
		newPort := 0
		var newLn net.Listener
		if in.APIPort != nil {
			if *in.APIPort < 1024 || *in.APIPort > 65535 {
				reply(w, 400, map[string]string{"error": "use a port between 1024 and 65535"})
				return
			}
			srvMu.Lock()
			cur := curPort
			srvMu.Unlock()
			if cur != *in.APIPort {
				ln, err := net.Listen("tcp", ":"+strconv.Itoa(*in.APIPort))
				if err != nil {
					reply(w, 400, map[string]string{"error": fmt.Sprintf("port %d is already in use on the NAS; pick another", *in.APIPort)})
					return
				}
				newLn = ln
			}
		}
		err := updateConfig(func(m map[string]any) error {
			if in.Token != nil {
				t := strings.TrimSpace(*in.Token)
				if !tokenRe.MatchString(t) {
					return fmt.Errorf("that doesn't look like a NordVPN access token")
				}
				m["token"] = t
			}
			if in.APIPort != nil {
				m["api_port"] = *in.APIPort
				newPort = *in.APIPort
			}
			for k, v := range map[string]*bool{"notify_dsm": in.NotifyDSM, "notify_vpn": in.NotifyVPN, "notify_downloads": in.NotifyDownloads} {
				if v != nil {
					m[k] = *v
				}
			}
			if in.Mail != nil {
				for _, k := range []string{"mail_to", "smtp_host", "smtp_port", "smtp_user", "smtp_from", "ntfy_url", "ntfy_token"} {
					delete(m, k)
				}
				mc := *in.Mail
				mc.To, mc.Host, mc.User, mc.From = strings.TrimSpace(mc.To), strings.TrimSpace(mc.Host), strings.TrimSpace(mc.User), strings.TrimSpace(mc.From)
				if mc.To != "" { // empty: email notifications off
					if err := mc.valid(); err != nil {
						return err
					}
					mc.To, _ = checkMailAddress(mc.To)
					m["mail_to"], m["smtp_host"], m["smtp_port"] = mc.To, mc.Host, mc.Port
					if mc.User != "" {
						m["smtp_user"] = mc.User
					}
					if mc.From != "" {
						m["smtp_from"], _ = checkMailAddress(mc.From) // "Name <a@b>": the address
					}
				}
			}
			return nil
		})
		if err != nil {
			if newLn != nil {
				newLn.Close()
			}
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		// The mail password: replaced when one is sent, removed with email
		// notifications or with the username.
		var mailErr error
		mailOff := in.Mail != nil && (strings.TrimSpace(in.Mail.To) == "" || strings.TrimSpace(in.Mail.User) == "")
		if mailOff || in.MailPassword != nil {
			p := ""
			if !mailOff {
				p = *in.MailPassword
			}
			// On a failure the rest is already saved, so the port change
			// below still has to happen.
			mailErr = saveMailPassword(p)
		}
		if in.Token != nil {
			forgetKey() // the NordLynx key belongs to the account
			d.reconnect.Store(true)
			log.Printf("access token replaced")
		}
		if mailErr != nil {
			reply(w, 500, map[string]any{"error": "Everything was saved except the mail password: " + mailErr.Error(), "api_port": newPort})
		} else {
			reply(w, 200, map[string]any{"ok": true, "api_port": newPort})
		}
		if newPort > 0 {
			writePortFile(newPort)
			log.Printf("control port changed to %d", newPort)
		}
		if newLn != nil {
			go func() { time.Sleep(300 * time.Millisecond); d.serveOn(newLn) }()
		}
		d.kick()
	}))
	mux.HandleFunc("/vpn/history", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, d.hist.Recent(14))
	}))
	mux.HandleFunc("/vpn/notify/test", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		cfg, _ := loadConfig()
		p := prefsOf(cfg)
		if !p.DSM && p.Mail.To == "" && push.CountAll() == 0 && tmDevices() <= 0 {
			reply(w, 400, map[string]string{"error": "turn on DSM notifications, set up email, or turn notifications on on a device first"})
			return
		}
		cfg.NotifyVPN = nil // a test always goes out
		if err := notify(cfg, "vpn", "NordVPN Transmission", "Test notification: this is how you'll hear about the VPN and finished downloads."); err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/vpn/rss", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, rss.snapshot())
	}))
	mux.HandleFunc("/vpn/rss/feeds", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Feeds []Feed `json:"feeds"`
		}
		if err := json.NewDecoder(io.LimitReader(r.Body, 256<<10)).Decode(&in); err != nil || len(in.Feeds) > 100 {
			reply(w, 400, map[string]string{"error": "That list of feeds can't be saved (100 feeds at most). Reload the page and try again."})
			return
		}
		seen := map[string]bool{}
		for i := range in.Feeds {
			if err := validFeed(&in.Feeds[i]); err != nil {
				reply(w, 400, map[string]string{"error": err.Error()})
				return
			}
			if seen[in.Feeds[i].ID] {
				reply(w, 400, map[string]string{"error": "two feeds share an id"})
				return
			}
			seen[in.Feeds[i].ID] = true
		}
		if err := rss.setFeeds(in.Feeds); err != nil {
			reply(w, 500, map[string]string{"error": err.Error()})
			return
		}
		rss.poke()
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/vpn/rss/check", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		rss.poke()
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/vpn/rss/preview", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var f Feed
		if err := body(r, &f); err != nil {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		f.ID = "preview"
		if err := validFeed(&f); err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		items, err := fetchFeed(f.URL)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		if len(items) > 100 {
			items = items[:100]
		}
		for i := range items {
			items[i].Match, _ = f.matches(items[i].Title)
			items[i].Match = items[i].Match && items[i].Link != ""
		}
		reply(w, 200, map[string]any{"items": items})
	}))
	mux.HandleFunc("/vpn/rss/login", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Username string `json:"username"`
			Password string `json:"password"`
		}
		if err := body(r, &in); err != nil || len(in.Username) > 200 || len(in.Password) > 200 {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		if in.Username != "" || in.Password != "" {
			h := "Basic " + base64.StdEncoding.EncodeToString([]byte(in.Username+":"+in.Password))
			if _, err := d.rpcCall("session-get", map[string]any{"fields": []string{"version"}}, h); err != nil {
				msg := err.Error()
				if strings.Contains(msg, "login") {
					msg = "Transmission didn't accept that username and password"
				}
				reply(w, 400, map[string]string{"error": msg})
				return
			}
		}
		if err := saveTransmissionLogin(in.Username, in.Password); err != nil {
			reply(w, 500, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("RSS: Transmission login %s", map[bool]string{true: "saved", false: "removed"}[in.Username != "" || in.Password != ""])
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/vpn/webui", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		t := d.tr
		d.mu.Unlock()
		reply(w, 200, webui.state(webDir(t)))
	}))
	mux.HandleFunc("/vpn/webui/update", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		d.mu.Lock()
		t := d.tr
		d.mu.Unlock()
		if err := webui.start(webDir(t)); err != nil {
			reply(w, 409, map[string]string{"error": err.Error()})
			return
		}
		log.Printf("web UI asked for a Transmissionic update")
		reply(w, 202, map[string]bool{"ok": true})
	}))
	d.autoRoutes(mux, guard)
	mux.HandleFunc("/vpn/log", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		b, _ := os.ReadFile(logPath)
		lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
		if len(lines) > 80 {
			lines = lines[len(lines)-80:]
		}
		reply(w, 200, map[string]any{"lines": lines})
	}))
	// The settings page: at / on its own port, and at /vpn/ for a login
	// proxy that forwards /vpn/ (Transmissionic's "All settings" link).
	// The page itself holds no data: it loads without a login, and its
	// requests sign in with the control key from the link (Transmissionic's
	// "All settings") or, failing that, through login below.
	page := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" && r.URL.Path != "/vpn/" && r.URL.Path != "/vpn" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/vpn" {
			http.Redirect(w, r, "/vpn/", http.StatusFound)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		writeMaybeGzip(w, 200, panelHTML)
	}
	// login asks the browser for Transmission's login, then goes back to the
	// page; the browser then sends it with every request to this port.
	login := func(w http.ResponseWriter, r *http.Request) {
		if !sameSite(r) || !d.allowed(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="NordVPN Transmission (use your Transmission login)", charset="UTF-8"`)
			http.Error(w, "Sign in with your Transmission login.", 401)
			return
		}
		http.Redirect(w, r, strings.TrimSuffix(r.URL.Path, "login"), http.StatusFound)
	}
	mux.HandleFunc("/login", login)
	mux.HandleFunc("/vpn/login", login)
	mux.HandleFunc("/", page)
	mux.HandleFunc("/vpn/", page)
	mux.HandleFunc("/vpn", page)
	icon := func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "max-age=86400")
		_, _ = w.Write(iconPNG)
	}
	mux.HandleFunc("/icon.png", icon)
	mux.HandleFunc("/vpn/icon.png", icon)
	font := func(b []byte) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "font/woff2")
			w.Header().Set("Cache-Control", "max-age=604800")
			_, _ = w.Write(b)
		}
	}
	mux.HandleFunc("/manrope.woff2", font(manropeWOFF2))
	mux.HandleFunc("/vpn/manrope.woff2", font(manropeWOFF2))
	mux.HandleFunc("/manrope-greek.woff2", font(manropeGreekWOFF2))
	mux.HandleFunc("/vpn/manrope-greek.woff2", font(manropeGreekWOFF2))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mux.ServeHTTP(gzWriter{w, strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")}, r)
	})
}

// sameSite reports whether a request comes from a page of this NAS (or from
// a program, which sends no browser headers). Browsers say where a request
// comes from in Sec-Fetch-Site; older ones only send Origin, whose host must
// then be the one the request went to.
func sameSite(r *http.Request) bool {
	switch r.Header.Get("Sec-Fetch-Site") {
	case "same-origin", "same-site", "none":
		return true
	case "cross-site":
		return false
	}
	o := r.Header.Get("Origin")
	if o == "" || o == "null" && r.Method == "GET" {
		return true
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	host, _, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
	}
	if strings.EqualFold(u.Hostname(), host) {
		return true
	}
	// Through a proxy on the NAS itself the Host is the proxy's backend
	// address; the browser's Origin is then the proxy's own address.
	rh, _, _ := net.SplitHostPort(r.RemoteAddr)
	if ip := net.ParseIP(rh); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

var cfgMu sync.Mutex

func updateConfig(change func(map[string]any) error) error {
	cfgMu.Lock()
	defer cfgMu.Unlock()
	path := filepath.Join(varDir, "config.json")
	b, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	m := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if len(bytes.TrimSpace(b)) > 0 {
		if err := dec.Decode(&m); err != nil {
			// Damaged: start again from what this change sets, so the
			// settings window can repair it.
			log.Printf("settings file was damaged (%v); writing a new one", err)
			m = map[string]any{}
		}
	}
	if err := change(m); err != nil {
		return err
	}
	out, _ := json.MarshalIndent(m, "", "  ")
	uid, gid := varOwner()
	mode := os.FileMode(0600)
	if fi, err := os.Stat(path); err == nil {
		mode = fi.Mode().Perm()
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	}
	return writeFileAtomic(path, append(out, '\n'), mode, uid, gid)
}

func mustConfig() Config {
	c, _ := loadConfig()
	return c
}

// ensurePortFile rewrites the port file if it's missing or different.
func ensurePortFile(port int) {
	b, err := os.ReadFile(pkgDir + "/target/ui/port")
	if err != nil || strings.TrimSpace(string(b)) != strconv.Itoa(port) {
		writePortFile(port)
	}
}

// ensureCGIKey writes a new key if the file went missing.
func ensureCGIKey() {
	b, err := os.ReadFile(filepath.Join(varDir, "cgi.key"))
	if err != nil || strings.TrimSpace(string(b)) != cgiKey() {
		if _, err := os.Stat(varDir); err == nil {
			writeCGIKey()
		}
	}
}

// writePortFile tells the DSM window's index.cgi where the helper listens.
func writePortFile(port int) {
	dir := pkgDir + "/target/ui"
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return
	}
	_ = writeFileAtomic(filepath.Join(dir, "port"), []byte(strconv.Itoa(port)+"\n"), 0644, -1, -1)
}

var dsmAuth = struct {
	sync.Mutex
	ok map[string]time.Time
}{ok: map[string]time.Time{}}

// dsmAdmin asks DSM whether the session behind this cookie and token belongs
// to an administrator.
func dsmAdmin(cookie, token, remote, server string) bool {
	k := cookie + "|" + token
	dsmAuth.Lock()
	if exp, ok := dsmAuth.ok[k]; ok && time.Now().Before(exp) {
		dsmAuth.Unlock()
		return true
	}
	dsmAuth.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/syno/synoman/webman/modules/authenticate.cgi")
	cmd.Env = []string{
		"HTTP_COOKIE=" + cookie,
		"HTTP_X_SYNO_TOKEN=" + token,
		"QUERY_STRING=SynoToken=" + token,
		"REMOTE_ADDR=" + remote,
		"SERVER_ADDR=" + server,
		"REQUEST_METHOD=GET",
		"GATEWAY_INTERFACE=CGI/1.1",
		"PATH=/usr/sbin:/usr/bin:/sbin:/bin",
	}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	user := strings.TrimSpace(string(out))
	if user == "" || strings.ContainsAny(user, " \n:") {
		return false
	}
	if isDSMAdmin(user) {
		dsmAuth.Lock()
		dsmAuth.ok[k] = time.Now().Add(10 * time.Minute)
		pruneTimes(dsmAuth.ok, 0) // one entry per DSM session: drop the expired ones
		dsmAuth.Unlock()
		return true
	}
	authLog("settings window: " + user + " isn't in DSM's administrators group")
	return false
}

// dsmRefusal explains a refused settings-window request in plain words.
func dsmRefusal(r *http.Request) string {
	if u := r.Header.Get("X-Dsm-User"); u != "" && r.Header.Get("X-Dsm-Key") == cgiKey() && cgiKey() != "" {
		return "DSM says you're signed in as " + u + ", who isn't in the administrators group."
	}
	if why := r.Header.Get("X-Dsm-Why"); why != "" {
		return "Couldn't confirm your DSM administrator sign-in: " + why + ". Close this window and open it again from the main menu."
	}
	return "Couldn't confirm your DSM administrator sign-in. Close this window and open it again from the main menu."
}

// isDSMAdmin: is the DSM user in the administrators group?
func isDSMAdmin(user string) bool {
	if user == "" || strings.ContainsAny(user, " \n:,") {
		return false
	}
	if user == "root" {
		return true
	}
	b, _ := os.ReadFile("/etc/group")
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Split(line, ":")
		if len(f) >= 4 && f[0] == "administrators" {
			for _, m := range strings.Split(f[3], ",") {
				if strings.EqualFold(strings.TrimSpace(m), user) {
					return true
				}
			}
		}
	}
	// Directory (LDAP/AD) users and other setups /etc/group doesn't list
	if out, err := exec.Command(which("id"), "-Gn", user).Output(); err == nil {
		for _, g := range strings.Fields(string(out)) {
			if g == "administrators" {
				return true
			}
		}
	}
	return false
}

var authLogged sync.Map

// authLog writes each refusal reason to the log at most every 10 minutes.
func authLog(msg string) {
	if t, ok := authLogged.Load(msg); ok && time.Since(t.(time.Time)) < 10*time.Minute {
		return
	}
	authLogged.Store(msg, time.Now())
	authLogged.Range(func(k, v any) bool {
		if time.Since(v.(time.Time)) > 24*time.Hour {
			authLogged.Delete(k)
		}
		return true
	})
	log.Print(msg)
}

// pruneTimes drops entries that expired (maxAge 0: the value is an expiry
// time) or are older than maxAge, so caches keyed by session don't grow for
// as long as the helper runs.
func pruneTimes(m map[string]time.Time, maxAge time.Duration) {
	now := time.Now()
	for k, t := range m {
		if (maxAge == 0 && now.After(t)) || (maxAge > 0 && now.Sub(t) > maxAge) {
			delete(m, k)
		}
	}
}

// cgiKey is shared with index.cgi through a file only the package user and
// root can read; the CGI sends it with the DSM user it signed in.
var cgiKeyVal struct {
	sync.Mutex
	v string
}

func cgiKey() string {
	cgiKeyVal.Lock()
	defer cgiKeyVal.Unlock()
	return cgiKeyVal.v
}

func writeCGIKey() {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return
	}
	k := hex.EncodeToString(b)
	p := filepath.Join(varDir, "cgi.key")
	uid, gid := -1, -1
	if fi, err := os.Stat(varDir); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	}
	if writeFileAtomic(p, []byte(k+"\n"), 0600, uid, gid) == nil {
		cgiKeyVal.Lock()
		cgiKeyVal.v = k
		cgiKeyVal.Unlock()
	}
}
