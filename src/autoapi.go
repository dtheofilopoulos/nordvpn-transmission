package main

// Web endpoints for the automation, search, usage history, Siri Shortcuts
// and the widget page.

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/base32"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

type guardFunc func(method string, h func(http.ResponseWriter, *http.Request)) http.HandlerFunc

func readJSON(r *http.Request, v any, limit int64) error {
	return json.NewDecoder(io.LimitReader(r.Body, limit)).Decode(v)
}

func (d *daemon) autoRoutes(mux *http.ServeMux, guard guardFunc) {
	mux.HandleFunc("/vpn/auto", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, auto.view())
	}))
	mux.HandleFunc("/vpn/auto/save", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Config    AutoConfig `json:"config"`
			JellyKey  *string    `json:"jellyfin_key"`
			SearchKey *string    `json:"search_key"`
			RadarrKey *string    `json:"radarr_key"`
			SonarrKey *string    `json:"sonarr_key"`
		}
		if err := readJSON(r, &in, 64<<10); err != nil {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		if err := validAuto(&in.Config); err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		if err := auto.setConfig(in.Config, autoKeys{in.JellyKey, in.SearchKey, in.RadarrKey, in.SonarrKey}); err != nil {
			reply(w, 500, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, auto.view())
	}))
	mux.HandleFunc("/vpn/auto/jellyfin-test", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			URL string `json:"url"`
			Key string `json:"key"`
		}
		if err := readJSON(r, &in, 4096); err != nil || strings.TrimSpace(in.URL) == "" {
			reply(w, 400, map[string]string{"error": "enter Jellyfin's address"})
			return
		}
		name, err := auto.testJellyfin(in.URL, in.Key)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]string{"server": name})
	}))
	mux.HandleFunc("/vpn/auto/cleanup-preview", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Rules []CleanRule `json:"rules"`
		}
		if err := readJSON(r, &in, 64<<10); err != nil {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		c := AutoConfig{Cleanup: in.Rules}
		if err := validAuto(&c); err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		list, err := d.torrents()
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		out := auto.cleanRound(d, c, list, true)
		if out == nil {
			out = []map[string]any{}
		}
		reply(w, 200, map[string]any{"torrents": out})
	}))
	mux.HandleFunc("/vpn/usage", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(r.URL.Query().Get("days"))
		if n < 1 || n > 800 {
			n = 400
		}
		reply(w, 200, map[string]any{"days": auto.Usage(n)})
	}))
	mux.HandleFunc("/vpn/search", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Query string `json:"query"`
		}
		if err := readJSON(r, &in, 4096); err != nil || strings.TrimSpace(in.Query) == "" {
			reply(w, 400, map[string]string{"error": "type something to search for"})
			return
		}
		res, err := auto.search(strings.TrimSpace(in.Query))
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"results": res})
	}))
	mux.HandleFunc("/vpn/search/add", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Link string `json:"link"`
			Dir  string `json:"download_dir"`
		}
		if err := readJSON(r, &in, 16<<10); err != nil || !(strings.HasPrefix(in.Link, "magnet:") || strings.HasPrefix(in.Link, "http://") || strings.HasPrefix(in.Link, "https://")) {
			reply(w, 400, map[string]string{"error": "that result has no magnet link or download address"})
			return
		}
		if in.Dir != "" && !strings.HasPrefix(in.Dir, "/") {
			reply(w, 400, map[string]string{"error": "the download folder must be a full path"})
			return
		}
		name, err := d.addTorrent(in.Link, in.Dir)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]string{"name": name})
	}))
	d.arrRoutes(mux, guard)
	d.toolRoutes(mux, guard)
	d.leakRoutes(mux, guard)
	d.undoRoutes(mux, guard)
	d.healthRoutes(mux, guard)
	mux.HandleFunc("/vpn/shortcut-key", guard("GET", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]string{"key": auto.shortcutKey(false)})
	}))
	mux.HandleFunc("/vpn/shortcut-key/new", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, map[string]string{"key": auto.shortcutKey(true)})
	}))
	// Siri Shortcuts and the widget page: not browsers on this NAS's pages,
	// so the shortcut key (in the address or a header) is the login.
	mux.HandleFunc("/vpn/push", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		// The key to subscribe with, and whether this device is subscribed.
		var in struct {
			Endpoint string `json:"endpoint"`
		}
		_ = readJSON(r, &in, 4096)
		k, err := push.PublicKey()
		if err != nil {
			reply(w, 500, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"key": k, "subscribed": in.Endpoint != "" && push.Has(in.Endpoint), "devices": push.Count()})
	}))
	mux.HandleFunc("/vpn/push/subscribe", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in PushSub
		if err := readJSON(r, &in, 8192); err != nil {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		if err := push.Add(in); err != nil {
			reply(w, 400, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"ok": true, "devices": push.Count()})
	}))
	mux.HandleFunc("/vpn/push/unsubscribe", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Endpoint string `json:"endpoint"`
		}
		_ = readJSON(r, &in, 4096)
		push.Remove(in.Endpoint)
		reply(w, 200, map[string]any{"ok": true, "devices": push.Count()})
	}))
	mux.HandleFunc("/vpn/push/test", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Endpoint string `json:"endpoint"`
		}
		_ = readJSON(r, &in, 4096)
		if err := push.SendTo(in.Endpoint, PushMsg{Title: "NordVPN Transmission", Body: "Notifications are on for this device.", Tag: "test"}); err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]bool{"ok": true})
	}))
	mux.HandleFunc("/vpn/sc/", d.shortcut)
	mux.HandleFunc("/vpn/widget", d.widget)
}

