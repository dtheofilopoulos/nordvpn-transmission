package main

// With Transmissionist installed, device notifications (Web Push) come from
// it: this helper hands its messages over (VPN, RSS, cleanup and so on) and
// Transmissionist sends them, with finished downloads it notices itself. The
// first time, the devices signed up here move over with their key, so they
// keep working. Without Transmissionist, this helper sends them as before.

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var tmPkgDir = "/var/packages/Transmissionist"

var tmClient = &http.Client{Timeout: 25 * time.Second}

// tmAddr: Transmissionist's local address and its key, if it's installed and
// running (it writes the key at start).
func tmAddr() (string, string, bool) {
	key := strings.TrimSpace(string(readPlain(filepath.Join(tmPkgDir, "var", "notify.key"), 256)))
	if !hexKey.MatchString(key) {
		return "", "", false
	}
	port := 9092
	if b := readPlain(filepath.Join(tmPkgDir, "target", "ui", "port.txt"), 16); b != nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil && n >= 1024 && n < 65536 {
			port = n
		}
	}
	return fmt.Sprintf("http://127.0.0.1:%d", port), key, true
}

func tmPost(path string, v any) (map[string]any, error) {
	base, key, ok := tmAddr()
	if !ok {
		return nil, errNoTM
	}
	b, _ := json.Marshal(v)
	req, _ := http.NewRequest("POST", base+path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Tm-Key", key)
	resp, err := tmClient.Do(req)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return nil, fmt.Errorf("Transmissionist didn't answer in time")
		}
		return nil, errNoTM
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&out)
	if resp.StatusCode == 404 || resp.StatusCode == 403 {
		return nil, errNoTM // an older Transmissionist, or a key from before a restart
	}
	if resp.StatusCode != 200 {
		msg, _ := out["error"].(string)
		return out, fmt.Errorf("Transmissionist: %s", firstOf(msg, resp.Status))
	}
	return out, nil
}

var errNoTM = errors.New("Transmissionist isn't there")

var tmRefuseRoot = true // tests write these files as root

var hexKey = regexp.MustCompile(`^[0-9a-f]{48}$`)

// readPlain reads a small file the Transmissionist package owns: a plain
// file only (not a link to something else), never owned by root.
func readPlain(path string, max int64) []byte {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > max {
		return nil
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st.Uid == 0 && tmRefuseRoot {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	return b
}

var handOver struct {
	sync.Mutex
	done bool
}

// tmHandOverDevices moves the devices signed up here to Transmissionist,
// once. It only takes them while it has none of its own (or has these
// already, with the same key). They stay here, marked as moved, to be reached
// from here while Transmissionist isn't running.
func tmHandOverDevices() {
	handOver.Lock()
	defer handOver.Unlock()
	if handOver.done {
		return
	}
	push.mu.Lock()
	push.load()
	key := push.key
	var subs []PushSub
	for _, x := range push.subs {
		if !x.Moved {
			subs = append(subs, x)
		}
	}
	push.mu.Unlock()
	if key == nil || len(subs) == 0 {
		return // nothing to move (yet)
	}
	d := make([]byte, 32)
	key.D.FillBytes(d)
	out, err := tmPost("/transmissionist/hook/push-import", map[string]any{"d": b64u.EncodeToString(d), "subs": subs})
	if err != nil {
		return // try again next time
	}
	// Asked again only after a restart: if it didn't take them (it has
	// devices of its own), these stay with this helper.
	handOver.done = true
	if took, _ := out["took"].(bool); took {
		eps := make([]string, 0, len(subs))
		for _, s := range subs {
			eps = append(eps, s.Endpoint)
		}
		push.MarkMoved(eps)
		log.Printf("notifications: %d device(s) moved to Transmissionist", len(subs))
	}
}

// tmNotify hands a message to Transmissionist. errNoTM: send it here.
func tmNotify(m PushMsg, urgent bool) error {
	tmHandOverDevices()
	_, err := tmPost("/transmissionist/hook/notify", map[string]any{"title": m.Title, "body": m.Body, "tag": m.Tag, "urgent": urgent})
	return err
}

var tmDownWarned struct {
	sync.Mutex
	on bool
}

// tmDown logs once when moved devices are reached from here instead.
func tmDown(down bool) {
	tmDownWarned.Lock()
	defer tmDownWarned.Unlock()
	if down && !tmDownWarned.on {
		log.Printf("notifications: Transmissionist doesn't answer; its devices get them from here meanwhile")
	} else if !down && tmDownWarned.on {
		log.Printf("notifications: Transmissionist answers again")
	}
	tmDownWarned.on = down
}

// tmDevices: how many devices Transmissionist sends to, -1 without it.
func tmDevices() int {
	out, err := tmPost("/transmissionist/hook/hello", map[string]any{})
	if err != nil {
		return -1
	}
	n, _ := out["devices"].(float64)
	return int(n)
}

var tmSeen struct {
	sync.Mutex
	n       int
	at      time.Time
	running bool
}

// tmDevicesCached: tmDevices from the last minute, refreshed in the background
// (the status is asked for often).
func tmDevicesCached() int {
	tmSeen.Lock()
	defer tmSeen.Unlock()
	if tmSeen.at.IsZero() {
		tmSeen.n = -1
	}
	if time.Since(tmSeen.at) > time.Minute && !tmSeen.running {
		tmSeen.running = true
		go func() {
			n := tmDevices()
			tmSeen.Lock()
			tmSeen.n, tmSeen.at, tmSeen.running = n, time.Now(), false
			tmSeen.Unlock()
		}()
	}
	return tmSeen.n
}
