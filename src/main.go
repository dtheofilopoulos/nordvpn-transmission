// nordvpnd: routes Transmission (and only Transmission) through NordVPN on a
// Synology NAS, using NordLynx (WireGuard) and a NordVPN access token.
//
// How it works:
//   - A userspace WireGuard device ("nordlynx") holds the address 10.5.0.2.
//   - A routing rule sends every packet *from* 10.5.0.2 to its own table, whose
//     default route is the tunnel, with a blackhole behind it. If the tunnel is
//     down, those packets are dropped instead of leaking out of the LAN port.
//   - Transmission is bound to 10.5.0.2 (bind-address-ipv4), so its peers,
//     trackers, DHT and uTP all use the tunnel. Everything else on the NAS,
//     including the web interface, keeps using the normal connection.
//
// DSM 7 packages can't run as root, so the package only records whether it is
// started or stopped. This program runs as root (started by the package's boot
// service, see scripts/root-helper.sh) and does the privileged work.
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime/debug"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.zx2c4.com/wireguard/conn"
	"golang.zx2c4.com/wireguard/device"
	"golang.zx2c4.com/wireguard/tun"
)

var version = "dev"

const (
	pkgName   = "NordVPNTransmission"
	pkgDir    = "/var/packages/" + pkgName
	logPath   = "/var/log/nordvpnd.log"
	lockPath  = "/run/nordvpnd.pid"
	ifName    = "nordlynx"
	tunAddr   = "10.5.0.2"
	tableID   = "51820"
	rulePrio  = "100" // ahead of other VPNs and DSM's own routing rules
	mtu       = 1420
	loopEvery = 5 * time.Second
	fullEvery = time.Minute
)

var (
	// root-only state (Transmission backup, key); survives uninstall
	rootDir    = envOr("NORDVPND_ROOTDIR", "/usr/local/etc/nordvpnd")
	apiBase    = envOr("NORDVPND_API", "https://api.nordvpn.com/v1")
	varDir     = envOr("NORDVPND_VARDIR", pkgDir+"/var")
	backupPath = envOr("NORDVPND_ROOTDIR", "/usr/local/etc/nordvpnd") + "/transmission-backup.json"
	keyPath    = envOr("NORDVPND_ROOTDIR", "/usr/local/etc/nordvpnd") + "/nordlynx.key"
)

func envOr(k, d string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return d
}

// ---------------------------------------------------------------------------
// Configuration and status

type Config struct {
	Token   string `json:"token"`
	Country string `json:"country"`          // ISO code such as "GR", empty = fastest
	Server  string `json:"server,omitempty"` // a chosen server (hostname), tried first
	// Optional overrides when Transmission can't be found automatically.
	SettingsPath string `json:"transmission_settings,omitempty"`
	// Port of the small control service the Transmissionic web UI talks to.
	APIPort int `json:"api_port,omitempty"`
	// Notifications (default on), and where to email them (such as Pushover).
	NotifyDSM       *bool `json:"notify_dsm,omitempty"`
	NotifyVPN       *bool `json:"notify_vpn,omitempty"`
	NotifyDownloads *bool `json:"notify_downloads,omitempty"`
	MailConfig
}

const defaultAPIPort = 9095

type TrStatus struct {
	Found  bool   `json:"found"`
	Kind   string `json:"kind,omitempty"`
	Name   string `json:"name,omitempty"`
	Bound  bool   `json:"bound"`
	Notice string `json:"notice,omitempty"`
}

type Status struct {
	Enabled    bool   `json:"enabled"`
	Country    string `json:"country"`
	KillSwitch bool   `json:"kill_switch"`
	APIPort    int    `json:"api_port,omitempty"`
	Account    string `json:"account,omitempty"`
	Connected  bool   `json:"connected"`
	// Secure: connected AND Transmission's own sockets are all on the tunnel.
	// This is what "Protected" means in the settings window and the web UI.
	Secure       bool   `json:"secure"`
	Server       string `json:"server,omitempty"`
	ServerCity   string `json:"server_city,omitempty"`
	ServerPinned string `json:"server_pinned,omitempty"` // chosen from the latency test
	HandshakeAgo int64  `json:"last_handshake_seconds,omitempty"`
	// This connection: since when, and what has gone through it.
	ConnectedSince *time.Time `json:"connected_since,omitempty"`
	RxBytes        int64      `json:"rx_bytes,omitempty"`
	TxBytes        int64      `json:"tx_bytes,omitempty"`
	// The server's country (two letters, from its name such as gr110).
	ServerCountry string `json:"server_country,omitempty"`
	// Everything Transmission's user sends (DNS included) goes through the
	// tunnel: "on", or why not.
	UserRoute string `json:"user_route,omitempty"`
	// Notification settings, for the settings window (not in vpn.json).
	Notify *NotifyStatus `json:"notify,omitempty"`
	// Package Center source as seen from the NAS.
	Source       string   `json:"source,omitempty"`
	ExitIP       string   `json:"exit_ip,omitempty"`
	Protected    *bool    `json:"protected,omitempty"`
	Transmission TrStatus `json:"transmission"`
	Error        string   `json:"error,omitempty"`
	Version      string   `json:"version"`
	// What this helper offers beyond on/off and countries, for the web UI.
	Features []string `json:"features,omitempty"`
	// Seconds between rewrites of an unchanged status file.
	Heartbeat int       `json:"heartbeat,omitempty"`
	Updated   time.Time `json:"updated"`
}

func loadConfig() (Config, error) {
	var c Config
	b, err := os.ReadFile(filepath.Join(varDir, "config.json"))
	if err != nil {
		return c, err
	}
	err = json.Unmarshal(b, &c)
	c.Token = strings.TrimSpace(c.Token)
	c.Country = strings.ToUpper(strings.TrimSpace(c.Country))
	return c, err
}

func wantedOn() bool {
	b, err := os.ReadFile(filepath.Join(varDir, "state"))
	return err == nil && strings.TrimSpace(string(b)) == "on"
}

func packageInstalled() bool {
	_, err := os.Stat(pkgDir + "/INFO")
	return err == nil || os.Getenv("NORDVPND_VARDIR") != ""
}

var lastStatus struct {
	body []byte
	at   time.Time
}

// heartbeat is how often the status files are rewritten when nothing in them
// changed; readers use it to tell whether the helper is still running. Half
// an hour lets the NAS's disks sleep (they stay awake while files on the
// volume keep being written).
const heartbeat = 30 * time.Minute

// writeStatus saves the status when something changed, and once per
// heartbeat otherwise.
func writeStatus(s *Status) {
	s.Version = version
	s.Features = []string{"rss", "history", "notify", "webui-update", "automation", "search", "usage", "shortcuts", "push", "arr", "logs", "backup", "orphans", "create-torrent", "latency", "dead", "stalled", "tracker-rules", "cross-seed", "dns-filter", "leak-test", "disk-guard", "undo-removed", "health", "stop-log"}
	s.Heartbeat = int(heartbeat / time.Second)
	s.Updated = time.Now().UTC()
	cmp := *s
	cmp.Updated = time.Time{}
	cmp.HandshakeAgo = 0
	cmp.RxBytes, cmp.TxBytes = 0, 0 // counters alone don't need a write
	body, _ := json.Marshal(cmp)
	if bytes.Equal(body, lastStatus.body) && time.Since(lastStatus.at) < heartbeat {
		return
	}
	lastStatus.body, lastStatus.at = body, time.Now()
	b, _ := json.MarshalIndent(s, "", "  ")
	for _, dir := range []string{rootDir, varDir} {
		if _, err := os.Stat(dir); err == nil {
			writeFileAtomic(filepath.Join(dir, "status.json"), b, 0644, -1, -1)
		}
	}
}

// keep runs a background job for the life of the helper: an unexpected
// fault in one of them is logged and the job starts again, so it can never
// take the VPN down with it.
func keep(name string, job func()) {
	for {
		func() {
			defer func() {
				if r := recover(); r != nil {
					log.Printf("%s stopped unexpectedly (%v); starting it again\n%s", name, r, debug.Stack())
				}
			}()
			job()
		}()
		time.Sleep(30 * time.Second)
	}
}

// writeFileAtomic replaces a file in one step. The temporary file gets a
// random name and is created exclusively, and owner and mode are set on the
// open file: nothing planted in a folder another user can write to (a link
// named like the temporary file) can redirect what root writes.
func writeFileAtomic(path string, data []byte, mode os.FileMode, uid, gid int) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(data)
	if err == nil && uid >= 0 {
		_ = f.Chown(uid, gid)
	}
	if err == nil {
		_ = f.Chmod(mode) // some shared folders (exFAT, NTFS, network) have no modes
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Rename(tmp, path)
	}
	if err != nil {
		_ = os.Remove(tmp)
	}
	return err
}

