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
	"context"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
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
func webDir(t *Transmission) string {
	if t == nil {
		return ""
	}
	root := fmt.Sprintf("/proc/%d/root", t.PID)
	var cands []string
	for _, kv := range strings.Split(readProc(t.PID, "environ"), "\x00") {
		if v, ok := strings.CutPrefix(kv, "TRANSMISSION_WEB_HOME="); ok && v != "" {
			cands = append(cands, v)
		}
	}
	if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", t.PID)); err == nil {
		prefix := filepath.Dir(filepath.Dir(exe))
		cands = append(cands,
			filepath.Join(prefix, "share/transmission/public_html"),
			filepath.Join(prefix, "share/transmission/web"))
	}
	cands = append(cands, "/usr/share/transmission/public_html", "/usr/share/transmission/web")
	for _, c := range cands {
		if fi, err := os.Stat(filepath.Join(root, c, "index.html")); err == nil && !fi.IsDir() {
			return filepath.Join(root, c)
		}
	}
	return ""
}

//go:embed panel.html
var panelHTML []byte

//go:embed icon.png
var iconPNG []byte

var lastPublished []byte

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
	pub.Updated = s.Updated.Truncate(time.Second)
	b, _ := json.Marshal(pub)
	if bytes.Equal(b, lastPublished) {
		if _, err := os.Stat(path); err == nil {
			return
		}
	}
	uid, gid := -1, -1
	if fi, err := os.Stat(filepath.Join(dir, "index.html")); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	}
	if err := writeFileAtomic(path, b, 0644, uid, gid); err == nil {
		lastPublished = b
	}
}

// ---------------------------------------------------------------------------

type authCache struct {
	mu sync.Mutex
	ok map[string]time.Time
}

var auths = &authCache{ok: map[string]time.Time{}}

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
		if u, k := r.Header.Get("X-Dsm-User"), r.Header.Get("X-Dsm-Key"); u != "" && k != "" && k == cgiKey() {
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
	h := r.Header.Get("Authorization")
	auths.mu.Lock()
	if exp, ok := auths.ok[h]; ok && time.Now().Before(exp) {
		auths.mu.Unlock()
		return true
	}
	auths.mu.Unlock()

	d.mu.Lock()
	t := d.tr
	d.mu.Unlock()
	if t == nil {
		return false
	}
	st, err := readSettings(t.Settings)
	if err != nil {
		return false
	}
	port := str(st.m["rpc-port"])
	if port == "" {
		port = "9091"
	}
	base := str(st.m["rpc-url"])
	if base == "" {
		base = "/transmission/"
	}
	req, _ := http.NewRequest("POST", "http://127.0.0.1:"+port+strings.TrimSuffix(base, "/")+"/rpc", strings.NewReader(`{"method":"session-get","arguments":{"fields":["version"]}}`))
	if h != "" {
		req.Header.Set("Authorization", h)
	}
	c := &http.Client{Timeout: 5 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return false
	}
	resp.Body.Close()
	if resp.StatusCode == 200 || resp.StatusCode == 409 {
		auths.mu.Lock()
		auths.ok[h] = time.Now().Add(time.Minute)
		auths.mu.Unlock()
		return true
	}
	return false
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
	return updateConfig(func(m map[string]any) error { m["country"] = code; return nil })
}

func setEnabled(on bool) error {
	v := "off"
	if on {
		v = "on"
	}
	return os.WriteFile(filepath.Join(varDir, "state"), []byte(v+"\n"), 0644)
}

var ccRe = regexp.MustCompile(`^([A-Z]{2})?$`)

var srvMu sync.Mutex
var curSrv *http.Server

// serveAPI starts (or moves) the control service to port.
func (d *daemon) serveAPI(port int) {
	srvMu.Lock()
	if curSrv != nil {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_ = curSrv.Shutdown(ctx)
		cancel()
	}
	srv := &http.Server{Addr: ":" + strconv.Itoa(port), Handler: d.routes(), ReadHeaderTimeout: 10 * time.Second}
	curSrv = srv
	srvMu.Unlock()
	log.Printf("control service and settings panel on port %d", port)
	if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
		log.Printf("control service: %v (the web UI can show the VPN but not change it)", err)
	}
}

