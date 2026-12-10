package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A fake Radarr: a process named Radarr, with its settings where Radarr keeps
// them, answering like Radarr.
func TestDetectRadarr(t *testing.T) {
	py, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	os.MkdirAll(filepath.Join(home, ".config", "Radarr"), 0755)
	port := 17000 + os.Getpid()%2000
	os.WriteFile(filepath.Join(home, ".config", "Radarr", "config.xml"), []byte(fmt.Sprintf("<Config><Port>%d</Port><UrlBase></UrlBase><ApiKey>abc123</ApiKey></Config>", port)), 0644)
	bin := filepath.Join(dir, "Radarr")
	real, _ := filepath.EvalSymlinks(py)
	if err := os.Symlink(real, bin); err != nil { // the process is named after the link
		t.Skip(err)
	}
	script := fmt.Sprintf(`
import http.server, json
class H(http.server.BaseHTTPRequestHandler):
    def log_message(self, *a): pass
    def do_GET(self):
        if self.headers.get("X-Api-Key") != "abc123":
            self.send_response(401); self.end_headers(); return
        b = json.dumps({"appName": "Radarr", "version": "5.9.0"}).encode()
        self.send_response(200); self.end_headers(); self.wfile.write(b)
http.server.HTTPServer(("127.0.0.1", %d), H).serve_forever()
`, port)
	cmd := exec.Command(bin, "-c", script)
	cmd.Env = append(os.Environ(), "HOME="+home, "NO_PROXY=*")
	if err := cmd.Start(); err != nil {
		t.Skip(err)
	}
	defer cmd.Process.Kill()
	time.Sleep(700 * time.Millisecond)
	os.Setenv("NO_PROXY", "*")
	var got *Detected
	for _, d := range detectServices() {
		if d.App == "radarr" && strings.Contains(d.URL, fmt.Sprint(port)) {
			d := d
			got = &d
		}
	}
	if got == nil || !got.Key || got.Version != "5.9.0" || got.key != "abc123" {
		t.Fatalf("%+v", got)
	}
	old := auto
	defer func() { auto = old }()
	oldVar, oldRoot := varDir, rootDir
	varDir, rootDir = t.TempDir(), t.TempDir()
	defer func() { varDir, rootDir = oldVar, oldRoot }()
	auto = &autoEngine{}
	if err := auto.applyDetected([]Detected{*got}); err != nil {
		t.Fatal(err)
	}
	if auto.cfg.RadarrURL != got.URL || auto.sec.RadarrKey != "abc123" {
		t.Fatalf("%+v", auto.cfg)
	}
}
