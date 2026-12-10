package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestMakeAndParseTorrent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "My Film")
	os.MkdirAll(filepath.Join(dir, "Subs"), 0755)
	os.WriteFile(filepath.Join(dir, "film.mkv"), bytes.Repeat([]byte("x"), 700000), 0644)
	os.WriteFile(filepath.Join(dir, "Subs", "en.srt"), []byte("subtitle"), 0644)
	os.WriteFile(filepath.Join(dir, ".DS_Store"), []byte("junk"), 0644)
	os.MkdirAll(filepath.Join(dir, "@eaDir"), 0755)
	os.WriteFile(filepath.Join(dir, "@eaDir", "thumb"), []byte("junk"), 0644)
	d := &daemon{}
	fi, _ := os.Stat(dir)
	file, err := d.makeTorrent(dir, dir, fi, MakeRequest{Trackers: []string{"https://t.example/announce"}, Private: true, Comment: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	m, err := parseTorrent(b)
	if err != nil {
		t.Fatal(err)
	}
	if m.Name != "My Film" || len(m.Files) != 2 || m.Size != 700008 || len(m.Hash) != 40 {
		t.Fatalf("%+v", m)
	}
	if m.Files[1].Path != "My Film/film.mkv" && m.Files[0].Path != "My Film/Subs/en.srt" {
		t.Fatalf("paths %+v", m.Files)
	}
	if !bytes.Contains(b, []byte("7:privatei1e")) || !bytes.Contains(b, []byte("https://t.example/announce")) {
		t.Fatal("private flag or tracker missing")
	}
	// Pieces: 700008 bytes in 256 KiB pieces = 3 pieces = 60 bytes of hashes.
	if !bytes.Contains(b, []byte("6:pieces60:")) {
		t.Fatal("wrong piece count")
	}
	// One file torrent.
	one := filepath.Join(t.TempDir(), "a.iso")
	os.WriteFile(one, []byte("data"), 0644)
	fi, _ = os.Stat(one)
	f2, err := d.makeTorrent(one, one, fi, MakeRequest{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ = os.ReadFile(f2)
	if m, err := parseTorrent(b); err != nil || m.Name != "a.iso" || m.Size != 4 {
		t.Fatalf("%+v %v", m, err)
	}
	if _, err := parseTorrent([]byte("d4:infoi3ee")); err == nil {
		t.Fatal("bad info accepted")
	}
}

func TestDeadReason(t *testing.T) {
	dead := trFull{Trackers: []trTracker{{Tried: true, Result: "Unregistered torrent"}}}
	if deadReason(dead) == "" {
		t.Error("unregistered not dead")
	}
	alive := trFull{Trackers: []trTracker{{Tried: true, Result: "Unregistered torrent"}, {Tried: true, OK: true}}}
	if deadReason(alive) != "" {
		t.Error("one working tracker: not dead")
	}
	timeout := trFull{Trackers: []trTracker{{Tried: true, Result: "Connection timed out"}}}
	if deadReason(timeout) != "" {
		t.Error("timeout isn't dead")
	}
	fresh := trFull{Trackers: []trTracker{{Tried: false}}}
	if deadReason(fresh) != "" {
		t.Error("not announced yet isn't dead")
	}
}

func TestBackupRestore(t *testing.T) {
	oldVar, oldRoot := varDir, rootDir
	varDir, rootDir = t.TempDir(), t.TempDir()
	defer func() { varDir, rootDir = oldVar, oldRoot }()
	os.WriteFile(filepath.Join(varDir, "config.json"), []byte(`{"token":"secret-token","country":"NL"}`), 0600)
	os.WriteFile(rssFeedsPath(), []byte(`{"feeds":[]}`), 0600)
	os.WriteFile(autoSecPath(), []byte(`{"radarr_key":"k"}`), 0600)
	d := &daemon{wake: make(chan struct{}, 1)}
	dir := filepath.Join(t.TempDir(), "bk")
	b, err := d.makeBackup(dir, false)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(filepath.Join(dir, b.Name))
	if bytes.Contains(raw, []byte("secret-token")) {
		t.Fatal("token in a backup without keys")
	}
	time.Sleep(10 * time.Millisecond)
	b2, err := d.makeBackup(dir, true)
	if err != nil || !b2.Secrets {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(filepath.Join(dir, b2.Name)); fi.Mode().Perm() != 0600 {
		t.Fatalf("keys backup mode %v", fi.Mode())
	}
	if n := len(listBackups(dir)); n < 1 {
		t.Fatal("not listed")
	}
	// Change things, then restore the one without keys: the token stays.
	os.WriteFile(filepath.Join(varDir, "config.json"), []byte(`{"token":"secret-token","country":"GR"}`), 0600)
	done, err := d.restoreBackup(dir, b.Name)
	if err != nil {
		t.Fatal(err)
	}
	c, _ := os.ReadFile(filepath.Join(varDir, "config.json"))
	if !strings.Contains(string(c), `"NL"`) || !strings.Contains(string(c), "secret-token") {
		t.Fatalf("restored %v: %s", done, c)
	}
	if _, err := d.restoreBackup(dir, "../../etc/passwd"); err == nil {
		t.Fatal("path accepted")
	}
}

func TestTailFile(t *testing.T) {
	f := filepath.Join(t.TempDir(), "log")
	var b strings.Builder
	for i := 0; i < 1000; i++ {
		b.WriteString("line\n")
	}
	b.WriteString("last\n")
	os.WriteFile(f, []byte(b.String()), 0644)
	l, err := tailFile(f, 10)
	if err != nil || len(l) != 10 || l[9] != "last" {
		t.Fatal(l, err)
	}
}
