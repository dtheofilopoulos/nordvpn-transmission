package main

// Web Push: notifications on phones and computers that turned them on in the
// web UI (on iPhone, the web UI added to the Home Screen, over HTTPS).
// Standard Web Push: the message is encrypted for the device (RFC 8291,
// aes128gcm) and the request signed with this helper's own key (VAPID,
// RFC 8292). Nothing passes through a third-party service other than the
// browser maker's push service, which only sees encrypted bytes.

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type PushSub struct {
	Endpoint string    `json:"endpoint"`
	P256dh   string    `json:"p256dh"`
	Auth     string    `json:"auth"`
	Name     string    `json:"name,omitempty"` // device, for the list
	Added    time.Time `json:"added"`
	// Moved to Transmissionist, which sends to it now. Kept here only to
	// reach the device while Transmissionist isn't running.
	Moved bool `json:"moved,omitempty"`
}

type pushStore struct {
	mu     sync.Mutex
	loaded bool
	key    *ecdsa.PrivateKey
	subs   []PushSub
}

var push = &pushStore{}

func pushKeyPath() string  { return filepath.Join(rootDir, "push-key.json") }
func pushSubsPath() string { return filepath.Join(rootDir, "push-devices.json") }

var b64u = base64.RawURLEncoding

func b64any(s string) ([]byte, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "=")
	if b, err := b64u.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}

func (p *pushStore) load() {
	if p.loaded {
		return
	}
	p.loaded = true
	if b, err := os.ReadFile(pushKeyPath()); err == nil {
		var k struct {
			D string `json:"d"`
		}
		if json.Unmarshal(b, &k) == nil {
			if d, err := b64any(k.D); err == nil && len(d) == 32 {
				p.key = keyFromD(d)
			}
		}
	}
	if b, err := os.ReadFile(pushSubsPath()); err == nil {
		_ = json.Unmarshal(b, &p.subs)
	}
}

func keyFromD(d []byte) *ecdsa.PrivateKey {
	c := elliptic.P256()
	k := new(ecdsa.PrivateKey)
	k.PublicKey.Curve = c
	k.D = new(big.Int).SetBytes(d)
	k.PublicKey.X, k.PublicKey.Y = c.ScalarBaseMult(d)
	return k
}

// vapidKey returns the helper's signing key, made once and kept root-only.
func (p *pushStore) vapidKey() (*ecdsa.PrivateKey, error) {
	if p.key != nil {
		return p.key, nil
	}
	k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	d := make([]byte, 32)
	k.D.FillBytes(d)
	b, _ := json.Marshal(map[string]string{"d": b64u.EncodeToString(d)})
	_ = os.MkdirAll(rootDir, 0700)
	if err := writeFileAtomic(pushKeyPath(), b, 0600, 0, 0); err != nil {
		return nil, err
	}
	p.key = k
	return k, nil
}

func pubBytes(k *ecdsa.PublicKey) []byte {
	b := make([]byte, 65)
	b[0] = 4
	k.X.FillBytes(b[1:33])
	k.Y.FillBytes(b[33:])
	return b
}

// PublicKey is what the browser needs to subscribe (applicationServerKey).
func (p *pushStore) PublicKey() (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	k, err := p.vapidKey()
	if err != nil {
		return "", err
	}
	return b64u.EncodeToString(pubBytes(&k.PublicKey)), nil
}

func (p *pushStore) save() {
	b, _ := json.Marshal(p.subs)
	_ = os.MkdirAll(rootDir, 0700)
	_ = writeFileAtomic(pushSubsPath(), b, 0600, 0, 0)
}

func validSub(s *PushSub) error {
	u, err := url.Parse(s.Endpoint)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return errors.New("that isn't a push subscription")
	}
	pk, err1 := b64any(s.P256dh)
	au, err2 := b64any(s.Auth)
	if err1 != nil || err2 != nil || len(pk) != 65 || pk[0] != 4 || len(au) < 16 {
		return errors.New("the subscription's keys aren't valid")
	}
	if len(s.Name) > 80 {
		s.Name = s.Name[:80]
	}
	return nil
}

