package main

// The Package Center source, checked from the NAS itself: DSM asks a package
// source for its list with a POST (form fields: architecture, DSM version,
// language), some versions with a GET. If the source answers one but not
// neither, Package Center can't see updates: this says so. (GitHub Pages
// answers a POST with 405; DSM 7 then asks again with a GET.)

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

const sourceURL = "https://dtheofilopoulos.github.io/nordvpn-transmission/index.json"

var srcCheck struct {
	sync.Mutex
	result string
	at     time.Time
}

func sourceStatus() string {
	srcCheck.Lock()
	defer srcCheck.Unlock()
	return srcCheck.result
}

func checkSource() string {
	c := &http.Client{Timeout: 20 * time.Second}
	try := func(method string) (string, error) {
		var body io.Reader
		if method == "POST" {
			body = strings.NewReader(url.Values{"arch": {"x86_64"}, "major": {"7"}, "minor": {"2"}, "build": {"72806"}, "language": {"enu"}, "package_update_channel": {"stable"}}.Encode())
		}
		req, _ := http.NewRequest(method, sourceURL, body)
		if body != nil {
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		}
		req.Header.Set("User-Agent", "synology_x86_64 DSM7")
		resp, err := c.Do(req)
		if err != nil {
			return "", err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return "", fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		var idx struct {
			Packages []struct {
				Package string `json:"package"`
				Version string `json:"version"`
			} `json:"packages"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&idx); err != nil {
			return "", fmt.Errorf("not a package list (%v)", err)
		}
		for _, p := range idx.Packages {
			if p.Package == pkgName {
				return p.Version, nil
			}
		}
		return "", fmt.Errorf("this package isn't listed")
	}
	gv, gerr := try("GET")
	pv, perr := try("POST")
	switch {
	case gerr == nil && perr == nil:
		return "OK: lists " + gv
	case gerr == nil:
		// GitHub Pages refuses POST, and Package Center has been getting
		// every update from this source anyway: a GET is what counts.
		return "OK: lists " + gv
	case perr == nil:
		return "OK: lists " + pv
	}
	return fmt.Sprintf("Unreachable from the NAS (%v)", gerr)
}

// watchSource checks a minute after start and then daily.
func watchSource() {
	time.Sleep(time.Minute)
	for {
		r := checkSource()
		srcCheck.Lock()
		changed := r != srcCheck.result
		srcCheck.result, srcCheck.at = r, time.Now()
		srcCheck.Unlock()
		if changed {
			log.Printf("Package Center source: %s", r)
		}
		time.Sleep(24 * time.Hour)
	}
}