// --- shortcut key -------------------------------------------------------------

func (e *autoEngine) shortcutKey(renew bool) string {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.load()
	if e.sec.ShortcutKey == "" || renew {
		b := make([]byte, 20)
		_, _ = rand.Read(b)
		e.sec.ShortcutKey = strings.ToLower(base32.StdEncoding.WithPadding(base32.NoPadding).EncodeToString(b))
		_ = e.saveSecrets()
	}
	return e.sec.ShortcutKey
}

func (e *autoEngine) keyOK(r *http.Request) bool {
	k := r.URL.Query().Get("k")
	if h := r.Header.Get("X-Shortcut-Key"); h != "" {
		k = h
	}
	e.mu.Lock()
	e.load()
	want := e.sec.ShortcutKey
	e.mu.Unlock()
	return want != "" && len(k) == len(want) && subtle.ConstantTimeCompare([]byte(k), []byte(want)) == 1
}

// --- Siri Shortcuts ---------------------------------------------------------------

// shortcut answers in a short sentence Siri can read out.
func (d *daemon) shortcut(w http.ResponseWriter, r *http.Request) {
	say := func(code int, s string) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(code)
		_, _ = io.WriteString(w, s)
	}
	if !auto.keyOK(r) {
		say(401, "The shortcut key is missing or wrong. Copy the address again from the web UI's Settings.")
		return
	}
	login := transmissionLogin()
	action := strings.Trim(strings.TrimPrefix(r.URL.Path, "/vpn/sc/"), "/")
	switch action {
	case "status":
		say(200, d.summary())
	case "pause", "resume":
		method := map[string]string{"pause": "torrent-stop", "resume": "torrent-start"}[action]
		if _, err := d.rpcCall(method, map[string]any{}, login); err != nil {
			say(502, "Transmission didn't do it: "+err.Error())
			return
		}
		say(200, map[string]string{"pause": "All torrents paused.", "resume": "All torrents resumed."}[action])
	case "slow-on", "slow-off", "slow":
		on := action == "slow-on"
		if action == "slow" {
			out, err := d.rpcCall("session-get", map[string]any{"fields": []string{"alt-speed-enabled"}}, login)
			if err != nil {
				say(502, "Transmission didn't answer: "+err.Error())
				return
			}
			cur, _ := out["alt-speed-enabled"].(bool)
			on = !cur
		}
		if _, err := d.rpcCall("session-set", map[string]any{"alt-speed-enabled": on}, login); err != nil {
			say(502, "Transmission didn't do it: "+err.Error())
			return
		}
		say(200, map[bool]string{true: "Slow speeds on.", false: "Normal speeds."}[on])
	case "vpn-on", "vpn-off":
		on := action == "vpn-on"
		if err := setEnabled(on); err != nil {
			say(500, "Couldn't change the VPN: "+err.Error())
			return
		}
		d.kick()
		say(200, map[bool]string{true: "Turning the VPN on.", false: "Turning the VPN off."}[on])
	case "add":
		link := r.URL.Query().Get("url")
		if link == "" && r.Method == "POST" {
			b, _ := io.ReadAll(io.LimitReader(r.Body, 16<<10))
			link = strings.TrimSpace(string(b))
		}
		if !(strings.HasPrefix(link, "magnet:") || strings.HasPrefix(link, "http://") || strings.HasPrefix(link, "https://")) {
			say(400, "Share a magnet link or a torrent's address with this shortcut.")
			return
		}
		name, err := d.addTorrent(link, "")
		if err != nil {
			say(502, "Transmission didn't add it: "+err.Error())
			return
		}
		say(200, "Added "+firstOf(name, "the torrent")+".")
	default:
		say(404, "Unknown shortcut. Use status, pause, resume, slow, slow-on, slow-off, vpn-on, vpn-off or add.")
	}
}