func (p *pushStore) Add(s PushSub) error {
	if err := validSub(&s); err != nil {
		return err
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	s.Added = time.Now().UTC().Truncate(time.Second)
	out := p.subs[:0]
	for _, x := range p.subs {
		if x.Endpoint != s.Endpoint {
			out = append(out, x)
		}
	}
	if len(out) >= 20 {
		out = out[len(out)-19:] // at most 20 devices; the oldest go
	}
	p.subs = append(out, s)
	p.save()
	return nil
}

func (p *pushStore) Remove(endpoint string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	out := p.subs[:0]
	found := false
	for _, x := range p.subs {
		if x.Endpoint == endpoint {
			found = true
			continue
		}
		out = append(out, x)
	}
	p.subs = out
	if found {
		p.save()
	}
	return found
}

// Count: devices this helper sends to itself (not those moved to Transmissionist).
func (p *pushStore) Count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	n := 0
	for _, x := range p.subs {
		if !x.Moved {
			n++
		}
	}
	return n
}

// CountAll: with the devices moved to Transmissionist.
func (p *pushStore) CountAll() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	return len(p.subs)
}

// MarkMoved: these devices are Transmissionist's now.
func (p *pushStore) MarkMoved(endpoints []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	set := map[string]bool{}
	for _, e := range endpoints {
		set[e] = true
	}
	for i := range p.subs {
		if set[p.subs[i].Endpoint] {
			p.subs[i].Moved = true
		}
	}
	p.save()
}

func (p *pushStore) Has(endpoint string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.load()
	for _, x := range p.subs {
		if x.Endpoint == endpoint {
			return true
		}
	}
	return false
}

// PushMsg is what the web UI's service worker shows.
type PushMsg struct {
	Title string `json:"title"`
	Body  string `json:"body"`
	Tag   string `json:"tag,omitempty"`   // a newer message with the same tag replaces the older one
	Badge *int   `json:"badge,omitempty"` // the app icon's number (active downloads)
	URL   string `json:"url,omitempty"`
}

// Send delivers to every device this helper sends to (with moved ones too
// when Transmissionist can't be reached); devices the push service says are
// gone are forgotten. It returns the first error, if no device got it.
func (p *pushStore) Send(m PushMsg, urgent bool) error { return p.send(m, urgent, false) }

func (p *pushStore) send(m PushMsg, urgent, withMoved bool) error {
	p.mu.Lock()
	p.load()
	key := p.key
	var subs []PushSub
	for _, x := range p.subs {
		if !x.Moved || withMoved {
			subs = append(subs, x)
		}
	}
	p.mu.Unlock()
	if len(subs) == 0 {
		return nil
	}
	if key == nil {
		return errors.New("no push key")
	}
	body, _ := json.Marshal(m)
	var firstErr error
	sent := 0
	for _, s := range subs {
		gone, err := sendPush(key, s, body, urgent, m.Tag)
		if gone {
			p.Remove(s.Endpoint)
			log.Printf("push: a device unsubscribed (%s)", firstOf(s.Name, hostOf(s.Endpoint)))
			continue
		}
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		sent++
	}
	if sent > 0 {
		return nil
	}
	return firstErr
}

// SendTo delivers to one device (the test button).
func (p *pushStore) SendTo(endpoint string, m PushMsg) error {
	p.mu.Lock()
	p.load()
	key := p.key
	var sub *PushSub
	for i := range p.subs {
		if p.subs[i].Endpoint == endpoint {
			s := p.subs[i]
			sub = &s
		}
	}
	p.mu.Unlock()
	if sub == nil || key == nil {
		return errors.New("this device isn't signed up for notifications")
	}
	body, _ := json.Marshal(m)
	gone, err := sendPush(key, *sub, body, false, m.Tag)
	if gone {
		p.Remove(endpoint)
		return errors.New("the push service says this device is no longer signed up; turn notifications on again")
	}
	return err
}

func hostOf(u string) string {
	if p, err := url.Parse(u); err == nil {
		return p.Host
	}
	return u
}

var pushClient = &http.Client{Timeout: 20 * time.Second}

