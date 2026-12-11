package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func tgz(t *testing.T, files map[string]string) []byte {
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for n, c := range files {
		_ = tw.WriteHeader(&tar.Header{Name: n, Mode: 0644, Size: int64(len(c)), Typeflag: tar.TypeReg})
		_, _ = tw.Write([]byte(c))
	}
	tw.Close()
	gz.Close()
	return b.Bytes()
}

func TestUntarRefusesEscape(t *testing.T) {
	dst := t.TempDir()
	err := untarGz(bytes.NewReader(tgz(t, map[string]string{"../evil": "x"})), filepath.Join(dst, "out"))
	if err == nil || !strings.Contains(err.Error(), "unsafe") {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dst, "evil")); err == nil {
		t.Fatal("wrote outside")
	}
}

func TestWebUIUpdate(t *testing.T) {
	pkg := tgz(t, map[string]string{"index.html": "<title>Transmissionic</title>", "version.txt": "v2.0.0\n", "js/app.js": "x", "default.json": "{}"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/v2.0.0", http.StatusFound)
		case "/releases/tag/v2.0.0":
			w.Write([]byte("ok"))
		case "/releases/download/v2.0.0/Transmissionic-webui-v2.0.0.tar.gz":
			w.Write(pkg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := webuiBase
	webuiBase = srv.URL + "/releases"
	defer func() { webuiBase = old }()

	dir := filepath.Join(t.TempDir(), "web")
	os.MkdirAll(dir, 0755)
	os.WriteFile(filepath.Join(dir, "index.html"), []byte("<title>Transmission Web</title>"), 0644)
	os.WriteFile(filepath.Join(dir, "default.json"), []byte(`{"servers":[1]}`), 0644)
	os.WriteFile(filepath.Join(dir, "vpn.json"), []byte(`{"enabled":true}`), 0644)

	u := &webuiUpdater{}
	if err := u.start(dir); err != nil {
		t.Fatal(err)
	}
	if u.start(dir) == nil {
		t.Error("second start while running accepted")
	}
	for i := 0; i < 100 && u.state("").Running; i++ {
		time.Sleep(20 * time.Millisecond)
	}
	s := u.state(dir)
	if s.Error != "" || s.Installed != "v2.0.0" || s.Latest != "v2.0.0" {
		t.Fatalf("%+v", s)
	}
	read := func(p string) string { b, _ := os.ReadFile(filepath.Join(dir, p)); return string(b) }
	if read("default.json") != `{"servers":[1]}` || read("vpn.json") != `{"enabled":true}` || read("js/app.js") != "x" {
		t.Error("files not carried over")
	}
	if b, _ := os.ReadFile(filepath.Join(dir+".original", "index.html")); !strings.Contains(string(b), "Transmission Web") {
		t.Error("original not backed up")
	}
	if _, err := os.Stat(dir + ".previous"); err == nil {
		t.Error(".previous left behind")
	}
	os.WriteFile(dir+".keep-original", nil, 0644)
	if u.start(dir) == nil {
		t.Error("ignored keep-original")
	}
}

func TestWebUIReplaceIfGone(t *testing.T) {
	pkg := tgz(t, map[string]string{"index.html": "<title>Transmissionic</title>", "version.txt": "v1.9.1\n", "js/app.js": "y"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/v1.9.1", http.StatusFound)
		case "/releases/tag/v1.9.1", "/releases/tag/v1.8.0":
			w.Write([]byte("ok"))
		case "/releases/download/v1.9.1/Transmissionic-webui-v1.9.1.tar.gz":
			w.Write(pkg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	old := webuiBase
	webuiBase = srv.URL + "/releases"
	defer func() { webuiBase = old }()

	mk := func(ver string) string {
		dir := filepath.Join(t.TempDir(), "web")
		os.MkdirAll(dir, 0755)
		os.WriteFile(filepath.Join(dir, "index.html"), []byte("<title>Transmissionic</title>"), 0644)
		os.WriteFile(filepath.Join(dir, "version.txt"), []byte(ver+"\n"), 0644)
		return dir
	}
	wait := func(u *webuiUpdater) {
		for i := 0; i < 100 && u.state("").Running; i++ {
			time.Sleep(20 * time.Millisecond)
		}
	}
	// A release that still exists is left alone, even when it isn't the latest
	u := &webuiUpdater{}
	dir := mk("v1.8.0")
	u.replaceIfGone(dir)
	wait(u)
	if installedWebUI(dir) != "v1.8.0" {
		t.Error("replaced a web UI whose release still exists")
	}
	// One from releases that are gone (renumbered) is replaced by the latest
	u = &webuiUpdater{}
	dir = mk("v2.7.1")
	u.replaceIfGone(dir)
	wait(u)
	if installedWebUI(dir) != "v1.9.1" {
		t.Errorf("not replaced: %q", installedWebUI(dir))
	}
}
