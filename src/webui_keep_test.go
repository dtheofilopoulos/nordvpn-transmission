package main

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestWebUIKeep(t *testing.T) {
	t.Cleanup(keepWatch.Wait) // its notification wait ends before other tests change the folders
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
	// No real notifications from tests (left in place: a reinstall's
	// goroutine may still call it after the test ends).
	restoredNotify = func(Config, string, string, string) {}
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

func TestWebDirsOrder(t *testing.T) {
	exe := "/nowhere/transmission/target/bin/transmission-daemon" // not on disk: no built-in paths read
	got := webDirs(map[string]string{"HOME": "/var/packages/transmission/var"}, exe)
	want := []string{
		"/var/packages/transmission/var/.local/share/transmission/public_html",
		"/nowhere/transmission/target/share/transmission/public_html",
		"/nowhere/transmission/target/share/transmission/web",
		"/usr/local/share/transmission/public_html",
		"/usr/share/transmission/public_html",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("order:\n got %v\nwant %v", got, want)
	}
	got = webDirs(map[string]string{"CLUTCH_HOME": "/c", "TRANSMISSION_WEB_HOME": "/x/web", "XDG_DATA_HOME": "/d", "XDG_DATA_DIRS": "/a:/b:/usr/share", "HOME": "/h"}, "")
	if strings.Join(got, "|") != "/c|/x/web|/d/transmission/public_html|/a/transmission/public_html|/b/transmission/public_html|/usr/share/transmission/public_html|/usr/local/share/transmission/public_html" {
		t.Error(got)
	}
	// A share folder built into the binary comes right after the home folder.
	bin := filepath.Join(t.TempDir(), "bin", "transmission-daemon")
	os.MkdirAll(filepath.Dir(bin), 0755)
	os.WriteFile(bin, []byte("\x00ELF junk\x00/opt/tr/share\x00XDG_DATA_DIRS\x00"), 0755)
	got = webDirs(map[string]string{"HOME": "/h"}, bin)
	if len(got) < 4 || got[1] != filepath.Join(filepath.Dir(filepath.Dir(bin)), "share/transmission/public_html") || got[3] != "/opt/tr/share/transmission/public_html" {
		t.Error(got)
	}
}

func TestArchiveStray(t *testing.T) {
	base := t.TempDir()
	mk := func(rel, body string) string {
		d := filepath.Join(base, rel)
		os.MkdirAll(d, 0755)
		os.WriteFile(filepath.Join(d, "index.html"), []byte(body), 0644)
		return d
	}
	stock := mk("home/.local/share/transmission/public_html", "<title>Transmission Web Interface</title>")
	ours := mk("pkg/share/transmission/public_html", "<title>Transmissionic</title>")
	u := &webuiUpdater{}

	// Transmissionic served first: nothing to do.
	if m := u.archiveStray([]string{ours, stock}); len(m) != 0 {
		t.Fatalf("moved %v", m)
	}
	// No Transmissionic anywhere: keep() installs it, nothing archived.
	if m := u.archiveStray([]string{stock}); len(m) != 0 {
		t.Fatalf("moved %v", m)
	}
	// A stock copy ahead of Transmissionic is archived.
	m := u.archiveStray([]string{stock, ours})
	if len(m) != 1 || m[0] != stock {
		t.Fatalf("moved %v", m)
	}
	if _, err := os.Stat(stock); !os.IsNotExist(err) {
		t.Fatal("stock copy still in place")
	}
	matches, _ := filepath.Glob(stock + ".stock-*")
	if len(matches) != 1 {
		t.Fatalf("archive: %v", matches)
	}
	// Not again within 30 minutes; and .keep-original is respected.
	stock = mk("home/.local/share/transmission/public_html", "stock")
	if m := u.archiveStray([]string{stock, ours}); len(m) != 0 {
		t.Fatal("archived twice in a row")
	}
	u.archiveTry = time.Time{}
	os.MkdirAll(stock+".keep-original", 0755)
	if m := u.archiveStray([]string{stock, ours}); len(m) != 0 {
		t.Fatal("ignored .keep-original")
	}
}