type liveState struct {
	VPN      string // "Protected", "Off", "Connecting", "Not protected"
	VPNClass string // ok, off, warn, bad
	Where    string
	Down, Up int64
	Slow     bool
	Active   []trTorrent
	Counts   map[string]int
	Err      string
}

func (d *daemon) live() liveState {
	var st liveState
	d.mu.Lock()
	s := d.snap
	d.mu.Unlock()
	switch {
	case !s.Enabled:
		st.VPN, st.VPNClass = "VPN off", "off"
	case s.Secure:
		st.VPN, st.VPNClass = "Protected", "ok"
		st.Where = strings.TrimSpace(flagOf(s.ServerCountry) + " " + strings.Split(s.ServerCity, ",")[0])
	case s.Connected:
		st.VPN, st.VPNClass = "Connected", "warn"
	default:
		st.VPN, st.VPNClass = "Not connected", "bad"
	}
	st.Counts = map[string]int{}
	login := transmissionLogin()
	list, err := d.torrents("id", "name", "status", "percentDone", "rateDownload", "rateUpload", "eta", "leftUntilDone", "sizeWhenDone")
	if err != nil {
		st.Err = err.Error()
		return st
	}
	for _, t := range list {
		st.Down += t.RateDownload
		st.Up += t.RateUpload
		switch t.Status {
		case 4:
			st.Counts["downloading"]++
			st.Active = append(st.Active, t)
		case 6:
			st.Counts["seeding"]++
		case 0:
			st.Counts["paused"]++
		case 3, 5:
			st.Counts["queued"]++
		}
	}
	sort.Slice(st.Active, func(i, j int) bool { return st.Active[i].RateDownload > st.Active[j].RateDownload })
	if out, err := d.rpcCall("session-get", map[string]any{"fields": []string{"alt-speed-enabled"}}, login); err == nil {
		st.Slow, _ = out["alt-speed-enabled"].(bool)
	}
	return st
}

func speed(b int64) string {
	switch {
	case b >= 1<<20:
		return fmt.Sprintf("%.1f MB/s", float64(b)/(1<<20))
	case b >= 1<<10:
		return fmt.Sprintf("%.0f kB/s", float64(b)/(1<<10))
	default:
		return fmt.Sprintf("%d B/s", b)
	}
}