func (d *daemon) routes() http.Handler {
	mux := http.NewServeMux()
	reply := func(w http.ResponseWriter, code int, v any) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(v)
	}
	guard := func(method string, h func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if o := r.Header.Get("Origin"); o != "" {
				w.Header().Set("Access-Control-Allow-Origin", o)
				w.Header().Set("Vary", "Origin")
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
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
			if !d.allowed(r) {
				msg := "Transmission didn't accept this login"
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
			reply(w, 400, map[string]string{"error": `send {"enabled": true|false}`})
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
			Token   *string `json:"token"`
			APIPort *int    `json:"api_port"`
		}
		if err := body(r, &in); err != nil {
			reply(w, 400, map[string]string{"error": "bad request"})
			return
		}
		newPort := 0
		err := updateConfig(func(m map[string]any) error {
			if in.Token != nil {
				t := strings.TrimSpace(*in.Token)
				if len(t) < 20 || strings.ContainsAny(t, "\"\\ ") {
					return fmt.Errorf("that doesn't look like a NordVPN access token")
				}
				m["token"] = t
			}
			if in.APIPort != nil {
				if *in.APIPort < 1024 || *in.APIPort > 65535 {
					return fmt.Errorf("use a port between 1024 and 65535")
				}
				m["api_port"] = *in.APIPort
				newPort = *in.APIPort
			}
			return nil
		})
		if err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if in.Token != nil {
			_ = os.Remove(keyPath) // the NordLynx key belongs to the account
			d.reconnect.Store(true)
			log.Printf("access token replaced")
		}
		reply(w, 200, map[string]any{"ok": true, "api_port": newPort})
		if newPort > 0 {
			writePortFile(newPort)
			go func() { time.Sleep(500 * time.Millisecond); d.serveAPI(newPort) }()
		}
		d.kick()
	}))
	mux.HandleFunc("/vpn/log", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		b, _ := os.ReadFile(logPath)
		lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
		if len(lines) > 80 {
			lines = lines[len(lines)-80:]
		}
		reply(w, 200, map[string]any{"lines": lines})
	}))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" {
			http.NotFound(w, r)
			return
		}
		if !d.allowed(r) {
			w.Header().Set("WWW-Authenticate", `Basic realm="NordVPN for Transmission (use your Transmission login)", charset="UTF-8"`)
			http.Error(w, "Sign in with your Transmission login.", 401)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Frame-Options", "SAMEORIGIN")
		_, _ = w.Write(panelHTML)
	})
	mux.HandleFunc("/icon.png", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		w.Header().Set("Cache-Control", "max-age=86400")
		_, _ = w.Write(iconPNG)
	})
	return mux
}

func updateConfig(change func(map[string]any) error) error {
	path := filepath.Join(varDir, "config.json")
	b, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	m := map[string]any{}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil {
		return err
	}
	if err := change(m); err != nil {
		return err
	}
	out, _ := json.MarshalIndent(m, "", "  ")
	uid, gid := -1, -1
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
	cmd := exec.Command("/usr/syno/synoman/webman/modules/authenticate.cgi")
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
	if out, err := exec.Command("id", "-Gn", user).Output(); err == nil {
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
	log.Print(msg)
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
	if err := os.WriteFile(p+".tmp", []byte(k+"\n"), 0600); err != nil {
		return
	}
	if fi, err := os.Stat(varDir); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			_ = os.Chown(p+".tmp", int(st.Uid), int(st.Gid))
		}
	}
	if os.Rename(p+".tmp", p) == nil {
		cgiKeyVal.Lock()
		cgiKeyVal.v = k
		cgiKeyVal.Unlock()
	}
}
