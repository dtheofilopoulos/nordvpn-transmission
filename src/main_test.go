package main

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestProcIP(t *testing.T) {
	cases := map[string]string{
		"0200050A":                         "10.5.0.2",
		"0100007F":                         "127.0.0.1",
		"00000000":                         "0.0.0.0",
		"00000000000000000000000001000000": "::1",
		"0000000000000000FFFF00000200050A": "10.5.0.2", // ::ffff:10.5.0.2
		"00000000000000000000000000000000": "::",
	}
	for in, want := range cases {
		if got := procIP(in); got == nil || got.String() != want {
			t.Errorf("procIP(%s) = %v, want %s", in, got, want)
		}
	}
	if procIP("zz") != nil {
		t.Error("procIP accepted junk")
	}
}

func TestReadSockets(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "udp")
	body := `  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   1: 0200050A:C8D5 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 1111 2 0
   2: 00000000:1A73 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 2222 2 0
   3: 024DA8C0:CE8E 014DA8C0:14E7 01 00000000:00000000 00:00000000 00000000     0        0 3333 2 0
`
	if err := os.WriteFile(p, []byte(body), 0644); err != nil {
		t.Fatal(err)
	}
	s := readSockets(p)
	if len(s) != 3 {
		t.Fatalf("got %d sockets", len(s))
	}
	if s[0].addr != "10.5.0.2" || s[0].port != 51413 || s[0].inode != "1111" || s[0].connected {
		t.Errorf("first socket: %+v", s[0])
	}
	if s[1].port != 6771 || s[1].addr != "0.0.0.0" {
		t.Errorf("LPD socket: %+v", s[1])
	}
	if !s[2].connected {
		t.Errorf("connected socket not recognised: %+v", s[2])
	}
}

func TestWildcard(t *testing.T) {
	yes := [][2]string{{"192.168.*.*", "192.168.1.20"}, {"127.0.0.1", "127.0.0.1"}, {"10.?.0.1", "10.5.0.1"}, {"*", "8.8.8.8"}}
	no := [][2]string{{"192.168.*.*", "10.0.0.1"}, {"127.0.0.1", "127.0.0.2"}, {"10.?.0.1", "10.55.0.1"}}
	for _, c := range yes {
		if !wildcardMatch(c[0], c[1]) {
			t.Errorf("%s should match %s", c[0], c[1])
		}
	}
	for _, c := range no {
		if wildcardMatch(c[0], c[1]) {
			t.Errorf("%s shouldn't match %s", c[0], c[1])
		}
	}
}

func TestSameSite(t *testing.T) {
	req := func(host, remote string, h map[string]string) bool {
		r := httptest.NewRequest("POST", "http://"+host+"/vpn/state", nil)
		r.RemoteAddr = remote
		for k, v := range h {
			r.Header.Set(k, v)
		}
		return sameSite(r)
	}
	lan := "192.168.1.30:50000"
	if !req("nas:9095", lan, nil) {
		t.Error("a program (no browser headers) was refused")
	}
	if !req("nas:9095", lan, map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "http://nas:9091"}) {
		t.Error("Transmissionic on the same NAS was refused")
	}
	if req("nas:9095", lan, map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}) {
		t.Error("another website was let in")
	}
	if req("nas:9095", lan, map[string]string{"Origin": "https://evil.example"}) {
		t.Error("another website (older browser) was let in")
	}
	if !req("nas:9095", lan, map[string]string{"Origin": "http://nas:9091"}) {
		t.Error("same host, other port (older browser) was refused")
	}
	if !req("127.0.0.1:9095", "127.0.0.1:40000", map[string]string{"Origin": "https://me.example:9092"}) {
		t.Error("the login proxy on the NAS was refused")
	}
	if req("127.0.0.1:9095", "127.0.0.1:40000", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://evil.example"}) {
		t.Error("another website was let in through the proxy")
	}
}

func TestTokenFormat(t *testing.T) {
	for _, ok := range []string{"e9f2ab03c4d5e6f708192a3b4c5d6e7f8091a2b3c4d5e6f708192a3b4c5d6e7f", "abc123def456abc123def456"} {
		if !tokenRe.MatchString(ok) {
			t.Errorf("valid token refused: %s", ok)
		}
	}
	for _, bad := range []string{"short", "has space in it 1234567890", `quote"1234567890123456789`, "tab\t1234567890123456789"} {
		if tokenRe.MatchString(bad) {
			t.Errorf("bad token accepted: %q", bad)
		}
	}
}

func TestBackoff(t *testing.T) {
	if backoff(0) != 5*time.Second || backoff(100) != 5*time.Minute {
		t.Errorf("backoff: %v .. %v", backoff(0), backoff(100))
	}
}

func TestControlKey(t *testing.T) {
	k := controlKey()
	if len(k) != 48 || !validControlKey(k) || validControlKey(k[:47]+"0") && k[47] != '0' {
		t.Errorf("control key %q", k)
	}
	if validControlKey("") {
		t.Error("empty key accepted")
	}
}

func TestWantedGrace(t *testing.T) {
	dir := t.TempDir()
	old := varDir
	varDir = dir
	defer func() { varDir = old }()
	t.Setenv("NORDVPND_VARDIR", dir) // packageInstalled() is true in tests
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"token":"abc123def456abc123def456","country":"NL"}`), 0600)
	os.WriteFile(filepath.Join(dir, "state"), []byte("on\n"), 0644)
	d := &daemon{}
	if _, on, err := d.wanted(); !on || err != nil {
		t.Fatalf("on=%v err=%v", on, err)
	}
	// An upgrade: the files vanish for a moment. The VPN stays on.
	os.Remove(filepath.Join(dir, "config.json"))
	os.Remove(filepath.Join(dir, "state"))
	if cfg, on, _ := d.wanted(); !on || cfg.Country != "NL" {
		t.Fatalf("during an upgrade: on=%v country=%q", on, cfg.Country)
	}
	// Damaged settings while on: fail closed (still on, with an error).
	os.WriteFile(filepath.Join(dir, "state"), []byte("on\n"), 0644)
	os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"token": "abc`), 0600)
	d.goneSince = time.Now().Add(-time.Hour)
	if _, on, err := d.wanted(); !on || err == nil {
		t.Fatalf("damaged settings: on=%v err=%v", on, err)
	}
}
