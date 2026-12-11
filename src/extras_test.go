package main

import (
	"bytes"
	"fmt"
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

func TestKeyHint(t *testing.T) {
	for in, want := range map[string]string{"": "", "short": "", "123456789012345": "", "a1b2c3d4e5f6a7b8": "a7b8", "κλειδίκλειδίκλειδί": "ειδί"} {
		if got := keyHint(in); got != want {
			t.Errorf("keyHint(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestBencodeHugeLength(t *testing.T) {
	for _, in := range []string{"9223372036854775807:x", "d4:info9223372036854775800:e", "99999999999999999999:x"} {
		if _, err := parseTorrent([]byte(in)); err == nil {
			t.Errorf("parseTorrent(%q) accepted", in)
		}
	}
}

func TestWriteFileAtomicIgnoresPlantedLink(t *testing.T) {
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	_ = os.WriteFile(victim, []byte("keep"), 0600)
	_ = os.Symlink(victim, filepath.Join(dir, "x.tmp")) // the old fixed temporary name
	if err := writeFileAtomic(filepath.Join(dir, "x"), []byte("new"), 0644, -1, -1); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(victim); string(b) != "keep" {
		t.Errorf("the linked file was overwritten: %q", b)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "x")); string(b) != "new" {
		t.Errorf("x = %q", b)
	}
	if ents, _ := os.ReadDir(dir); len(ents) != 3 {
		t.Errorf("temporary file left behind: %d entries", len(ents))
	}
}

func TestCrossAge(t *testing.T) {
	now := int64(1_800_000_000)
	if got := crossAge(now, now-90); got != 90 {
		t.Errorf("first check: %d", got)
	}
	if got := crossAge(now, -(now - 30)); got != 30 {
		t.Errorf("checked again: %d", got)
	}
}

func TestDiskResumeAt(t *testing.T) {
	gb := int64(1) << 30
	if got := diskResumeAt(5); got != 6*gb {
		t.Errorf("5 GB: resumes at %d", got)
	}
	if got := diskResumeAt(50); got != 55*gb {
		t.Errorf("50 GB: resumes at %d", got)
	}
}

func TestPruneRemoved(t *testing.T) {
	e := &autoEngine{}
	now := time.Now()
	e.removedLog = append(e.removedLog, RemovedTorrent{Hash: "old", At: now.Add(-15 * 24 * time.Hour)})
	for i := 0; i < removedMax+5; i++ {
		e.removedLog = append(e.removedLog, RemovedTorrent{Hash: fmt.Sprint(i), At: now})
	}
	e.pruneRemoved()
	if len(e.removedLog) != removedMax || e.removedLog[0].Hash != "5" {
		t.Errorf("kept %d, first %q", len(e.removedLog), e.removedLog[0].Hash)
	}
}

func TestReadTorrentFileRefusesLinks(t *testing.T) {
	dir := t.TempDir()
	secret := filepath.Join(dir, "secret")
	_ = os.WriteFile(secret, []byte("d4:infod4:name1:xee"), 0600)
	link := filepath.Join(dir, "x.torrent")
	_ = os.Symlink(secret, link)
	if b := readTorrentFile(link); b != nil {
		t.Errorf("read through a link: %q", b)
	}
	if b := readTorrentFile(secret); b == nil {
		t.Error("a regular file wasn't read")
	}
	if b := readTorrentFile(dir); b != nil {
		t.Error("read a folder")
	}
}

func TestHealthBootUnit(t *testing.T) {
	old := bootUnit
	defer func() { bootUnit = old }()
	tmp := t.TempDir()
	bootUnit = filepath.Join(tmp, "missing.service")
	// A package folder of its own (with INFO), so nothing real is read
	oldInfo, oldVar, oldRoot := pkgInfo, varDir, rootDir
	defer func() { pkgInfo, varDir, rootDir = oldInfo, oldVar, oldRoot }()
	pkgInfo, varDir, rootDir = filepath.Join(tmp, "INFO"), filepath.Join(tmp, "var"), filepath.Join(tmp, "root")
	_ = os.WriteFile(filepath.Join(tmp, "INFO"), []byte("package=x\n"), 0644)
	auto.mu.Lock()
	oldLoaded, oldCfg := auto.loaded, auto.cfg
	auto.loaded = false
	auto.mu.Unlock()
	defer func() {
		auto.mu.Lock()
		auto.loaded, auto.cfg = oldLoaded, oldCfg
		auto.mu.Unlock()
	}()
	d := &daemon{}
	h := d.health()
	found := false
	for _, c := range h.Checks {
		if c.ID == "boot" {
			found = true
			if c.OK || c.Fix == "" {
				t.Errorf("missing unit: %+v", c)
			}
		}
	}
	if !found || h.OK {
		t.Errorf("health: %+v", h)
	}
}