// ---------------------------------------------------------------------------
// Shell helpers

// sysPath is where DSM keeps its tools. systemd starts the helper with a
// short PATH that lacks /usr/syno/bin, so commands are looked up here.
const sysPath = "/usr/syno/bin:/usr/syno/sbin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"

// which finds a command in sysPath (or returns the name unchanged). Answers
// are kept for 10 minutes: a tool installed meanwhile is found after that.
func which(name string) string {
	if strings.Contains(name, "/") {
		return name
	}
	whichMu.Lock()
	defer whichMu.Unlock()
	if c, ok := whichCache[name]; ok && time.Since(c.at) < 10*time.Minute {
		return c.path
	}
	found := name
	for _, dir := range filepath.SplitList(sysPath) {
		p := filepath.Join(dir, name)
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() && fi.Mode()&0111 != 0 {
			found = p
			break
		}
	}
	whichCache[name] = whichHit{found, time.Now()}
	return found
}

type whichHit struct {
	path string
	at   time.Time
}

var (
	whichMu    sync.Mutex
	whichCache = map[string]whichHit{}
)

func run(name string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, which(name), args...)
	cmd.Env = append(os.Environ(), "PATH="+sysPath)
	out, err := cmd.CombinedOutput()
	s := strings.TrimSpace(string(out))
	if err != nil {
		return s, fmt.Errorf("%s %s: %v: %s", name, strings.Join(args, " "), err, s)
	}
	return s, nil
}

func ip(args ...string) (string, error) { return run(ipBin(), args...) }

