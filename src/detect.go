package main

// Finds Prowlarr, Jackett, Radarr, Sonarr and Jellyfin running on this NAS
// (as Synology packages, in Docker, or plain processes), reads their port and
// API key from their own settings, and checks the address works from here.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

type Detected struct {
	App     string `json:"app"` // prowlarr, jackett, radarr, sonarr, jellyfin
	Name    string `json:"name"`
	URL     string `json:"url"`
	Version string `json:"version,omitempty"`
	Key     bool   `json:"key"` // the API key was found (and works)
	key     string
}

var detectApps = []struct {
	app, name, conf string
	port            int
	api             string // status path
}{
	{"radarr", "Radarr", "Radarr", 7878, "/api/v3/system/status"},
	{"sonarr", "Sonarr", "Sonarr", 8989, "/api/v3/system/status"},
	{"prowlarr", "Prowlarr", "Prowlarr", 9696, "/api/v1/system/status"},
	{"jackett", "Jackett", "Jackett", 9117, "/api/v2.0/server/config"},
	{"jellyfin", "Jellyfin", "jellyfin", 8096, "/System/Info/Public"},
}

var (
	xmlTag = func(tag string) *regexp.Regexp { return regexp.MustCompile("<" + tag + ">([^<]*)</" + tag + ">") }
	xPort  = xmlTag("Port")
	xBase  = xmlTag("UrlBase")
	xKey   = xmlTag("ApiKey")
	xJPort = xmlTag("HttpServerPortNumber")
	xJBase = xmlTag("BaseUrl")
)

func detectServices() []Detected {
	procs, _ := filepath.Glob("/proc/[0-9]*")
	var out []Detected
	seen := map[string]bool{}
	for _, a := range detectApps {
		for _, p := range procs {
			pid, err := strconv.Atoi(filepath.Base(p))
			if err != nil {
				continue
			}
			comm := strings.ToLower(strings.TrimSpace(readProc(pid, "comm")))
			cmd := strings.ToLower(readProc(pid, "cmdline"))
			if !(strings.HasPrefix(comm, a.app) || strings.Contains(cmd, "/"+a.app+"\x00") || strings.Contains(cmd, a.app+".dll") ||
				(a.app == "jackett" && strings.Contains(cmd, "jackettconsole"))) {
				continue
			}
			if seen[a.app] {
				break
			}
			d := Detected{App: a.app, Name: a.name}
			port, base, key := a.port, "", ""
			root := fmt.Sprintf("/proc/%d/root", pid)
			for _, c := range configCandidates(pid, a.conf) {
				b, err := os.ReadFile(root + c)
				if err != nil {
					continue
				}
				s := string(b)
				switch a.app {
				case "jackett":
					var j struct {
						Port   int    `json:"Port"`
						APIKey string `json:"APIKey"`
						Base   string `json:"BasePathOverride"`
					}
					if json.Unmarshal(b, &j) == nil {
						if j.Port > 0 {
							port = j.Port
						}
						key, base = j.APIKey, j.Base
					}
				case "jellyfin":
					if m := xJPort.FindStringSubmatch(s); m != nil {
						port, _ = strconv.Atoi(m[1])
					}
					if m := xJBase.FindStringSubmatch(s); m != nil {
						base = m[1]
					}
				default:
					if m := xPort.FindStringSubmatch(s); m != nil {
						port, _ = strconv.Atoi(m[1])
					}
					if m := xBase.FindStringSubmatch(s); m != nil {
						base = m[1]
					}
					if m := xKey.FindStringSubmatch(s); m != nil {
						key = m[1]
					}
				}
				break
			}
			base = "/" + strings.Trim(base, "/")
			if base == "/" {
				base = ""
			}
			ports := []int{port}
			if hp := dockerPort(pid, port); hp > 0 && hp != port {
				ports = append(ports, hp)
			}
			for _, pt := range ports {
				u := fmt.Sprintf("http://127.0.0.1:%d%s", pt, base)
				ver, keyOK, ok := probeApp(a.app, u, a.api, key)
				if ok {
					d.URL, d.Version, d.Key = u, ver, keyOK
					if keyOK {
						d.key = key
					}
					break
				}
			}
			if d.URL != "" {
				out = append(out, d)
				seen[a.app] = true
				break
			}
		}
	}
	return out
}

