package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestWebUIKeep(t *testing.T) {
	pkg := tgz(t, map[string]string{"index.html": "<title>Transmissionic</title>", "version.txt": "v2.2.0\n"})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			http.Redirect(w, r, "/releases/tag/v2.2.0", http.StatusFound)
		case "/releases/tag/v2.2.0":
			w.Write([]byte("ok"))
		case "/releases/download/v2.2.0/Transmissionic-webui-v2.2.0.tar.gz":
			w.Write(pkg)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	restoredNotify = func(Config, string, string, string) {}
	defer func() { restoredNotify = logNotify }()
	oldBase, oldRoot, oldDB := webuiBase, rootDir, schedulerDB
	webuiBase, rootDir, schedulerDB = srv.URL+"/releases", t.TempDir(), filepath.Join(t.TempDir(), "none.db")
	defer func() { webuiBase, rootDir, schedulerDB = oldBase, oldRoot, oldDB }()

	stock := func() string {
		dir := filepath.Join(t.TempDir(), "public_html")
		os.MkdirAll(dir, 0755)
		os.WriteFile(filepath.Join(dir, "index.html"), []byte("<title>Transmission Web Interface 4.1.5</title>"), 0644)
		return dir
	}
	wait := func(u *webuiUpdater) {
		for i := 0; i < 200 && u.state("").Running; i++ {
			time.Sleep(10 * time.Millisecond)
		}
	}
	is := func(dir string) bool { ok, _ := isTransmissionic(dir); return ok }

	// Never used here: left alone
	u, dir := &webuiUpdater{}, stock()
	u.keep(dir)
	wait(u)
	if is(dir) {
		t.Fatal("installed without any sign it's used")
	}

	// Seen before (the helper's own note): put back, with the new stock UI as the original
	os.WriteFile(webuiMarker(), []byte("x"), 0600)
	u, dir = &webuiUpdater{}, stock()
	os.MkdirAll(dir+".original", 0755)
	os.WriteFile(filepath.Join(dir+".original", "index.html"), []byte("old 4.0 UI"), 0644)
	u.keep(dir)
	wait(u)
	if !is(dir) {
		t.Fatalf("not reinstalled: %+v", u.state(dir))
	}
	if b, _ := os.ReadFile(filepath.Join(dir+".original", "index.html")); string(b) != "<title>Transmission Web Interface 4.1.5</title>" {
		t.Errorf("original not refreshed: %q", b)
	}
	// and not again within 30 minutes if it fails, nor while fine
	u.keep(dir)

	// Original put back on purpose: left alone
	u, dir = &webuiUpdater{}, stock()
	os.WriteFile(dir+".keep-original", nil, 0644)
	u.keep(dir)
	wait(u)
	if is(dir) {
		t.Error("ignored keep-original")
	}

	// No note, but a Transmissionic updater task in DSM's Task Scheduler
	os.Remove(webuiMarker())
	os.WriteFile(schedulerDB, []byte("....sh /volume1/scripts/webui-updater.sh...."), 0600)
	u, dir = &webuiUpdater{}, stock()
	u.keep(dir)
	wait(u)
	if !is(dir) {
		t.Error("scheduler task not taken as a sign")
	}
	// Transmissionic seen: the note is written
	u.keep(dir)
	if _, err := os.Stat(webuiMarker()); err != nil {
		t.Error("note not written")
	}
}
