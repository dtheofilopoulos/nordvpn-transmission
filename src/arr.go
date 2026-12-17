package main

// Radarr (movies) and Sonarr (TV) from the web UI: look a title up, then add
// it with the chosen quality profile and root folder and let Radarr or Sonarr
// search for it right away. They pick the release and hand it to Transmission
// themselves, so their own sorting and renaming apply. Something already in
// the library is searched for again instead of added twice.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var arrName = map[string]string{"radarr": "Radarr", "sonarr": "Sonarr"}

type arrConn struct {
	app, base, key string
	profile        int
	root           string
}

func (e *autoEngine) arrConn(app string) (arrConn, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.load()
	c := arrConn{app: app}
	switch app {
	case "radarr":
		c.base, c.key, c.profile, c.root = e.cfg.RadarrURL, e.sec.RadarrKey, e.cfg.RadarrProfile, e.cfg.RadarrRoot
	case "sonarr":
		c.base, c.key, c.profile, c.root = e.cfg.SonarrURL, e.sec.SonarrKey, e.cfg.SonarrProfile, e.cfg.SonarrRoot
	default:
		return c, errors.New("unknown app")
	}
	if c.base == "" || c.key == "" {
		return c, fmt.Errorf("set up %s first (Settings → Sorting & cleanup)", arrName[app])
	}
	return c, nil
}

var arrClient = &http.Client{Timeout: 45 * time.Second}

