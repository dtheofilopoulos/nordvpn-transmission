package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// fakeArr answers like Radarr 5 / Sonarr 3 for what arr.go uses.
type fakeArr struct {
	app   string
	mu    sync.Mutex
	posts map[string]map[string]any
}

func (f *fakeArr) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("X-Api-Key") != "k" {
		w.WriteHeader(401)
		return
	}
	j := func(v any) { json.NewEncoder(w).Encode(v) }
	inLib := map[string]any{"id": 7, "tmdbId": 603, "tvdbId": 81189, "title": "Owned", "year": 1999, "hasFile": true,
		"statistics": map[string]any{"percentOfEpisodes": 100.0}, "seasons": []any{map[string]any{"seasonNumber": 0}, map[string]any{"seasonNumber": 1}}}
	fresh := map[string]any{"tmdbId": 27205, "tvdbId": 121361, "title": "New One", "year": 2010, "overview": strings.Repeat("x", 400),
		"images": []any{map[string]any{"coverType": "poster", "remoteUrl": "https://image.tmdb.org/p.jpg"}}, "folder": "New One (2010)"}
	switch p := r.URL.Path; {
	case p == "/api/v3/system/status":
		j(map[string]string{"appName": map[string]string{"radarr": "Radarr", "sonarr": "Sonarr"}[f.app], "version": "5.0"})
	case p == "/api/v3/qualityprofile":
		j([]any{map[string]any{"id": 1, "name": "Any"}, map[string]any{"id": 4, "name": "HD-1080p"}})
	case p == "/api/v3/rootfolder":
		j([]any{map[string]any{"path": "/volume1/video/Movies", "freeSpace": 1}, map[string]any{"path": "/volume1/video/Kids", "freeSpace": 2}})
	case p == "/api/v3/languageprofile":
		j([]any{map[string]any{"id": 3}})
	case strings.HasSuffix(p, "/lookup") && r.URL.Query().Get("term") == "tvdb:81189",
		strings.HasSuffix(p, "/lookup/tmdb") && r.URL.Query().Get("tmdbId") == "603":
		if f.app == "radarr" {
			j(inLib)
		} else {
			j([]any{inLib})
		}
	case strings.HasSuffix(p, "/lookup/tmdb"):
		j(fresh)
	case strings.HasSuffix(p, "/lookup"):
		if r.URL.Query().Get("term") == "tvdb:121361" {
			j([]any{fresh})
		} else {
			j([]any{inLib, fresh})
		}
	case r.Method == "POST":
		var m map[string]any
		b, _ := io.ReadAll(r.Body)
		json.Unmarshal(b, &m)
		f.mu.Lock()
		f.posts[p] = m
		f.mu.Unlock()
		w.WriteHeader(201)
		j(m)
	default:
		w.WriteHeader(404)
	}
}

func TestArr(t *testing.T) {
	old := auto
	defer func() { auto = old }()
	for _, app := range []string{"radarr", "sonarr"} {
		f := &fakeArr{app: app, posts: map[string]map[string]any{}}
		srv := httptest.NewServer(f)
		defer srv.Close()
		auto = &autoEngine{loaded: true}
		if app == "radarr" {
			auto.cfg = AutoConfig{RadarrURL: srv.URL, RadarrProfile: 4, RadarrRoot: "/volume1/video/Kids"}
			auto.sec.RadarrKey = "k"
		} else {
			auto.cfg = AutoConfig{SonarrURL: srv.URL}
			auto.sec.SonarrKey = "k"
		}

		if _, err := auto.arrTest(app, srv.URL, "wrong"); err == nil || !strings.Contains(err.Error(), "API key") {
			t.Fatalf("%s wrong key: %v", app, err)
		}
		o, err := auto.arrTest(app, srv.URL, "") // saved key
		if err != nil || len(o.Profiles) != 2 || len(o.Roots) != 2 || !strings.HasPrefix(o.Version, arrName[app]) {
			t.Fatalf("%s test: %+v %v", app, o, err)
		}
		if _, err := auto.arrTest(map[string]string{"radarr": "sonarr", "sonarr": "radarr"}[app], srv.URL, "k"); err == nil {
			t.Fatalf("%s: wrong app accepted", app)
		}

		items, err := auto.arrLookup(app, "matrix")
		if err != nil || len(items) != 2 {
			t.Fatalf("%s lookup: %v %v", app, items, err)
		}
		if !items[0].InLib || !items[0].HasFile || items[1].InLib || items[1].Poster == "" || len([]rune(items[1].Overview)) > 280 {
			t.Fatalf("%s items: %+v", app, items)
		}
		if app == "sonarr" && items[0].Seasons != 1 {
			t.Fatalf("seasons: %+v", items[0])
		}

		// Already there: searched again, not added.
		title, action, err := auto.arrAdd(app, items[0].ID)
		if err != nil || action != "searching" || title != "Owned" {
			t.Fatalf("%s again: %s %s %v", app, title, action, err)
		}
		cmd := f.posts["/api/v3/command"]
		if app == "radarr" && cmd["name"] != "MoviesSearch" || app == "sonarr" && cmd["name"] != "SeriesSearch" {
			t.Fatalf("%s command: %v", app, cmd)
		}

		// New: added with the chosen (or first) profile and folder, searched.
		title, action, err = auto.arrAdd(app, items[1].ID)
		if err != nil || action != "added" || title != "New One" {
			t.Fatalf("%s add: %s %s %v", app, title, action, err)
		}
		if app == "radarr" {
			m := f.posts["/api/v3/movie"]
			if m["qualityProfileId"] != 4.0 || m["rootFolderPath"] != "/volume1/video/Kids" || m["monitored"] != true || m["folder"] != nil {
				t.Fatalf("movie: %v", m)
			}
			if opts, _ := m["addOptions"].(map[string]any); opts["searchForMovie"] != true {
				t.Fatalf("movie options: %v", m["addOptions"])
			}
		} else {
			m := f.posts["/api/v3/series"]
			if m["qualityProfileId"] != 1.0 || m["rootFolderPath"] != "/volume1/video/Movies" || m["languageProfileId"] != 3.0 || m["seasonFolder"] != true {
				t.Fatalf("series: %v", m)
			}
			if opts, _ := m["addOptions"].(map[string]any); opts["searchForMissingEpisodes"] != true {
				t.Fatalf("series options: %v", m["addOptions"])
			}
		}
	}
	auto = &autoEngine{loaded: true}
	if _, err := auto.arrLookup("radarr", "x"); err == nil || !strings.Contains(err.Error(), "set up Radarr") {
		t.Fatalf("unconfigured: %v", err)
	}
}

func TestReachErr(t *testing.T) {
	c := arrConn{app: "radarr", base: "http://no-such-host.invalid:7878", key: "k"}
	if err := c.do("GET", "/api/v3/system/status", nil, nil); err == nil || !strings.Contains(err.Error(), "couldn't find no-such-host.invalid") {
		t.Errorf("dns: %v", err)
	}
	c.base = "http://127.0.0.1:1"
	if err := c.do("GET", "/x", nil, nil); err == nil || !strings.Contains(err.Error(), "refused the connection") {
		t.Errorf("refused: %v", err)
	}
	c.base = "http://jeltz.direct.quickconnect.to:8310"
	if err := c.do("GET", "/x", nil, nil); err == nil || !strings.Contains(err.Error(), "QuickConnect") || !strings.Contains(err.Error(), "7878") {
		t.Errorf("quickconnect: %v", err)
	}
}
