package main

// Settings window inside DSM.
//
// DSM serves the package's ui folder at /webman/3rdparty/NordVPNTransmission/
// and runs index.cgi there as the package user. This program, started as
// that CGI, checks that the request comes from a signed-in DSM administrator
// and passes it on to the root helper on 127.0.0.1, with a key only the
// package user and the helper can read. The browser never talks to the
// helper's port, so this works over HTTPS and needs no second login.

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const cgiKeyHeader = "X-Nordvpnd-Key"

func cgiKeyPath() string { return filepath.Join(varDir, "cgi.key") }

// ensureCGIKey creates the shared key, readable only by the package user.
func ensureCGIKey() string {
	if b, err := os.ReadFile(cgiKeyPath()); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return strings.TrimSpace(string(b))
	}
	buf := make([]byte, 32)
	_, _ = rand.Read(buf)
	key := hex.EncodeToString(buf)
	uid, gid := -1, -1
	if fi, err := os.Stat(varDir); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			uid, gid = int(st.Uid), int(st.Gid)
		}
	}
	_ = writeFileAtomic(cgiKeyPath(), []byte(key+"\n"), 0600, uid, gid)
	return key
}

var cgiKey string

// dsmAdmin returns the DSM user behind this CGI request if they are an
// administrator. authenticate.cgi reads the session cookie and SynoToken from
// the CGI environment we inherit.
func dsmAdmin() (string, bool) {
	out, err := exec.Command("/usr/syno/synoman/webman/modules/authenticate.cgi").Output()
	if err != nil {
		return "", false
	}
	user := strings.TrimSpace(string(out))
	if user == "" || strings.ContainsAny(user, " \n:") {
		return "", false
	}
	b, _ := os.ReadFile("/etc/group")
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Split(line, ":")
		if len(f) >= 4 && f[0] == "administrators" {
			for _, m := range strings.Split(f[3], ",") {
				if m == user {
					return user, true
				}
			}
		}
	}
	return user, false
}

func runCGI() error {
	return cgi.Serve(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Type", "application/json")
		if _, ok := dsmAdmin(); !ok {
			w.WriteHeader(403)
			fmt.Fprint(w, `{"error":"Sign in to DSM as an administrator to change the VPN."}`)
			return
		}
		path := r.URL.Query().Get("p")
		if !strings.HasPrefix(path, "vpn/") || strings.Contains(path, "..") {
			w.WriteHeader(404)
			fmt.Fprint(w, `{"error":"not found"}`)
			return
		}
		cfg, _ := loadConfig()
		key, _ := os.ReadFile(cgiKeyPath())
		req, _ := http.NewRequest(r.Method, "http://127.0.0.1:"+strconv.Itoa(apiPort(cfg))+"/"+path, r.Body)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set(cgiKeyHeader, strings.TrimSpace(string(key)))
		c := &http.Client{Timeout: 20 * time.Second}
		resp, err := c.Do(req)
		if err != nil {
			w.WriteHeader(503)
			fmt.Fprint(w, `{"error":"helper_down"}`)
			return
		}
		defer resp.Body.Close()
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, io.LimitReader(resp.Body, 4<<20))
	}))
}
