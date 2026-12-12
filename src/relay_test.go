package main

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestRelayToTransmissionist(t *testing.T) {
	oldRoot, oldTM := rootDir, tmPkgDir
	rootDir, tmPkgDir = t.TempDir(), t.TempDir()
	defer func() { rootDir, tmPkgDir = oldRoot, oldTM }()
	push = &pushStore{}
	handOver.done = false
	tmRefuseRoot = false
	defer func() { tmRefuseRoot = true }()

	// Not installed: nothing to hand over to.
	if err := tmNotify(PushMsg{Title: "x"}, false); err != errNoTM {
		t.Fatal(err)
	}
	var got []string
	var imported map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Tm-Key") != strings.Repeat("a", 48) {
			w.WriteHeader(403)
			return
		}
		got = append(got, r.URL.Path)
		if r.URL.Path == "/transmissionist/hook/push-import" {
			json.NewDecoder(r.Body).Decode(&imported)
			w.Write([]byte(`{"ok":true,"took":true}`))
			return
		}
		w.Write([]byte(`{"ok":true,"devices":2}`))
	}))
	defer srv.Close()
	port := srv.URL[strings.LastIndex(srv.URL, ":")+1:]
	os.MkdirAll(filepath.Join(tmPkgDir, "var"), 0755)
	os.MkdirAll(filepath.Join(tmPkgDir, "target", "ui"), 0755)
	os.WriteFile(filepath.Join(tmPkgDir, "var", "notify.key"), []byte(strings.Repeat("a", 48)+"\n"), 0600)
	os.WriteFile(filepath.Join(tmPkgDir, "target", "ui", "port.txt"), []byte(port), 0644)

	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	if _, err := push.PublicKey(); err != nil {
		t.Fatal(err)
	}
	if err := push.Add(PushSub{Endpoint: "https://web.push.apple.com/a", P256dh: b64u.EncodeToString(ua.PublicKey().Bytes()), Auth: b64u.EncodeToString(make([]byte, 16))}); err != nil {
		t.Fatal(err)
	}
	if err := tmNotify(PushMsg{Title: "VPN back on", Body: "b"}, false); err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0] != "/transmissionist/hook/push-import" || got[1] != "/transmissionist/hook/notify" {
		t.Fatal(got)
	}
	if subs, _ := imported["subs"].([]any); len(subs) != 1 || imported["d"] == "" {
		t.Fatal("devices not handed over", imported)
	}
	if push.Count() != 0 || push.CountAll() != 1 {
		t.Fatal("handed-over devices: want kept as moved only", push.Count(), push.CountAll())
	}
	if tmDevices() != 2 {
		t.Fatal("devices count")
	}
}