// summary: one or two sentences for Siri.
func (d *daemon) summary() string {
	st := d.live()
	if st.Err != "" {
		return st.VPN + ". Transmission didn't answer: " + st.Err
	}
	vpn := st.VPN
	if st.Where != "" {
		vpn += " via " + strings.TrimSpace(strings.TrimLeftFunc(st.Where, func(r rune) bool { return r > 0x1F000 }))
	}
	parts := []string{vpn + "."}
	if n := st.Counts["downloading"]; n > 0 {
		parts = append(parts, fmt.Sprintf("%d downloading at %s", n, speed(st.Down)))
		if len(st.Active) > 0 && st.Active[0].Eta > 0 {
			parts[len(parts)-1] += fmt.Sprintf(", %s done in %s", st.Active[0].Name, human(st.Active[0].Eta))
		}
		parts[len(parts)-1] += "."
	} else {
		parts = append(parts, "Nothing downloading.")
	}
	if st.Slow {
		parts = append(parts, "Slow speeds are on.")
	}
	return strings.Join(parts, " ")
}

func human(sec int64) string {
	d := time.Duration(sec) * time.Second
	switch {
	case d >= 24*time.Hour:
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	case d >= time.Hour:
		return fmt.Sprintf("%d h %d min", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%d min", int(d.Minutes()))
	default:
		return "under a minute"
	}
}

// --- widget page -----------------------------------------------------------------------

var widgetTpl = template.Must(template.New("w").Funcs(template.FuncMap{
	"speed": speed,
	"pct":   func(f float64) string { return fmt.Sprintf("%.0f", f*100) },
	"eta": func(s int64) string {
		if s <= 0 {
			return ""
		}
		return human(s)
	},
}).Parse(`<!DOCTYPE html><html><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<meta http-equiv="refresh" content="30">
<title>Transmission</title>
<style>
:root{--bg:#f6f7fb;--card:#fff;--text:#0f172a;--muted:#5f6e84;--line:#e3e7ef;--accent:#4363ee;--ok:#137a4a;--warn:#b7791f;--bad:#c62828}
@media(prefers-color-scheme:dark){:root{--bg:#0b1220;--card:#111a2e;--text:#e6ebf5;--muted:#93a1b8;--line:#1e2a44;--accent:#7896ff;--ok:#3ccf8e;--warn:#f0b44c;--bad:#ff6b6b}}
*{box-sizing:border-box}html,body{margin:0;background:var(--bg);color:var(--text);font:14px/1.35 -apple-system,BlinkMacSystemFont,"Segoe UI",Roboto,sans-serif}
.w{padding:12px 14px;display:flex;flex-direction:column;gap:8px;min-height:100vh}
.top{display:flex;justify-content:space-between;align-items:center}
.pill{display:inline-flex;align-items:center;gap:6px;font-weight:600;font-size:13px}
.pill i{width:8px;height:8px;border-radius:50%;background:var(--muted)}
.ok i{background:var(--ok)}.warn i{background:var(--warn)}.bad i{background:var(--bad)}
.ok{color:var(--ok)}.warn{color:var(--warn)}.bad{color:var(--bad)}.off{color:var(--muted)}
.where{color:var(--muted);font-size:12px}
.speeds{display:flex;gap:14px;font-size:20px;font-weight:700;font-variant-numeric:tabular-nums}
.speeds span:first-child{color:var(--accent)}
.counts{color:var(--muted);font-size:12px}
.t{display:flex;flex-direction:column;gap:3px}
.n{white-space:nowrap;overflow:hidden;text-overflow:ellipsis;font-size:13px}
.bar{height:4px;border-radius:2px;background:var(--line);overflow:hidden}.bar i{display:block;height:100%;background:var(--accent)}
.m{display:flex;justify-content:space-between;color:var(--muted);font-size:11px;font-variant-numeric:tabular-nums}
.err{color:var(--bad);font-size:12px}
</style></head><body><div class="w">
<div class="top"><span class="pill {{.VPNClass}}"><i></i>{{.VPN}}</span><span class="where">{{.Where}}{{if .Slow}} · 🐢{{end}}</span></div>
{{if .Err}}<div class="err">{{.Err}}</div>{{else}}
<div class="speeds"><span>↓ {{speed .Down}}</span><span>↑ {{speed .Up}}</span></div>
<div class="counts">{{index .Counts "downloading"}} downloading · {{index .Counts "seeding"}} seeding{{with index .Counts "queued"}} · {{.}} queued{{end}}</div>
{{range $i, $t := .Active}}{{if lt $i 3}}<div class="t"><div class="n">{{$t.Name}}</div><div class="bar"><i style="width:{{pct $t.PercentDone}}%"></i></div>
<div class="m"><span>{{pct $t.PercentDone}}% · {{speed $t.RateDownload}}</span><span>{{eta $t.Eta}}</span></div></div>{{end}}{{end}}
{{end}}</div></body></html>`))

func (d *daemon) widget(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !auto.keyOK(r) {
		http.Error(w, "The widget address needs its key: copy it again from the web UI's Settings.", 401)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = widgetTpl.Execute(w, d.live())
}

// --- search -----------------------------------------------------------------------------

type SearchResult struct {
	Title    string `json:"title"`
	Size     int64  `json:"size"`
	Seeders  int    `json:"seeders"`
	Leechers int    `json:"leechers"`
	Indexer  string `json:"indexer"`
	Link     string `json:"link"`
	Date     string `json:"date,omitempty"`
}

func (e *autoEngine) search(q string) ([]SearchResult, error) {
	e.mu.Lock()
	e.load()
	kind, base, key := e.cfg.SearchKind, e.cfg.SearchURL, e.sec.SearchKey
	e.mu.Unlock()
	if kind == "" || base == "" || key == "" {
		return nil, errors.New("set up search first (Settings → Sorting & cleanup)")
	}
	var u string
	hdr := http.Header{}
	if kind == "prowlarr" {
		u = base + "/api/v1/search?type=search&query=" + url.QueryEscape(q)
		hdr.Set("X-Api-Key", key)
	} else {
		u = base + "/api/v2.0/indexers/all/results?apikey=" + url.QueryEscape(key) + "&Query=" + url.QueryEscape(q)
	}
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, err
	}
	req.Header = hdr
	c := &http.Client{Timeout: 60 * time.Second}
	resp, err := c.Do(req)
	if err != nil {
		return nil, reachErr(searchName[kind], err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return nil, fmt.Errorf("%s didn't accept the API key", searchName[kind])
	}
	if resp.StatusCode/100 != 2 {
		return nil, fmt.Errorf("%s reported an error (%d). Its own log says more", searchName[kind], resp.StatusCode)
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	var out []SearchResult
	if kind == "prowlarr" {
		var rs []struct {
			Title       string `json:"title"`
			Size        int64  `json:"size"`
			Seeders     int    `json:"seeders"`
			Leechers    int    `json:"leechers"`
			Indexer     string `json:"indexer"`
			DownloadURL string `json:"downloadUrl"`
			MagnetURL   string `json:"magnetUrl"`
			PublishDate string `json:"publishDate"`
			Protocol    string `json:"protocol"`
		}
		if err := json.Unmarshal(b, &rs); err != nil {
			return nil, errors.New("unexpected answer from Prowlarr")
		}
		for _, x := range rs {
			if x.Protocol != "" && x.Protocol != "torrent" {
				continue
			}
			out = append(out, SearchResult{x.Title, x.Size, x.Seeders, x.Leechers, x.Indexer, firstOf(x.MagnetURL, x.DownloadURL), x.PublishDate})
		}
	} else {
		var rs struct {
			Results []struct {
				Title       string `json:"Title"`
				Size        int64  `json:"Size"`
				Seeders     int    `json:"Seeders"`
				Peers       int    `json:"Peers"`
				Tracker     string `json:"Tracker"`
				Link        string `json:"Link"`
				MagnetURI   string `json:"MagnetUri"`
				PublishDate string `json:"PublishDate"`
			} `json:"Results"`
		}
		if err := json.Unmarshal(b, &rs); err != nil {
			return nil, errors.New("unexpected answer from Jackett")
		}
		for _, x := range rs.Results {
			out = append(out, SearchResult{x.Title, x.Size, x.Seeders, max(x.Peers-x.Seeders, 0), x.Tracker, firstOf(x.MagnetURI, x.Link), x.PublishDate})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Seeders > out[j].Seeders })
	if len(out) > 200 {
		out = out[:200]
	}
	return out, nil
}

var searchName = map[string]string{"prowlarr": "Prowlarr", "jackett": "Jackett"}