func (c arrConn) do(method, path string, body any, out any) error {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, strings.TrimRight(c.base, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("X-Api-Key", c.key)
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := arrClient.Do(req)
	if err != nil {
		return reachErr(arrName[c.app], err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	switch {
	case resp.StatusCode == 401 || resp.StatusCode == 403:
		return fmt.Errorf("%s didn't accept the API key", arrName[c.app])
	case resp.StatusCode == 404:
		return errNotFound
	case resp.StatusCode/100 != 2:
		return fmt.Errorf("%s reported an error (%d)%s. Its own log says more", arrName[c.app], resp.StatusCode, arrMessage(b))
	}
	if out != nil {
		if err := json.Unmarshal(b, out); err != nil {
			return fmt.Errorf("unexpected answer from %s (is that %s's address?)", arrName[c.app], arrName[c.app])
		}
	}
	return nil
}

var errNotFound = errors.New("not found")

// arrMessage: Radarr and Sonarr explain a refused request as
// [{"errorMessage": "..."}] or {"message": "..."}.
func arrMessage(b []byte) string {
	var list []struct {
		ErrorMessage string `json:"errorMessage"`
	}
	if json.Unmarshal(b, &list) == nil && len(list) > 0 && list[0].ErrorMessage != "" {
		return ": " + list[0].ErrorMessage
	}
	var one struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &one) == nil && one.Message != "" {
		return ": " + one.Message
	}
	return ""
}

// --- settings: test, quality profiles and root folders ----------------------------------

type arrOptions struct {
	Version  string `json:"version"`
	Profiles []struct {
		ID   int    `json:"id"`
		Name string `json:"name"`
	} `json:"profiles"`
	Roots []struct {
		Path string `json:"path"`
		Free int64  `json:"freeSpace"`
	} `json:"roots"`
}

func (e *autoEngine) arrTest(app, base, key string) (arrOptions, error) {
	var o arrOptions
	if _, ok := arrName[app]; !ok {
		return o, errors.New("unknown app")
	}
	c := arrConn{app: app, base: strings.TrimRight(strings.TrimSpace(base), "/"), key: strings.TrimSpace(key)}
	if c.key == "" {
		// The saved key, only to the machine it was saved for.
		if saved, err := e.arrConn(app); (err == nil || saved.key != "") && sameHost(saved.base, c.base) {
			c.key = saved.key
		}
	}
	if c.base == "" || c.key == "" {
		return o, fmt.Errorf("enter %s's address and API key", arrName[app])
	}
	var st struct {
		AppName string `json:"appName"`
		Version string `json:"version"`
	}
	if err := c.do("GET", "/api/v3/system/status", nil, &st); err != nil {
		if errors.Is(err, errNotFound) {
			return o, fmt.Errorf("no %s API at that address (Radarr 3+ and Sonarr 3+ are needed)", arrName[app])
		}
		return o, err
	}
	if st.AppName != "" && !strings.EqualFold(st.AppName, arrName[app]) {
		return o, fmt.Errorf("that address is %s, not %s", st.AppName, arrName[app])
	}
	o.Version = strings.TrimSpace(arrName[app] + " " + st.Version)
	if err := c.do("GET", "/api/v3/qualityprofile", nil, &o.Profiles); err != nil {
		return o, err
	}
	if err := c.do("GET", "/api/v3/rootfolder", nil, &o.Roots); err != nil {
		return o, err
	}
	return o, nil
}

// --- lookup -----------------------------------------------------------------------------

type ArrItem struct {
	ID       int    `json:"id"` // TMDb id (movies) or TVDB id (series)
	Title    string `json:"title"`
	Year     int    `json:"year,omitempty"`
	Overview string `json:"overview,omitempty"`
	Poster   string `json:"poster,omitempty"`
	Status   string `json:"status,omitempty"`  // released, announced, continuing, ended…
	Seasons  int    `json:"seasons,omitempty"` // series
	Runtime  int    `json:"runtime,omitempty"` // minutes
	Network  string `json:"network,omitempty"`
	InLib    bool   `json:"in_library"`
	HasFile  bool   `json:"downloaded"` // movie on disk / every episode on disk
}

type arrRaw struct {
	ID        int    `json:"id"`
	TmdbID    int    `json:"tmdbId"`
	TvdbID    int    `json:"tvdbId"`
	Title     string `json:"title"`
	Year      int    `json:"year"`
	Overview  string `json:"overview"`
	Status    string `json:"status"`
	Runtime   int    `json:"runtime"`
	Network   string `json:"network"`
	HasFile   bool   `json:"hasFile"`
	RemotePos string `json:"remotePoster"`
	Images    []struct {
		CoverType string `json:"coverType"`
		RemoteURL string `json:"remoteUrl"`
		URL       string `json:"url"`
	} `json:"images"`
	Seasons []struct {
		SeasonNumber int `json:"seasonNumber"`
	} `json:"seasons"`
	Statistics *struct {
		Percent float64 `json:"percentOfEpisodes"`
	} `json:"statistics"`
}

func (r arrRaw) item(app string) ArrItem {
	it := ArrItem{Title: r.Title, Year: r.Year, Status: r.Status, Runtime: r.Runtime, Network: r.Network, InLib: r.ID > 0}
	if app == "radarr" {
		it.ID, it.HasFile = r.TmdbID, r.HasFile
	} else {
		it.ID = r.TvdbID
		for _, s := range r.Seasons {
			if s.SeasonNumber > 0 {
				it.Seasons++
			}
		}
		it.HasFile = r.ID > 0 && r.Statistics != nil && r.Statistics.Percent >= 100
	}
	it.Poster = r.RemotePos
	for _, im := range r.Images {
		if im.CoverType == "poster" && strings.HasPrefix(im.RemoteURL, "https://") {
			it.Poster = im.RemoteURL
			break
		}
	}
	if !strings.HasPrefix(it.Poster, "https://") {
		it.Poster = ""
	}
	if r := []rune(strings.TrimSpace(r.Overview)); len(r) > 280 {
		it.Overview = strings.TrimSpace(string(r[:279])) + "…"
	} else {
		it.Overview = string(r)
	}
	return it
}

func (e *autoEngine) arrLookup(app, q string) ([]ArrItem, error) {
	c, err := e.arrConn(app)
	if err != nil {
		return nil, err
	}
	path := "/api/v3/movie/lookup?term="
	if app == "sonarr" {
		path = "/api/v3/series/lookup?term="
	}
	var raw []arrRaw
	if err := c.do("GET", path+url.QueryEscape(q), nil, &raw); err != nil {
		if errors.Is(err, errNotFound) {
			return []ArrItem{}, nil
		}
		return nil, err
	}
	out := []ArrItem{}
	for _, r := range raw {
		if it := r.item(app); it.ID > 0 && it.Title != "" {
			out = append(out, it)
		}
		if len(out) == 30 {
			break
		}
	}
	return out, nil
}

// --- add (or search again) --------------------------------------------------------------

// arrAdd adds a movie (TMDb id) or series (TVDB id) and starts its search.
// It answers with the title and "added" or "searching" (already there).
func (e *autoEngine) arrAdd(app string, id int) (string, string, error) {
	c, err := e.arrConn(app)
	if err != nil {
		return "", "", err
	}
	if id <= 0 {
		return "", "", errors.New("bad id")
	}
	// The full lookup record is what Radarr and Sonarr expect back, with
	// our choices added.
	var rec map[string]any
	if app == "radarr" {
		if err := c.do("GET", "/api/v3/movie/lookup/tmdb?tmdbId="+strconv.Itoa(id), nil, &rec); err != nil {
			return "", "", err
		}
	} else {
		var list []map[string]any
		if err := c.do("GET", "/api/v3/series/lookup?term="+url.QueryEscape("tvdb:"+strconv.Itoa(id)), nil, &list); err != nil {
			return "", "", err
		}
		if len(list) == 0 {
			return "", "", errors.New("Sonarr couldn't find that series any more")
		}
		rec = list[0]
	}
	title, _ := rec["title"].(string)
	if lib, _ := rec["id"].(float64); lib > 0 {
		cmd := map[string]any{"name": "MoviesSearch", "movieIds": []int{int(lib)}}
		if app == "sonarr" {
			cmd = map[string]any{"name": "SeriesSearch", "seriesId": int(lib)}
		}
		if err := c.do("POST", "/api/v3/command", cmd, nil); err != nil {
			return title, "", err
		}
		return title, "searching", nil
	}
	profile, root, err := c.defaults()
	if err != nil {
		return title, "", err
	}
	rec["qualityProfileId"] = profile
	rec["rootFolderPath"] = root
	rec["monitored"] = true
	delete(rec, "folder") // computed from the root folder
	if app == "radarr" {
		if _, ok := rec["minimumAvailability"]; !ok {
			rec["minimumAvailability"] = "released"
		}
		rec["addOptions"] = map[string]any{"searchForMovie": true, "monitor": "movieOnly"}
		err = c.do("POST", "/api/v3/movie", rec, nil)
	} else {
		rec["seasonFolder"] = true
		// Sonarr 3 needs a language profile; Sonarr 4 has none (404).
		var langs []struct {
			ID int `json:"id"`
		}
		if c.do("GET", "/api/v3/languageprofile", nil, &langs) == nil && len(langs) > 0 {
			rec["languageProfileId"] = langs[0].ID
		}
		rec["addOptions"] = map[string]any{"monitor": "all", "searchForMissingEpisodes": true, "searchForCutoffUnmetEpisodes": false}
		err = c.do("POST", "/api/v3/series", rec, nil)
	}
	if err != nil {
		return title, "", err
	}
	return title, "added", nil
}

// defaults: the saved quality profile and root folder, or the first ones
// Radarr or Sonarr lists when none was chosen (or the chosen one is gone).
func (c arrConn) defaults() (int, string, error) {
	var profiles []struct {
		ID int `json:"id"`
	}
	if err := c.do("GET", "/api/v3/qualityprofile", nil, &profiles); err != nil {
		return 0, "", err
	}
	var roots []struct {
		Path string `json:"path"`
	}
	if err := c.do("GET", "/api/v3/rootfolder", nil, &roots); err != nil {
		return 0, "", err
	}
	if len(profiles) == 0 || len(roots) == 0 {
		return 0, "", fmt.Errorf("%s has no quality profile or root folder yet: add one in %s's settings", arrName[c.app], arrName[c.app])
	}
	profile, root := profiles[0].ID, roots[0].Path
	for _, p := range profiles {
		if p.ID == c.profile {
			profile = p.ID
		}
	}
	for _, r := range roots {
		if r.Path == c.root {
			root = r.Path
		}
	}
	return profile, root, nil
}

// --- routes -----------------------------------------------------------------------------

func (d *daemon) arrRoutes(mux *http.ServeMux, guard guardFunc) {
	mux.HandleFunc("/vpn/arr/test", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			App string `json:"app"`
			URL string `json:"url"`
			Key string `json:"key"`
		}
		if err := readJSON(r, &in, 4096); err != nil {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		o, err := auto.arrTest(in.App, in.URL, in.Key)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, o)
	}))
	mux.HandleFunc("/vpn/arr/lookup", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			App   string `json:"app"`
			Query string `json:"query"`
		}
		if err := readJSON(r, &in, 4096); err != nil || strings.TrimSpace(in.Query) == "" || len(in.Query) > 200 {
			reply(w, 400, map[string]string{"error": "type what to look for"})
			return
		}
		items, err := auto.arrLookup(in.App, strings.TrimSpace(in.Query))
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		reply(w, 200, map[string]any{"results": items})
	}))
	mux.HandleFunc("/vpn/arr/add", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			App string `json:"app"`
			ID  int    `json:"id"`
		}
		if err := readJSON(r, &in, 4096); err != nil {
			reply(w, 400, map[string]string{"error": "That didn't arrive properly. Reload the page and try again."})
			return
		}
		title, action, err := auto.arrAdd(in.App, in.ID)
		if err != nil {
			reply(w, 502, map[string]string{"error": err.Error()})
			return
		}
		auto.event("arr", fmt.Sprintf("%s: %s %s", arrName[in.App], map[string]string{"added": "added", "searching": "searching again for"}[action], title))
		reply(w, 200, map[string]string{"title": title, "action": action})
	}))
}