func ipBin() string {
	for _, p := range []string{"/sbin/ip", "/usr/sbin/ip", "/bin/ip", "/usr/bin/ip"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "ip"
}

// ---------------------------------------------------------------------------
// NordVPN API

var api = &http.Client{Timeout: 20 * time.Second}

func apiGet(path string, token string, out any) error {
	req, _ := http.NewRequest("GET", apiBase+path, nil)
	if token != "" {
		req.SetBasicAuth("token", token)
	}
	req.Header.Set("User-Agent", "nordvpnd/"+version)
	resp, err := api.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode == 401 || resp.StatusCode == 403 {
		return errors.New("NordVPN rejected the access token. Create a new one in your Nord Account (NordVPN → Manual setup → Access token) and paste it in the settings panel")
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("NordVPN's service isn't answering properly right now (error %d). This is tried again on its own; there is nothing to do", resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}

var keyMu sync.Mutex

// forgetKey drops the stored NordLynx key, for example after a new token.
func forgetKey() {
	keyMu.Lock()
	defer keyMu.Unlock()
	_ = os.Remove(keyPath)
	_ = os.Remove(keyPath + ".token")
	keyFail.n, keyFail.tag, keyFail.until = 0, "", time.Time{} // a token saved again is tried at once
}

// keyFail: the last failed key request (guarded by keyMu).
var keyFail struct {
	n     int
	tag   string
	err   error
	until time.Time
}

// privateKey returns the account's NordLynx key, fetched once and stored.
// The key file remembers which token it came from, so a token change can't
// be undone by a fetch that was already under way with the old one.
func privateKey(token string) (string, error) {
	keyMu.Lock()
	defer keyMu.Unlock()
	tokTag := tokenTag(token)
	if b, err := os.ReadFile(keyPath); err == nil && len(bytes.TrimSpace(b)) > 0 {
		if t, err := os.ReadFile(keyPath + ".token"); err != nil || strings.TrimSpace(string(t)) == tokTag {
			if err != nil {
				_ = writeFileAtomic(keyPath+".token", []byte(tokTag+"\n"), 0600, 0, 0)
			}
			return string(bytes.TrimSpace(b)), nil
		}
	}
	// After a refusal or an outage NordVPN is asked again less and less
	// often (10 s up to 5 min), not on every round. A new token asks at once.
	if keyFail.tag == tokTag && time.Now().Before(keyFail.until) {
		return "", keyFail.err
	}
	var cred struct {
		Key string `json:"nordlynx_private_key"`
	}
	err := apiGet("/users/services/credentials", token, &cred)
	if err == nil && cred.Key == "" {
		err = errors.New("NordVPN didn't return a NordLynx key for this account")
	}
	if err != nil {
		if keyFail.tag != tokTag {
			keyFail.n = 0
		}
		keyFail.n++
		keyFail.tag, keyFail.err, keyFail.until = tokTag, err, time.Now().Add(backoff(keyFail.n))
		return "", err
	}
	keyFail.n, keyFail.tag = 0, ""
	_ = os.MkdirAll(rootDir, 0700)
	_ = writeFileAtomic(keyPath, []byte(cred.Key+"\n"), 0600, 0, 0)
	_ = writeFileAtomic(keyPath+".token", []byte(tokTag+"\n"), 0600, 0, 0)
	return cred.Key, nil
}

// tokenTag identifies a token without storing it.
func tokenTag(token string) string {
	h := sha256.Sum256([]byte(token))
	return hex.EncodeToString(h[:8])
}

type Server struct {
	Hostname string
	City     string
	IP       string
	PubKey   string
	Load     int
	ping     time.Duration // measured response time, 0 if not measured
}

// countryIDs: NordVPN's country list (large), kept for a day rather than
// downloaded at every connection.
var countryIDs struct {
	sync.Mutex
	list []struct {
		ID   int    `json:"id"`
		Code string `json:"code"`
		Name string `json:"name"`
	}
	at time.Time
}

func countryID(code string) (int, error) {
	countryIDs.Lock()
	defer countryIDs.Unlock()
	if countryIDs.list == nil || time.Since(countryIDs.at) > 24*time.Hour {
		var list = countryIDs.list[:0:0]
		if err := apiGet("/servers/countries", "", &list); err != nil {
			if countryIDs.list == nil {
				return 0, err
			}
		} else {
			countryIDs.list, countryIDs.at = list, time.Now()
		}
	}
	for _, c := range countryIDs.list {
		if strings.EqualFold(c.Code, code) || strings.EqualFold(c.Name, code) {
			return c.ID, nil
		}
	}
	return 0, fmt.Errorf("unknown country %q (use a two-letter code such as NL or CH)", code)
}

// servers returns P2P servers that support NordLynx, best first.
// servers: NordVPN's recommended servers, or, when its service can't be
// reached (an outage there, or no name lookups while the tunnel is down),
// the last list it gave for this location. Reconnecting never depends on
// that service being up.
func servers(country string) ([]Server, error) {
	tag := "any"
	if country != "" && ccRe.MatchString(strings.ToUpper(country)) {
		tag = strings.ToLower(country)
	}
	cache := filepath.Join(rootDir, "servers-"+tag+".json")
	list, err := serversLive(country)
	if err == nil {
		if b, e := json.Marshal(list); e == nil {
			_ = os.MkdirAll(rootDir, 0700)
			_ = writeFileAtomic(cache, b, 0600, 0, 0)
		}
		return list, nil
	}
	var old []Server
	if fi, e := os.Stat(cache); e == nil && time.Since(fi.ModTime()) < 30*24*time.Hour {
		if b, e := os.ReadFile(cache); e == nil && json.Unmarshal(b, &old) == nil && len(old) > 0 {
			log.Printf("NordVPN's server list can't be fetched (%v); using the last one", err)
			return old, nil
		}
	}
	return nil, err
}

func serversLive(country string) ([]Server, error) {
	q := url.Values{}
	q.Set("filters[servers_technologies][identifier]", "wireguard_udp")
	q.Set("filters[servers_groups][identifier]", "legacy_p2p")
	q.Set("limit", "10")
	if country != "" {
		id, err := countryID(country)
		if err != nil {
			return nil, err
		}
		q.Set("filters[country_id]", strconv.Itoa(id))
	}
	var raw []struct {
		Hostname  string `json:"hostname"`
		Station   string `json:"station"`
		Load      int    `json:"load"`
		Locations []struct {
			Country struct {
				Name string `json:"name"`
				City struct {
					Name string `json:"name"`
				} `json:"city"`
			} `json:"country"`
		} `json:"locations"`
		Technologies []struct {
			Identifier string `json:"identifier"`
			Metadata   []struct {
				Name  string `json:"name"`
				Value string `json:"value"`
			} `json:"metadata"`
		} `json:"technologies"`
	}
	if err := apiGet("/servers/recommendations?"+q.Encode(), "", &raw); err != nil {
		return nil, err
	}
	var out []Server
	for _, r := range raw {
		s := Server{Hostname: r.Hostname, IP: r.Station, Load: r.Load}
		if len(r.Locations) > 0 {
			l := r.Locations[0].Country
			s.City = strings.TrimSpace(l.City.Name + ", " + l.Name)
		}
		for _, t := range r.Technologies {
			if t.Identifier != "wireguard_udp" {
				continue
			}
			for _, m := range t.Metadata {
				if m.Name == "public_key" {
					s.PubKey = m.Value
				}
			}
		}
		if s.PubKey != "" && net.ParseIP(s.IP) != nil {
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, errors.New("NordVPN returned no P2P NordLynx servers for this location")
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Tunnel

type Tunnel struct {
	dev     *device.Device
	key     string
	server  *Server
	since   time.Time
	bad     map[string]time.Time
	checked time.Time
}

func b64hex(k string) (string, error) {
	b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(k))
	if err != nil || len(b) != 32 {
		return "", errors.New("invalid WireGuard key")
	}
	return hex.EncodeToString(b), nil
}

func ensureTunDevice() error {
	if _, err := os.Stat("/dev/net/tun"); err == nil {
		return nil
	}
	_, _ = run("modprobe", "tun")
	if _, err := os.Stat("/lib/modules/tun.ko"); err == nil {
		_, _ = run("insmod", "/lib/modules/tun.ko")
	}
	_ = os.MkdirAll("/dev/net", 0755)
	if _, err := os.Stat("/dev/net/tun"); err != nil {
		if err := syscall.Mknod("/dev/net/tun", syscall.S_IFCHR|0666, 10<<8|200); err != nil {
			return fmt.Errorf("no TUN device: %v", err)
		}
	}
	return nil
}

// up creates the device, the address and the routing that keeps
// Transmission's traffic inside the tunnel (or nowhere).
func (t *Tunnel) up(key string, full bool) error {
	// Between full checks: the device is there with its key, up and holding
	// its address (checked in-process, no commands run).
	if t.dev != nil && key == t.key && !full && linkReady() {
		return nil
	}
	if t.dev == nil {
		if err := ensureTunDevice(); err != nil {
			return err
		}
		td, err := tun.CreateTUN(ifName, mtu)
		if err != nil {
			return fmt.Errorf("create %s: %v", ifName, err)
		}
		logger := device.NewLogger(device.LogLevelError, "wireguard: ")
		dev := device.NewDevice(td, conn.NewDefaultBind(), logger)
		hk, err := b64hex(key)
		if err != nil {
			dev.Close()
			return err
		}
		if err := dev.IpcSet("private_key=" + hk + "\n"); err != nil {
			dev.Close()
			return err
		}
		if err := dev.Up(); err != nil {
			dev.Close()
			return err
		}
		t.dev, t.key = dev, key
		t.server = nil
	} else if key != t.key {
		// A new access token (account): use its key from now on.
		hk, err := b64hex(key)
		if err != nil {
			return err
		}
		if err := t.dev.IpcSet("private_key=" + hk + "\n"); err != nil {
			return err
		}
		t.key = key
		t.server = nil
		log.Printf("using the new account's NordLynx key")
	}
	return routing()
}

// linkReady: the tunnel interface is up and has the tunnel address.
func linkReady() bool {
	ifc, err := net.InterfaceByName(ifName)
	if err != nil || ifc.Flags&net.FlagUp == 0 {
		return false
	}
	addrs, _ := ifc.Addrs()
	for _, a := range addrs {
		if strings.HasPrefix(a.String(), tunAddr+"/") {
			return true
		}
	}
	return false
}

func routing() error {
	// The kill switch goes first: once the address exists, Transmission can
	// send from it, and those packets must already have nowhere else to go.
	if err := killSwitch(); err != nil {
		return err
	}
	steps := [][]string{
		{"addr", "replace", tunAddr + "/32", "dev", ifName},
		{"link", "set", ifName, "mtu", strconv.Itoa(mtu), "up"},
		{"route", "replace", "default", "dev", ifName, "metric", "10", "table", tableID},
		{"route", "replace", "blackhole", "default", "metric", "1000", "table", tableID},
	}
	for _, s := range steps {
		if _, err := ip(s...); err != nil {
			return err
		}
	}
	_ = os.WriteFile("/proc/sys/net/ipv4/conf/"+ifName+"/rp_filter", []byte("2"), 0644)
	return nil
}

// killSwitch makes sure traffic from the tunnel address can only leave
// through the tunnel. It stays in place even when this program stops:
//   - a routing rule sends everything from 10.5.0.2 to its own table, whose
//     last resort is a blackhole route;
//   - a firewall rule drops anything from 10.5.0.2 that tries to leave by
//     another interface, in case some other rule (another VPN, a multi-gateway
//     setup) takes precedence over the routing rule.
var ruleLineRe = regexp.MustCompile(`(?m)^(\d+):\s+from ` + regexp.QuoteMeta(tunAddr) + ` lookup ` + tableID)

var (
	dockerIDRe = regexp.MustCompile(`[0-9a-f]{64}`)
	packageRe  = regexp.MustCompile(`/(?:@appstore|var/packages)/([^/]+)/`)
	systemdRe  = regexp.MustCompile(`(?m)/system\.slice/([^/\s]+\.service)\s*$`)
)

func killSwitch() error {
	out, err := ip("rule", "show")
	if err != nil {
		return err
	}
	have := false
	for _, m := range ruleLineRe.FindAllStringSubmatch(out, -1) {
		if m[1] == rulePrio {
			have = true
		} else {
			// A rule from an older version, at another priority.
			_, _ = ip("rule", "del", "priority", m[1], "from", tunAddr, "lookup", tableID)
		}
	}
	if !have {
		if _, err := ip("rule", "add", "from", tunAddr, "lookup", tableID, "priority", rulePrio); err != nil {
			return err
		}
	}
	if _, err := ip("route", "replace", "blackhole", "default", "metric", "1000", "table", tableID); err != nil {
		return err
	}
	firewall(true)
	return nil
}

// No "-m comment" labels: DSM's iptables lacks that module. The rules are
// recognised by their exact contents, which only this program uses.
var fwLoop = []string{"OUTPUT", "-s", tunAddr, "-o", "lo", "-j", "ACCEPT"}

var fwRule = []string{"OUTPUT", "-s", tunAddr, "!", "-o", ifName, "-j", "DROP"}

// firewall adds or removes the second layer of the kill switch. Loopback
// traffic is allowed (Transmission talking to itself). Each rule is checked
// on its own, so none is ever added twice.
func firewall(on bool) {
	ipt := which("iptables")
	if ipt == "iptables" {
		return // not available; the routing rule still holds
	}
	has := func(rule []string) bool {
		_, err := run(ipt, append([]string{"-C"}, rule...)...)
		return err == nil
	}
	if on {
		// At the top of OUTPUT, so no earlier ACCEPT rule can skip it; the
		// loopback exception goes above it.
		if !has(fwRule) {
			if _, err := run(ipt, append([]string{"-I", fwRule[0], "1"}, fwRule[1:]...)...); err != nil {
				authLog("firewall layer of the kill switch not added: " + firstLine(err.Error()))
				return
			}
		}
		if !has(fwLoop) {
			_, _ = run(ipt, append([]string{"-I", fwLoop[0], "1"}, fwLoop[1:]...)...)
		}
		return
	}
	for _, rule := range [][]string{fwRule, fwLoop} {
		for i := 0; i < 4 && has(rule); i++ {
			_, _ = run(ipt, append([]string{"-D"}, rule...)...)
		}
	}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(strings.TrimSpace(s), "\n")
	return s
}

func (t *Tunnel) setPeer(s Server) error {
	hk, err := b64hex(s.PubKey)
	if err != nil {
		return err
	}
	cfg := "replace_peers=true\n" +
		"public_key=" + hk + "\n" +
		"endpoint=" + net.JoinHostPort(s.IP, "51820") + "\n" +
		"persistent_keepalive_interval=25\n" +
		"replace_allowed_ips=true\n" +
		"allowed_ip=0.0.0.0/0\n"
	if err := t.dev.IpcSet(cfg); err != nil {
		return err
	}
	t.server = &s
	t.since = time.Now()
	return nil
}

// traffic returns the bytes received and sent through the current server.
func (t *Tunnel) traffic() (rx, tx int64) {
	if t.dev == nil {
		return 0, 0
	}
	out, err := t.dev.IpcGet()
	if err != nil {
		return 0, 0
	}
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "rx_bytes="); ok {
			rx, _ = strconv.ParseInt(v, 10, 64)
		} else if v, ok := strings.CutPrefix(line, "tx_bytes="); ok {
			tx, _ = strconv.ParseInt(v, 10, 64)
		}
	}
	return rx, tx
}

var hostCountry = regexp.MustCompile(`^([a-z]{2})\d`)

// handshakeAge returns seconds since the last handshake, or -1 for never.
func (t *Tunnel) handshakeAge() int64 {
	if t.dev == nil {
		return -1
	}
	out, err := t.dev.IpcGet()
	if err != nil {
		return -1
	}
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "last_handshake_time_sec="); ok {
			sec, _ := strconv.ParseInt(v, 10, 64)
			if sec == 0 {
				return -1
			}
			return time.Now().Unix() - sec
		}
	}
	return -1
}

var errInterrupted = errors.New("interrupted by a new choice")

// connect tries the recommended servers, best first. It gives up early when
// abort reports that the user picked another country or server meanwhile.
func (t *Tunnel) connect(cfg Config, abort func() bool) error {
	key, err := privateKey(cfg.Token)
	if err != nil {
		return err
	}
	if err := t.up(key, true); err != nil {
		return err
	}
	list, err := servers(cfg.Country)
	if err != nil {
		return err
	}
	if t.bad == nil {
		t.bad = map[string]time.Time{}
	}
	sort.SliceStable(list, func(i, j int) bool { return list[i].Load < list[j].Load })
	list = fastestFirst(list)
	// A server chosen from the latency test goes first, while NordVPN still
	// recommends it.
	if cfg.Server != "" {
		for i, s := range list {
			if s.Hostname == cfg.Server {
				list = append([]Server{s}, append(list[:i:i], list[i+1:]...)...)
				break
			}
		}
	}
	// Every recommended server was unreachable recently: try them all again
	// rather than give up (the problem was probably on this side).
	usable := 0
	for _, s := range list {
		if when, ok := t.bad[s.Hostname]; !ok || time.Since(when) >= 15*time.Minute {
			usable++
		}
	}
	if usable == 0 {
		t.bad = map[string]time.Time{}
	}
	for _, s := range list {
		if when, ok := t.bad[s.Hostname]; ok && time.Since(when) < 15*time.Minute {
			continue
		}
		if abort() {
			t.server = nil
			return errInterrupted
		}
		if err := t.setPeer(s); err != nil {
			return err
		}
		for i := 0; i < 8 && !abort(); i++ {
			if t.handshakeAge() >= 0 {
				if s.ping > 0 {
					log.Printf("connected to %s (%s, load %d%%, %d ms)", s.Hostname, s.City, s.Load, s.ping.Milliseconds())
				} else {
					log.Printf("connected to %s (%s, load %d%%)", s.Hostname, s.City, s.Load)
				}
				return nil
			}
			time.Sleep(time.Second)
		}
		log.Printf("no answer from %s, trying another server", s.Hostname)
		t.bad[s.Hostname] = time.Now()
		pruneTimes(t.bad, 15*time.Minute)
	}
	t.server = nil
	return errors.New("couldn't reach any NordVPN server")
}

func (t *Tunnel) down() {
	if t.dev != nil {
		t.dev.Close()
		t.dev = nil
	}
	t.server = nil
	_, _ = ip("route", "flush", "table", tableID)
	for i := 0; i < 4; i++ {
		if _, err := ip("rule", "del", "from", tunAddr, "lookup", tableID); err != nil {
			break
		}
	}
	firewall(false)
}

// probe opens a TCP connection to NordVPN's API through the tunnel: a quick
// sign of life that doesn't wait for WireGuard's two-minute handshake timer.
// A miss only counts when the API answers on the normal connection: if
// NordVPN's API itself is down, the tunnel isn't to blame.
func probe() bool {
	u, err := url.Parse(apiBase)
	if err != nil {
		return true
	}
	port := u.Port()
	if port == "" {
		port = map[string]string{"http": "80"}[u.Scheme]
		if port == "" {
			port = "443"
		}
	}
	addr := net.JoinHostPort(u.Hostname(), port)
	dial := func(local net.Addr) bool {
		d := &net.Dialer{Timeout: 8 * time.Second, LocalAddr: local}
		c, err := d.Dial("tcp4", addr)
		if err != nil {
			return false
		}
		c.Close()
		return true
	}
	if dial(&net.TCPAddr{IP: net.ParseIP(tunAddr)}) {
		return true
	}
	return !dial(nil)
}

// exitCheck asks NordVPN, through the tunnel, which address it sees.
func exitCheck() (string, *bool) {
	d := &net.Dialer{Timeout: 10 * time.Second, LocalAddr: &net.TCPAddr{IP: net.ParseIP(tunAddr)}}
	c := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{DialContext: d.DialContext}}
	resp, err := c.Get(apiBase + "/helpers/ips/insights")
	if err != nil {
		return "", nil
	}
	defer resp.Body.Close()
	var r struct {
		IP        string `json:"ip"`
		Protected *bool  `json:"protected"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r)
	return r.IP, r.Protected
}

// ---------------------------------------------------------------------------
// Transmission

type Transmission struct {
	PID       int
	Kind      string // package, docker, systemd, process
	Name      string // package name or container id
	ConfigDir string // as seen by the daemon
	Settings  string // path we can open while it runs
	HostDir   string // path on the NAS (docker: bind mount source)
	SameNet   bool
}

func readProc(pid int, f string) string {
	b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/%s", pid, f))
	return string(b)
}

// findTransmission, remembered between full checks: while the same process
// (same PID and start time) is running, nothing about it is looked up again.
func (d *daemon) findTransmission(cfg Config, full bool) (*Transmission, error) {
	if c := d.trCache; c != nil && !full && procStart(c.PID) == d.trStart && d.trStart != "" {
		if cfg.SettingsPath == d.trCfgPath {
			return c, nil
		}
	}
	t, err := findTransmission(cfg)
	d.trCache, d.trStart, d.trCfgPath = t, "", cfg.SettingsPath
	if t != nil {
		d.trStart = procStart(t.PID)
		if d.lastPID != 0 && d.lastPID != t.PID {
			d.forceFull = true // a new Transmission: check everything once more
		}
		d.lastPID = t.PID
	}
	return t, err
}

// procStart is a process's start time (field 22 of /proc/PID/stat), which
// tells a reused PID apart from the original process.
func procStart(pid int) string {
	b := readProc(pid, "stat")
	if i := strings.LastIndexByte(b, ')'); i > 0 {
		if f := strings.Fields(b[i+1:]); len(f) > 19 {
			return f[19]
		}
	}
	return ""
}

// findTransmission picks Transmission among the running processes. Any
// user can start a program named transmission-daemon, so the real one goes
// first: the Transmission package (its files only root can change), then a
// container, a system service, and only then anything else.
func findTransmission(cfg Config) (*Transmission, error) {
	var best *Transmission
	rank := func(t *Transmission) int {
		switch {
		case t.Kind == "package" && strings.Contains(strings.ToLower(t.Name), "transmission"):
			return 4
		case t.Kind == "docker":
			return 3
		case t.Kind == "systemd":
			return 2
		case t.Kind == "package":
			return 1
		}
		return 0
	}
	for _, t := range transmissionCandidates(cfg) {
		if best == nil || rank(t) > rank(best) {
			best = t
		}
	}
	if best == nil {
		return nil, errors.New("Transmission isn't running")
	}
	return best, nil
}

func transmissionCandidates(cfg Config) []*Transmission {
	var out []*Transmission
	entries, _ := os.ReadDir("/proc")
	selfNet, _ := os.Readlink("/proc/self/ns/net")
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		if strings.TrimSpace(readProc(pid, "comm")) != "transmission-da" {
			continue
		}
		t := &Transmission{PID: pid}
		args := strings.Split(strings.TrimRight(readProc(pid, "cmdline"), "\x00"), "\x00")
		for i, a := range args {
			if (a == "-g" || a == "--config-dir") && i+1 < len(args) {
				t.ConfigDir = args[i+1]
			} else if v, ok := strings.CutPrefix(a, "--config-dir="); ok {
				t.ConfigDir = v
			}
		}
		env := map[string]string{}
		for _, kv := range strings.Split(readProc(pid, "environ"), "\x00") {
			if k, v, ok := strings.Cut(kv, "="); ok {
				env[k] = v
			}
		}
		if t.ConfigDir == "" {
			t.ConfigDir = env["TRANSMISSION_HOME"]
		}
		if t.ConfigDir == "" && env["HOME"] != "" {
			t.ConfigDir = filepath.Join(env["HOME"], ".config", "transmission-daemon")
		}
		t.Settings = fmt.Sprintf("/proc/%d/root%s/settings.json", pid, t.ConfigDir)
		t.HostDir = t.ConfigDir
		netns, _ := os.Readlink(fmt.Sprintf("/proc/%d/ns/net", pid))
		t.SameNet = netns == selfNet

		cg := readProc(pid, "cgroup")
		if m := dockerIDRe.FindString(cg); m != "" && strings.Contains(cg, "docker") {
			t.Kind, t.Name = "docker", m[:12]
			if src := dockerSource(t.Name, t.ConfigDir); src != "" {
				t.HostDir = src
			}
		} else if exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); exe != "" {
			if m := packageRe.FindStringSubmatch(exe); m != nil {
				t.Kind, t.Name = "package", m[1]
			} else if m := systemdRe.FindStringSubmatch(cg); m != nil {
				t.Kind, t.Name = "systemd", m[1]
			} else {
				t.Kind = "process"
			}
		}
		if cfg.SettingsPath != "" {
			t.Settings = cfg.SettingsPath
			t.HostDir = filepath.Dir(cfg.SettingsPath)
		}
		out = append(out, t)
	}
	return out
}

// rpcPort is Transmission's web interface port, from its settings.
// rpcPort: Transmission's RPC port, read from its settings only when that
// file has changed (this is asked several times every few seconds).
func (t *Transmission) rpcPort() string {
	key := ""
	if fi, err := os.Stat(t.Settings); err == nil {
		key = fmt.Sprintf("%s|%d|%d", t.Settings, fi.Size(), fi.ModTime().UnixNano())
		portCache.Lock()
		if portCache.key == key {
			p := portCache.port
			portCache.Unlock()
			return p
		}
		portCache.Unlock()
	}
	p := "9091"
	if st, err := readSettings(t.Settings); err == nil {
		if v := str(st.m["rpc-port"]); v != "" {
			p = v
		}
	}
	if key != "" {
		portCache.Lock()
		portCache.key, portCache.port = key, p
		portCache.Unlock()
	}
	return p
}

var portCache struct {
	sync.Mutex
	key, port string
}

func dockerBin() string { return which("docker") }

func dockerSource(id, dest string) string {
	out, err := run(dockerBin(), "inspect", "-f", `{{range .Mounts}}{{.Destination}}|{{.Source}}{{"\n"}}{{end}}`, id)
	if err != nil {
		return ""
	}
	best, src := "", ""
	for _, line := range strings.Split(out, "\n") {
		d, s, ok := strings.Cut(strings.TrimSpace(line), "|")
		if !ok {
			continue
		}
		if (dest == d || strings.HasPrefix(dest, strings.TrimSuffix(d, "/")+"/")) && len(d) > len(best) {
			best, src = d, s+strings.TrimPrefix(dest, d)
		}
	}
	return src
}

// boundToTunnel reports whether Transmission's own peer sockets are all on
// 10.5.0.2: its TCP listener, and every UDP socket (uTP, DHT, UDP trackers).
// Only sockets that belong to the Transmission process count. Its web
// interface (rpc-port), loopback sockets and Local Peer Discovery (a LAN
// multicast on port 6771, which Transmission always binds to every address)
// are left out.
func boundToTunnel(pid int, rpcPort string) (bool, string) {
	mine := socketInodes(pid)
	if len(mine) == 0 {
		return false, ""
	}
	tunListen := false
	for _, f := range []string{"tcp", "tcp6", "udp", "udp6"} {
		for _, sk := range readSockets(fmt.Sprintf("/proc/%d/net/%s", pid, f)) {
			if !mine[sk.inode] || sk.loopback || sk.connected {
				continue // connected UDP sockets are lookups, not peer sockets
			}
			isTCP := strings.HasPrefix(f, "tcp")
			if isTCP && sk.state != "0A" { // only listeners say where it binds
				continue
			}
			if isTCP && strconv.Itoa(sk.port) == rpcPort {
				continue
			}
			if !isTCP && sk.port == 6771 {
				continue
			}
			if sk.addr == tunAddr {
				if isTCP {
					tunListen = true
				}
				continue
			}
			return false, fmt.Sprintf("%s port %d is on %s", strings.ToUpper(f[:3]), sk.port, sk.addr)
		}
	}
	if !tunListen {
		return false, "no peer listener on the VPN address"
	}
	return true, ""
}

func socketInodes(pid int) map[string]bool {
	out := map[string]bool{}
	dir := fmt.Sprintf("/proc/%d/fd", pid)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return out
	}
	for _, e := range ents {
		l, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err == nil && strings.HasPrefix(l, "socket:[") {
			out[strings.TrimSuffix(strings.TrimPrefix(l, "socket:["), "]")] = true
		}
	}
	return out
}

type sock struct {
	addr      string
	port      int
	state     string
	inode     string
	loopback  bool
	connected bool // has a remote address (UDP: a lookup socket)
}

func readSockets(path string) []sock {
	fh, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer fh.Close()
	var out []sock
	sc := bufio.NewScanner(fh)
	sc.Scan() // header
	for sc.Scan() {
		f := strings.Fields(sc.Text())
		if len(f) < 10 {
			continue
		}
		hexAddr, hexPort, ok := strings.Cut(f[1], ":")
		if !ok {
			continue
		}
		port, _ := strconv.ParseUint(hexPort, 16, 16)
		ip := procIP(hexAddr)
		if ip == nil {
			continue
		}
		remAddr, _, _ := strings.Cut(f[2], ":")
		rem := procIP(remAddr)
		out = append(out, sock{addr: ip.String(), port: int(port), state: f[3], inode: f[9], loopback: ip.IsLoopback(),
			connected: rem != nil && !rem.IsUnspecified()})
	}
	return out
}

// procIP decodes an address from /proc/net/{tcp,udp}{,6} (little-endian words).
func procIP(h string) net.IP {
	b, err := hex.DecodeString(h)
	if err != nil || (len(b) != 4 && len(b) != 16) {
		return nil
	}
	ip := make(net.IP, len(b))
	for i := 0; i < len(b); i += 4 {
		ip[i], ip[i+1], ip[i+2], ip[i+3] = b[i+3], b[i+2], b[i+1], b[i]
	}
	if v4 := ip.To4(); v4 != nil && len(b) == 16 && !ip.Equal(net.IPv6loopback) {
		return v4 // ::ffff:a.b.c.d
	}
	return ip
}

type Settings struct {
	m    map[string]any
	uid  int
	gid  int
	mode os.FileMode
}

func readSettings(path string) (*Settings, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	s := &Settings{uid: -1, gid: -1, mode: 0600}
	if err := dec.Decode(&s.m); err != nil {
		return nil, fmt.Errorf("%s: %v", path, err)
	}
	if fi, err := os.Stat(path); err == nil {
		s.mode = fi.Mode().Perm()
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			s.uid, s.gid = int(st.Uid), int(st.Gid)
		}
	}
	return s, nil
}

func (s *Settings) write(path string) error {
	b, err := json.MarshalIndent(s.m, "", "    ")
	if err != nil {
		return err
	}
	return writeFileAtomic(path, append(b, '\n'), s.mode, s.uid, s.gid)
}

func str(v any) string {
	if v == nil {
		return ""
	}
	return fmt.Sprint(v)
}

// Settings the helper changes while the VPN is on, and puts back afterwards.
var managed = []string{"bind-address-ipv4", "bind-address-ipv6"}

// Older versions also switched port forwarding off; a backup made by one of
// them still holds the original value, which is put back as well.
var legacyManaged = []string{"port-forwarding-enabled"}

// restart stops Transmission so it saves its settings, lets edit change the
// file, and starts it again.
func (t *Transmission) restart(edit func(path string) error) error {
	hostSettings := filepath.Join(t.HostDir, "settings.json")
	kind := t.Kind
	if !t.canRestart() {
		kind = "process"
	}
	switch kind {
	case "package":
		if _, err := run("synopkg", "stop", t.Name); err != nil {
			return err
		}
		waitGone(t.PID)
		err := edit(hostSettings)
		_, err2 := run("synopkg", "start", t.Name)
		return errors.Join(err, err2)
	case "systemd":
		if _, err := run("systemctl", "stop", t.Name); err != nil {
			return err
		}
		waitGone(t.PID)
		err := edit(hostSettings)
		_, err2 := run("systemctl", "start", t.Name)
		return errors.Join(err, err2)
	case "docker":
		if t.HostDir == t.ConfigDir {
			return errors.New("couldn't find the Transmission container's config folder on the NAS")
		}
		if _, err := run(dockerBin(), "stop", "-t", "30", t.Name); err != nil {
			return err
		}
		err := edit(hostSettings)
		_, err2 := run(dockerBin(), "start", t.Name)
		return errors.Join(err, err2)
	default:
		// Unknown service manager: change the file and ask the daemon to
		// reload it. Settings changed in the web UI since it last started
		// may be lost, so say so.
		if err := edit(t.Settings); err != nil {
			return err
		}
		return syscall.Kill(t.PID, syscall.SIGHUP)
	}
}

// canRestart reports whether Transmission's service manager is reachable from
// here (not, for example, from inside a container).
func (t *Transmission) canRestart() bool {
	switch t.Kind {
	case "package":
		return which("synopkg") != "synopkg"
	case "docker":
		_, err := os.Stat(dockerBin())
		return err == nil
	case "systemd":
		return which("systemctl") != "systemctl"
	}
	return false
}

func waitGone(pid int) {
	for i := 0; i < 60; i++ {
		if _, err := os.Stat(fmt.Sprintf("/proc/%d", pid)); err != nil {
			return
		}
		time.Sleep(500 * time.Millisecond)
	}
}

func bindTransmission(t *Transmission) error {
	cur, err := readSettings(t.Settings)
	if err != nil {
		return err
	}
	if _, err := os.Stat(backupPath); err != nil {
		bk := map[string]any{"_kind": t.Kind, "_name": t.Name, "_settings": filepath.Join(t.HostDir, "settings.json")}
		if str(cur.m["bind-address-ipv4"]) == tunAddr {
			// Already on the tunnel address but the backup is gone (for
			// example the NAS was reset): Transmission's defaults go back.
			bk["bind-address-ipv4"], bk["bind-address-ipv6"] = "0.0.0.0", "::"
		} else {
			for _, k := range managed {
				if v, ok := cur.m[k]; ok {
					bk[k] = v
				}
			}
		}
		b, _ := json.MarshalIndent(bk, "", "  ")
		_ = os.MkdirAll(rootDir, 0700)
		if err := writeFileAtomic(backupPath, b, 0600, 0, 0); err != nil {
			return err
		}
	}
	log.Printf("binding Transmission (%s %s) to the tunnel", t.Kind, t.Name)
	return t.restart(func(path string) error {
		s, err := readSettings(path)
		if err != nil {
			return err
		}
		s.m["bind-address-ipv4"] = tunAddr
		s.m["bind-address-ipv6"] = "::1" // no IPv6 around the tunnel
		// Port forwarding is left as the user set it: through the VPN it
		// simply has no effect.
		return s.write(path)
	})
}

func restoreTransmission(t *Transmission) error {
	b, err := os.ReadFile(backupPath)
	if err != nil {
		return nil // nothing to restore
	}
	var bk map[string]any
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	if err := dec.Decode(&bk); err != nil {
		return err
	}
	edit := func(path string) error {
		s, err := readSettings(path)
		if err != nil {
			return err
		}
		for _, k := range managed {
			if v, ok := bk[k]; ok {
				s.m[k] = v
			} else {
				delete(s.m, k)
			}
		}
		for _, k := range legacyManaged {
			if v, ok := bk[k]; ok {
				s.m[k] = v
			}
		}
		return s.write(path)
	}
	if t == nil {
		// Transmission isn't running: change the file where we last saw it.
		p := str(bk["_settings"])
		if p == "" {
			return errors.New("Transmission isn't running, so its settings can't be restored yet")
		}
		if err := edit(p); err != nil {
			return err
		}
	} else {
		log.Printf("restoring Transmission's own network settings")
		if err := t.restart(edit); err != nil {
			// The file is back to normal even if the restart complained:
			// don't do it all again.
			if cur, rerr := readSettings(filepath.Join(t.HostDir, "settings.json")); rerr == nil && str(cur.m["bind-address-ipv4"]) != tunAddr {
				_ = os.Remove(backupPath)
			}
			return err
		}
	}
	return os.Remove(backupPath)
}

// ---------------------------------------------------------------------------
// Supervisor

type daemon struct {
	mu         sync.Mutex
	snap       Status
	tr         *Transmission
	wake       chan struct{}
	reconnect  atomic.Bool // move to another server
	avoidCur   atomic.Bool // ...and avoid the current one for a while (Switch server)
	lastErr    string
	tun        Tunnel
	status     Status
	failStreak int
	lastTry    time.Time
	lastProbe  time.Time
	probeMiss  int

	// Moving Transmission on and off the tunnel restarts it, so it is done
	// with care: at most a few tries, then a pause, and errors stay visible.
	bindErr   string
	bindTries int
	nextBind  time.Time

	// Full checks (tunnel routing, firewall, rules, process scan) run once a
	// minute, or straight away when something changed or looks wrong; the
	// rounds in between only do cheap in-process checks.
	fullAt    time.Time
	forceFull bool
	ksOK      bool // kill switch found in place at the last full check
	trCache   *Transmission
	trStart   string
	trCfgPath string
	lastPID   int

	ur   userRoute // routing by Transmission's user
	vw   vpnWatch  // VPN lost / back notifications
	done doneWatch // finished downloads
	hist history   // daily connection history

	// While Package Center upgrades the package, its files (settings, state)
	// briefly disappear. The last known values carry the helper through.
	lastCfg   Config
	lastOn    bool
	lastSeen  time.Time
	goneSince time.Time
}

// upgradeGrace is how long the package may be missing before the helper
// treats it as uninstalled. An upgrade takes well under a minute.
const upgradeGrace = 3 * time.Minute

// wanted reads the configuration and on/off state, riding out the moment
// during an upgrade when the package's files aren't there.
func (d *daemon) wanted() (Config, bool, error) {
	cfg, cfgErr := loadConfig()
	_, stErr := os.Stat(filepath.Join(varDir, "state"))
	present := packageInstalled() && cfgErr == nil && stErr == nil
	if present {
		d.lastCfg, d.lastOn, d.lastSeen = cfg, wantedOn(), time.Now()
		d.goneSince = time.Time{}
		return cfg, d.lastOn, nil
	}
	if d.goneSince.IsZero() {
		d.goneSince = time.Now()
	}
	grace := upgradeGrace
	if d.lastOn {
		// The VPN was on: a stuck upgrade or a repair mustn't put
		// Transmission back on the normal connection by itself. (Removing
		// the package switches it off first.)
		grace = 30 * time.Minute
	}
	if !d.lastSeen.IsZero() && time.Since(d.goneSince) < grace {
		return d.lastCfg, d.lastOn, nil
	}
	if cfgErr != nil && !os.IsNotExist(cfgErr) {
		// Damaged settings while the VPN is on: fail closed. The kill switch
		// and Transmission's binding stay until the token is entered again.
		cfgErr = fmt.Errorf("the settings file is damaged (%v). Enter your access token again in the settings window", cfgErr)
		return d.lastCfg, wantedOn(), cfgErr
	}
	if cfgErr == nil && packageInstalled() {
		return cfg, false, nil // installed, never switched on
	}
	return cfg, false, cfgErr
}

// packageGone: uninstalled for longer than an upgrade could explain.
func (d *daemon) packageGone() bool {
	return !packageInstalled() && !d.goneSince.IsZero() && time.Since(d.goneSince) > upgradeGrace
}

func (d *daemon) bindFailed(err error) {
	d.bindTries++
	d.bindErr = err.Error()
	wait := time.Duration(d.bindTries*d.bindTries) * time.Minute // 1, 4, 9 min
	if d.bindTries >= 4 {
		wait = time.Hour
	}
	d.nextBind = time.Now().Add(wait)
	log.Printf("%v (next try in %s)", err, wait.Round(time.Minute))
}

func (d *daemon) bindOK() {
	d.bindTries, d.bindErr, d.nextBind = 0, "", time.Time{}
}

func (d *daemon) step() {
	s := &d.status
	s.Error = ""
	full := d.forceFull || time.Since(d.fullAt) >= fullEvery
	if full {
		d.fullAt, d.forceFull = time.Now(), false
	}
	cfg, on, cfgErr := d.wanted()
	s.Enabled = on
	s.Country = cfg.Country
	s.ServerPinned = cfg.Server
	s.Source = sourceStatus()
	np := prefsOf(cfg)
	s.Notify = &NotifyStatus{DSM: np.DSM, DSMAvailable: which("synodsmnotify") != "synodsmnotify", VPN: np.VPN, Downloads: np.Downloads,
		Devices: push.Count(), TMDevices: tmDevicesCached(),
		MailTo: np.Mail.To, MailHost: np.Mail.Host, MailPort: np.Mail.Port, MailUser: np.Mail.User, MailFrom: np.Mail.From, MailPassword: mailPassword() != ""}
	s.APIPort = apiPort(cfg)
	// Registered first, so that every way out of this round is seen by the
	// "VPN lost" and "VPN back" notifications.
	defer d.vw.update(cfg, s)
	s.Account = ""
	if len(cfg.Token) >= 4 {
		s.Account = "…" + cfg.Token[len(cfg.Token)-4:]
	}
	defer func() {
		if full {
			d.ksOK = ruleExists()
		}
		s.KillSwitch = d.ksOK
	}()
	if d.reconnect.Swap(false) {
		// Only "Switch server" skips the current server; a new country or
		// account doesn't mean anything is wrong with it.
		if d.avoidCur.Swap(false) && d.tun.server != nil {
			if d.tun.bad == nil {
				d.tun.bad = map[string]time.Time{}
			}
			d.tun.bad[d.tun.server.Hostname] = time.Now()
		}
		d.tun.server = nil
		d.lastTry = time.Time{}
		d.failStreak = 0
		d.lastErr = ""
		full = true
	}

	tr, trErr := d.findTransmission(cfg, full)
	d.mu.Lock()
	d.tr = tr
	d.mu.Unlock()
	s.Transmission = TrStatus{}
	if trErr == nil {
		bound, why := boundToTunnel(tr.PID, tr.rpcPort())
		s.Transmission = TrStatus{Found: true, Kind: tr.Kind, Name: tr.Name, Bound: bound}
		if !tr.SameNet {
			s.Transmission.Notice = "Transmission runs in its own network (for example a Docker bridge network), so it can't use the tunnel. Switch its container to the host network."
		} else if on && !bound && !tr.canRestart() {
			s.Transmission.Notice = "Transmission isn't a DSM package, container or system service, so it can't be restarted automatically, and until it restarts some of its traffic (uTP, DHT) still uses your own connection. Restart it once to move all of it onto the VPN."
		} else if on && !bound && why != "" && d.bindTries > 0 {
			s.Transmission.Notice = "Not on the VPN yet: " + why + "."
		}
	}

	if !on {
		d.lastTry = time.Time{}
		if _, err := os.Stat(backupPath); err == nil {
			if time.Now().After(d.nextBind) {
				if err := restoreTransmission(tr); err != nil {
					d.bindFailed(fmt.Errorf("couldn't give Transmission its own network settings back: %v", err))
				} else {
					d.bindOK()
				}
			}
		} else {
			d.bindOK()
		}
		if d.tun.dev != nil || (full && ruleExists()) {
			log.Printf("stopping the tunnel")
			d.tun.down()
		}
		d.ur.apply(-1, true)
		s.UserRoute = ""
		s.Connected, s.Secure, s.Server, s.ServerCity, s.ExitIP, s.Protected, s.HandshakeAgo = false, false, "", "", "", nil, 0
		s.ConnectedSince, s.RxBytes, s.TxBytes, s.ServerCountry = nil, 0, 0, ""
		s.Error = d.bindErr
		if cfgErr != nil && wantedOn() {
			s.Error = cfgErr.Error()
			if os.IsNotExist(cfgErr) {
				s.Error = "No settings found. Reinstall the package and enter your NordVPN access token."
			}
		}
		return
	}

	// 1. Kill switch and tunnel address first, so nothing can leak.
	if cfg.Token == "" || cfgErr != nil {
		_ = killSwitch()
		s.Error = "No NordVPN access token. Enter one in the settings window."
		if cfgErr != nil {
			s.Error = cfgErr.Error()
		}
		s.Connected, s.Secure = false, false
		return
	}
	key, err := privateKey(cfg.Token)
	if err != nil {
		s.Error = err.Error()
		s.Connected, s.Secure = false, false
		_ = killSwitch()
		return
	}
	if err := d.tun.up(key, full); err != nil {
		s.Error = err.Error()
		s.Connected, s.Secure = false, false
		_ = killSwitch()
		return
	}

	// 2. Transmission onto the tunnel address. A package or container is
	// restarted until every peer socket is on the tunnel; a bare process only
	// gets its settings file changed.
	if tr != nil && tr.SameNet {
		cur, _ := readSettings(tr.Settings)
		needsFile := cur != nil && str(cur.m["bind-address-ipv4"]) != tunAddr
		needsRebind := !s.Transmission.Bound && tr.canRestart()
		if (needsFile || needsRebind) && time.Now().After(d.nextBind) {
			if err := bindTransmission(tr); err != nil {
				d.bindFailed(fmt.Errorf("couldn't move Transmission onto the VPN: %v", err))
			} else {
				// Judged on a later round, once it has opened its sockets.
				// Never more than a few restarts, then once an hour.
				d.bindTries++
				d.nextBind = time.Now().Add(time.Duration(d.bindTries) * time.Minute)
				if d.bindTries >= 3 {
					d.nextBind = time.Now().Add(time.Hour)
				}
			}
		}
		if s.Transmission.Bound && !needsFile {
			d.bindOK()
		}
	} else if trErr != nil {
		s.Transmission.Notice = "Transmission isn't running. It will be moved onto the VPN when it starts."
	}

	// 2b. Everything else Transmission's user sends (DNS lookups for
	// trackers above all) through the tunnel as well.
	if tr != nil && tr.SameNet {
		if uid, err := procUID(tr.PID); err == nil {
			d.ur.apply(uid, full)
		}
	}
	s.UserRoute = "on"
	if d.ur.uid < 0 {
		s.UserRoute = d.ur.why
	}

	// 3. A live connection to a P2P server.
	age := d.tun.handshakeAge()
	// A healthy tunnel renews its handshake every two minutes (keepalives
	// keep it busy); three minutes without one means the server is gone.
	stale := d.tun.server == nil || (age < 0 && time.Since(d.tun.since) > 30*time.Second) || age > 180
	// Between handshakes, a probe every 30 seconds notices a dead server
	// within a minute; two misses in a row move to another server.
	if !stale && d.tun.server != nil && age > 20 && time.Since(d.lastProbe) > 30*time.Second {
		d.lastProbe = time.Now()
		if probe() {
			d.probeMiss = 0
		} else if d.probeMiss++; d.probeMiss >= 2 {
			log.Printf("%s stopped answering", d.tun.server.Hostname)
			d.probeMiss = 0
			stale = true
			d.lastTry = time.Time{}
		}
	}
	// Reconnecting is retried at least every minute: after a WAN outage
	// Transmission is back online within a minute of the line.
	if stale && time.Since(d.lastTry) > min(backoff(d.failStreak), time.Minute) {
		d.lastTry = time.Now()
		if d.tun.server != nil {
			if d.tun.bad == nil {
				d.tun.bad = map[string]time.Time{}
			}
			d.tun.bad[d.tun.server.Hostname] = time.Now()
		}
		if err := d.tun.connect(cfg, d.reconnect.Load); errors.Is(err, errInterrupted) {
			d.lastTry = time.Time{} // the new choice is handled straight away
		} else if err != nil {
			d.failStreak++
			d.lastErr = err.Error()
			log.Printf("connect: %v", err)
		} else {
			d.failStreak = 0
			d.lastErr = ""
			d.tun.checked = time.Time{}
			d.forceFull = true // check routing and rules on the next round
		}
		age = d.tun.handshakeAge()
	}
	s.Connected = d.tun.server != nil && age >= 0 && age <= 180
	if !s.Connected {
		s.Error = d.lastErr
	}
	if d.bindErr != "" {
		s.Error = strings.TrimSpace(d.bindErr + ". " + s.Error)
	}
	if d.tun.server != nil {
		s.Server, s.ServerCity = d.tun.server.Hostname, d.tun.server.City
	} else {
		s.Server, s.ServerCity = "", ""
	}
	s.HandshakeAgo = age
	s.Secure = s.Connected && s.Transmission.Found && s.Transmission.Bound
	s.ConnectedSince, s.RxBytes, s.TxBytes, s.ServerCountry = nil, 0, 0, ""
	if s.Connected {
		since := d.tun.since.UTC().Truncate(time.Second)
		s.ConnectedSince = &since
		s.RxBytes, s.TxBytes = d.tun.traffic()
		if m := hostCountry.FindStringSubmatch(s.Server); m != nil {
			s.ServerCountry = strings.ToUpper(m[1])
		}
	}
	if !s.Connected {
		s.ExitIP, s.Protected = "", nil
	} else if time.Since(d.tun.checked) > 10*time.Minute {
		d.tun.checked = time.Now()
		s.ExitIP, s.Protected = exitCheck()
	}
}

func backoff(n int) time.Duration {
	d := time.Duration(1<<min(n, 6)) * 5 * time.Second // 5s .. 5m
	return min(d, 5*time.Minute)
}

func ruleExists() bool {
	out, err := ip("rule", "show")
	if err != nil || !strings.Contains(out, "from "+tunAddr) {
		return false
	}
	rt, err := ip("route", "show", "table", tableID)
	return err == nil && strings.Contains(rt, "blackhole")
}

func runDaemon() error {
	if os.Geteuid() != 0 {
		return errors.New("must run as root (the package's boot service does that; see root-helper.sh)")
	}
	_ = os.MkdirAll(rootDir, 0700)
	lf, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDWR, 0644)
	if err != nil {
		return err
	}
	if err := syscall.Flock(int(lf.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return errors.New("already running")
	}
	_ = lf.Truncate(0)
	fmt.Fprintf(lf, "%d\n", os.Getpid())

	openLog()
	log.Printf("nordvpnd %s started", version)
	d := &daemon{wake: make(chan struct{}, 1)}
	d.ur.uid = -1 // nothing applied yet
	port := apiPort(mustConfig())
	writePortFile(port)
	writeCGIKey()
	// Always serve: the settings window must work even when the settings
	// file is missing or damaged, so the user can fix it there.
	go d.serveAPI(port)
	// Fetch NordVPN's country list early (it's large), so the web UI's
	// country picker is filled straight away; refresh it daily.
	go keep("downloads watch", d.watchDownloads)
	go keep("notifications hand-over", func() {
		for { // devices signed up here move to Transmissionist once it's there
			time.Sleep(2 * time.Minute)
			tmHandOverDevices()
			time.Sleep(8 * time.Minute)
		}
	})
	go keep("RSS", d.runRSS)
	go keep("automation", d.runAutomation)
	go keep("web UI watch", d.watchWebUI)
	if os.Getenv("NORDVPND_VARDIR") == "" {
		go watchSource()
	}
	go func() {
		for {
			if _, err := countries(); err != nil {
				time.Sleep(5 * time.Minute)
				continue
			}
			time.Sleep(24 * time.Hour)
		}
	}()
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	tick := time.NewTicker(loopEvery)
	defer tick.Stop()
	exe := pkgDir + "/target/bin/nordvpnd"
	exeStamp := fileStamp(exe)
	var pendStamp string
	var pendSince time.Time
	for {
		// Package Center installed a new version: switch to it in place once
		// the file has stopped changing and the new binary actually runs. The
		// kill switch rules stay; the new copy reconnects if the VPN is on.
		if st := fileStamp(exe); st != "" && exeStamp != "" && st != exeStamp && os.Getenv("NORDVPND_VARDIR") == "" {
			if st != pendStamp {
				pendStamp, pendSince = st, time.Now()
			} else if time.Since(pendSince) >= 10*time.Second {
				if out, err := run(exe, "version"); err != nil {
					log.Printf("new version doesn't run yet (%v); staying on %s", err, version)
					pendSince = time.Now()
				} else {
					log.Printf("version %s installed; switching to it", out)
					d.saveCounters()
					if d.tun.dev != nil {
						d.tun.dev.Close()
					}
					_ = lf.Close()
					err := syscall.Exec(exe, []string{exe, "run"}, os.Environ())
					log.Printf("restart failed: %v", err)
					return err
				}
			}
		}
		d.step()
		// Reinstalling or upgrading the package replaces its files: keep the
		// DSM window's port file and key in place.
		d.hist.record(&d.status, d.status.RxBytes, d.status.TxBytes)
		ensurePortFile(apiPort(d.lastCfg))
		ensureCGIKey()
		rotateLogIfBig()
		writeStatus(&d.status)
		d.mu.Lock()
		d.snap = d.status
		d.mu.Unlock()
		publishToWebUI(d.tr, &d.status)
		// Half an hour without the package, not just the few minutes an
		// upgrade takes: a slow upgrade or repair must never cost the saved
		// logins and keys.
		if d.packageGone() && time.Since(d.goneSince) > 30*time.Minute && d.tun.dev == nil && !ruleExists() {
			if _, err := os.Stat(backupPath); err != nil {
				log.Printf("package removed; exiting")
				publishToWebUI(d.tr, nil)
				// The account's key, the saved logins and keys, and the
				// status go with the package.
				forgetKey()
				for _, p := range []string{rssLoginPath(), mailPasswordPath(), autoSecPath(), pushKeyPath(), pushSubsPath(), filepath.Join(rootDir, "status.json")} {
					_ = os.Remove(p)
				}
				return nil
			}
		}
		select {
		case <-sig:
			// Leave the kill switch in place: Transmission stays off the
			// internet until the tunnel is back or the package is stopped.
			log.Printf("stopping (kill switch stays on)")
			d.saveCounters()
			if d.tun.dev != nil {
				d.tun.dev.Close()
			}
			return nil
		case <-tick.C:
		case <-d.wake:
		}
	}
}

// saveCounters writes the connection history and the usage totals, before
// the helper stops or hands over to a new version.
func (d *daemon) saveCounters() {
	d.hist.mu.Lock()
	d.hist.save()
	d.hist.mu.Unlock()
	// Never waited for: stopping and upgrading must not hang on a job
	// that is busy (or that a fault left holding the lock).
	if auto.mu.TryLock() {
		if auto.loaded {
			auto.saveUsage()
		}
		auto.mu.Unlock()
	}
	if rss.mu.TryLock() {
		if rss.seenDirty {
			rss.saveSeen()
		}
		rss.mu.Unlock()
	}
}

var logFile *os.File

// openLog sends the log to /var/log/nordvpnd.log (which the settings window
// shows) as well as to stderr (systemd's journal), starting a new file once
// it passes 1 MB.
func openLog() {
	if fi, err := os.Stat(logPath); err == nil && fi.Size() > 1<<20 {
		_ = os.Rename(logPath, logPath+".1")
	}
	f, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return
	}
	old := logFile
	logFile = f
	log.SetOutput(io.MultiWriter(os.Stderr, f))
	if old != nil {
		old.Close()
	}
}

func rotateLogIfBig() {
	if fi, err := os.Stat(logPath); err != nil || fi.Size() > 1<<20 {
		openLog()
	}
}

func startDetached() error {
	if os.Geteuid() != 0 {
		return errors.New("must run as root (use a Task Scheduler task with user root)")
	}
	// The package path, not the resolved one, so root-helper.sh recognises
	// the process.
	exe := pkgDir + "/target/bin/nordvpnd"
	if _, err := os.Stat(exe); err != nil {
		exe, _ = os.Executable()
	}
	cmd := exec.Command(exe, "run")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	fmt.Println("nordvpnd started (log: " + logPath + ")")
	return nil
}

func printStatus() error {
	b, err := os.ReadFile(filepath.Join(rootDir, "status.json"))
	if err != nil {
		b, err = os.ReadFile(filepath.Join(varDir, "status.json"))
	}
	if err != nil {
		return errors.New("no status yet: is the boot-up task running?")
	}
	os.Stdout.Write(b)
	fmt.Println()
	return nil
}

func main() {
	log.SetFlags(log.LstdFlags)
	cmd := "run"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	var err error
	switch cmd {
	case "run":
		err = runDaemon()
	case "start":
		err = startDetached()
	case "status":
		err = printStatus()
	case "servers":
		cfg, _ := loadConfig()
		country := cfg.Country
		if len(os.Args) > 2 {
			country = os.Args[2]
		}
		var list []Server
		list, err = servers(country)
		for _, s := range list {
			fmt.Printf("%-24s %-28s load %3d%%\n", s.Hostname, s.City, s.Load)
		}
	case "version":
		fmt.Println(version)
	default:
		err = fmt.Errorf("usage: nordvpnd [start|run|status|servers [CC]|version]")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "nordvpnd:", err)
		os.Exit(1)
	}
}

func fileStamp(path string) string {
	fi, err := os.Stat(path)
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%d-%d", fi.Size(), fi.ModTime().UnixNano())
}