func sendPush(key *ecdsa.PrivateKey, s PushSub, body []byte, urgent bool, topic string) (gone bool, err error) {
	ua, _ := b64any(s.P256dh)
	auth, _ := b64any(s.Auth)
	payload, err := encryptPush(ua, auth, body, nil, nil)
	if err != nil {
		return false, err
	}
	u, _ := url.Parse(s.Endpoint)
	jwt, err := vapidJWT(key, u.Scheme+"://"+u.Host, time.Now().Add(12*time.Hour))
	if err != nil {
		return false, err
	}
	req, _ := http.NewRequest("POST", s.Endpoint, bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Encoding", "aes128gcm")
	req.Header.Set("TTL", "86400")
	req.Header.Set("Authorization", "vapid t="+jwt+", k="+b64u.EncodeToString(pubBytes(&key.PublicKey)))
	if urgent {
		req.Header.Set("Urgency", "high")
	} else {
		req.Header.Set("Urgency", "normal")
	}
	if topic != "" {
		// A newer message waiting for an offline device replaces this one.
		t := strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
				return r
			}
			return '-'
		}, topic)
		if len(t) > 32 {
			t = t[:32]
		}
		req.Header.Set("Topic", t)
	}
	resp, err := pushClient.Do(req)
	if err != nil {
		return false, fmt.Errorf("push service: %v", err)
	}
	defer resp.Body.Close()
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
	switch {
	case resp.StatusCode == 404 || resp.StatusCode == 410:
		return true, nil
	case resp.StatusCode/100 == 2:
		return false, nil
	default:
		return false, fmt.Errorf("push service answered HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
}

// --- RFC 8291 (message encryption) ----------------------------------------------

func hkdf(salt, ikm, info []byte, n int) []byte {
	m := hmac.New(sha256.New, salt)
	m.Write(ikm)
	prk := m.Sum(nil)
	m = hmac.New(sha256.New, prk)
	m.Write(info)
	m.Write([]byte{1})
	return m.Sum(nil)[:n]
}

// encryptPush encrypts body for a device (its public key ua and auth secret).
// asKey and salt are only given by tests; normally they're new each time.
func encryptPush(ua, auth, body []byte, asKey *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	curve := ecdh.P256()
	uaPub, err := curve.NewPublicKey(ua)
	if err != nil {
		return nil, err
	}
	if asKey == nil {
		if asKey, err = curve.GenerateKey(rand.Reader); err != nil {
			return nil, err
		}
	}
	if salt == nil {
		salt = make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return nil, err
		}
	}
	shared, err := asKey.ECDH(uaPub)
	if err != nil {
		return nil, err
	}
	asPub := asKey.PublicKey().Bytes()
	keyInfo := append(append([]byte("WebPush: info\x00"), ua...), asPub...)
	ikm := hkdf(auth, shared, keyInfo, 32)
	cek := hkdf(salt, ikm, []byte("Content-Encoding: aes128gcm\x00"), 16)
	nonce := hkdf(salt, ikm, []byte("Content-Encoding: nonce\x00"), 12)
	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	if len(body) > 3800 {
		return nil, errors.New("push message too long")
	}
	plain := append(append([]byte{}, body...), 2) // last (only) record
	out := make([]byte, 0, 21+len(asPub)+len(plain)+16)
	out = append(out, salt...)
	rs := make([]byte, 4)
	binary.BigEndian.PutUint32(rs, 4096)
	out = append(out, rs...)
	out = append(out, byte(len(asPub)))
	out = append(out, asPub...)
	return gcm.Seal(out, nonce, plain, nil), nil
}

// --- RFC 8292 (VAPID) -------------------------------------------------------------

func vapidJWT(key *ecdsa.PrivateKey, aud string, exp time.Time) (string, error) {
	h := b64u.EncodeToString([]byte(`{"typ":"JWT","alg":"ES256"}`))
	c, _ := json.Marshal(map[string]any{"aud": aud, "exp": exp.Unix(), "sub": "https://github.com/dtheofilopoulos/nordvpn-transmission"})
	unsigned := h + "." + b64u.EncodeToString(c)
	sum := sha256.Sum256([]byte(unsigned))
	r, s, err := ecdsa.Sign(rand.Reader, key, sum[:])
	if err != nil {
		return "", err
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return unsigned + "." + b64u.EncodeToString(sig), nil
}
