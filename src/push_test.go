package main

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// Our encryption must be readable by an independent implementation (the
// http_ece library behind pywebpush), when it's installed.
func TestPushInterop(t *testing.T) {
	if exec.Command("python3", "-c", "import http_ece").Run() != nil {
		t.Skip("http_ece not installed")
	}
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	auth := make([]byte, 16)
	_, _ = rand.Read(auth)
	msg := `{"title":"Download finished","body":"Big Buck Bunny 2160p · ünïcode ✓"}`
	enc, err := encryptPush(ua.PublicKey().Bytes(), auth, []byte(msg), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	py := `
import sys, base64, http_ece
from cryptography.hazmat.primitives.asymmetric import ec
d = int.from_bytes(base64.urlsafe_b64decode(sys.argv[1] + '=='), 'big')
priv = ec.derive_private_key(d, ec.SECP256R1())
out = http_ece.decrypt(base64.urlsafe_b64decode(sys.argv[3] + '=='), private_key=priv, auth_secret=base64.urlsafe_b64decode(sys.argv[2] + '=='), version='aes128gcm')
sys.stdout.write(out.decode())`
	out, err := exec.Command("python3", "-c", py, b64u.EncodeToString(ua.Bytes()), b64u.EncodeToString(auth), b64u.EncodeToString(enc)).CombinedOutput()
	if err != nil || string(out) != msg {
		t.Fatalf("http_ece couldn't read it: %v %s", err, out)
	}
}

func TestVapidJWT(t *testing.T) {
	k, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	jwt, err := vapidJWT(k, "https://web.push.apple.com", time.Now().Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	parts := strings.Split(jwt, ".")
	if len(parts) != 3 {
		t.Fatal(jwt)
	}
	var claims map[string]any
	cb, _ := b64u.DecodeString(parts[1])
	_ = json.Unmarshal(cb, &claims)
	if claims["aud"] != "https://web.push.apple.com" || !strings.HasPrefix(claims["sub"].(string), "https://") {
		t.Error(claims)
	}
	sig, _ := b64u.DecodeString(parts[2])
	sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if len(sig) != 64 || !ecdsa.Verify(&k.PublicKey, sum[:], new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])) {
		t.Error("signature doesn't verify")
	}
}

func TestPushStore(t *testing.T) {
	old := rootDir
	rootDir = t.TempDir()
	defer func() { rootDir = old }()
	p := &pushStore{}
	k1, err := p.PublicKey()
	if err != nil || len(k1) < 80 {
		t.Fatal(err, k1)
	}
	if _, err := os.Stat(pushKeyPath()); err != nil {
		t.Fatal("key not kept")
	}
	ua, _ := ecdh.P256().GenerateKey(rand.Reader)
	good := PushSub{Endpoint: "https://web.push.apple.com/abc", P256dh: b64u.EncodeToString(ua.PublicKey().Bytes()), Auth: b64u.EncodeToString(make([]byte, 16))}
	if err := p.Add(good); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []PushSub{{Endpoint: "http://x/y", P256dh: good.P256dh, Auth: good.Auth}, {Endpoint: good.Endpoint, P256dh: "short", Auth: good.Auth}} {
		if p.Add(bad) == nil {
			t.Error("accepted", bad)
		}
	}
	_ = p.Add(good) // again: replaces, doesn't duplicate
	if p.Count() != 1 || !p.Has(good.Endpoint) {
		t.Fatal(p.Count())
	}
	p2 := &pushStore{} // reloaded from disk: same key, same device
	if k2, _ := p2.PublicKey(); k2 != k1 || p2.Count() != 1 {
		t.Error("not kept across restarts")
	}
	p.Remove(good.Endpoint)
	if p.Count() != 0 {
		t.Error("not removed")
	}
}