// configCandidates: where the app keeps its settings, as the process sees it.
func configCandidates(pid int, name string) []string {
	var c []string
	args := strings.Split(readProc(pid, "cmdline"), "\x00")
	for _, a := range args {
		for _, pre := range []string{"-data=", "/data=", "--data=", "--datadir=", "-datadir="} {
			if v, ok := strings.CutPrefix(a, pre); ok {
				c = append(c, v)
			}
		}
	}
	for i, a := range args {
		if (a == "--datadir" || a == "-d" || a == "--configdir" || a == "-c") && i+1 < len(args) {
			c = append(c, args[i+1])
		}
	}
	env := procEnv(pid)
	if h := env["HOME"]; h != "" {
		c = append(c, h+"/.config/"+name)
	}
	if x := env["XDG_CONFIG_HOME"]; x != "" {
		c = append(c, x+"/"+name)
	}
	c = append(c, "/config", "/config/"+name, "/var/lib/"+strings.ToLower(name), "/etc/"+strings.ToLower(name))
	var files []string
	for _, d := range c {
		for _, f := range []string{"config.xml", "ServerConfig.json", "network.xml", "config/network.xml"} {
			files = append(files, filepath.Clean(d+"/"+f))
		}
	}
	return files
}

// dockerPort: the NAS port Docker publishes a container's port on.
func dockerPort(pid, port int) int {
	m := dockerIDRe.FindStringSubmatch(readProc(pid, "cgroup"))
	if m == nil || which("docker") == "docker" {
		return 0
	}
	out, err := run("docker", "port", m[1], strconv.Itoa(port))
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(out, "\n") {
		if i := strings.LastIndex(l, ":"); i > 0 {
			if n, err := strconv.Atoi(strings.TrimSpace(l[i+1:])); err == nil {
				return n
			}
		}
	}
	return 0
}

// probeApp checks an address: whether it answers as the app, and whether the
// key works. It answers the version when it can tell.
func probeApp(app, base, path, key string) (string, bool, bool) {
	c := &http.Client{Timeout: 5 * time.Second}
	get := func(withKey bool) (*http.Response, error) {
		u := base + path
		if app == "jackett" && withKey {
			u += "?apikey=" + key
		}
		req, _ := http.NewRequest("GET", u, nil)
		if withKey && app != "jackett" {
			req.Header.Set("X-Api-Key", key)
		}
		return c.Do(req)
	}
	if app == "jellyfin" {
		resp, err := get(false)
		if err != nil {
			return "", false, false
		}
		defer resp.Body.Close()
		var info struct {
			Product string `json:"ProductName"`
			Version string `json:"Version"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&info)
		return info.Version, false, resp.StatusCode == 200 && strings.Contains(strings.ToLower(info.Product), "jellyfin")
	}
	if key != "" {
		if resp, err := get(true); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode == 200 {
				var st struct {
					Version string `json:"version"`
				}
				_ = json.NewDecoder(resp.Body).Decode(&st)
				return st.Version, true, true
			}
		}
	}
	// No key, or it didn't work: is anything there at all?
	resp, err := get(false)
	if err != nil {
		return "", false, false
	}
	resp.Body.Close()
	return "", false, resp.StatusCode == 401 || resp.StatusCode == 403 || resp.StatusCode == 200 || resp.StatusCode == 302
}

// applyDetected fills in what isn't set up yet.
func (e *autoEngine) applyDetected(found []Detected) error {
	e.mu.Lock()
	e.load()
	c := e.cfg
	sec := e.sec
	e.mu.Unlock()
	var k autoKeys
	set := func(dst *string) *string { return dst }
	searchSet := false
	for _, f := range found {
		key := f.key
		switch f.App {
		case "radarr":
			if c.RadarrURL == "" || sec.RadarrKey == "" {
				c.RadarrURL = f.URL
				if key != "" {
					k.Radarr = set(&key)
				}
			}
		case "sonarr":
			if c.SonarrURL == "" || sec.SonarrKey == "" {
				c.SonarrURL = f.URL
				if key != "" {
					k.Sonarr = set(&key)
				}
			}
		case "prowlarr", "jackett": // Prowlarr comes first, and wins
			if !searchSet && (c.SearchURL == "" || sec.SearchKey == "") {
				searchSet = true
				c.SearchKind, c.SearchURL = f.App, f.URL
				if key != "" {
					k.Search = set(&key)
				}
			}
		case "jellyfin":
			if c.JellyURL == "" {
				c.JellyURL = f.URL
			}
		}
	}
	if err := validAuto(&c); err != nil {
		return err
	}
	return e.setConfig(c, k)
}

var (
	detectMu   sync.Mutex
	detectList []Detected
	detectAt   time.Time
)

// detectCached: what runs on the NAS, looked up at most once a minute.
func detectCached() []Detected {
	detectMu.Lock()
	defer detectMu.Unlock()
	if detectAt.IsZero() || time.Since(detectAt) > time.Minute {
		detectList, detectAt = detectServices(), time.Now()
	}
	if detectList == nil {
		return []Detected{}
	}
	return detectList
}
