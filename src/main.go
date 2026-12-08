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
// started or stopped. This program runs as root (from a Task Scheduler boot-up
// task) and does the privileged work.
package main

import (
	"bufio"
	"bytes"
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
	tunAddrHx = "0200050A" // 10.5.0.2 as it appears in /proc/net/tcp
	tableID   = "51820"
	rulePrio  = "10000"
	mtu       = 1420
	loopEvery = 5 * time.Second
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
	Country string `json:"country"` // ISO code such as "GR", empty = fastest
	// Optional overrides when Transmission can't be found automatically.
	SettingsPath string `json:"transmission_settings,omitempty"`
	// Port of the small control service the Transmissionic web UI talks to.
	APIPort int `json:"api_port,omitempty"`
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
	Enabled      bool      `json:"enabled"`
	Country      string    `json:"country"`
	KillSwitch   bool      `json:"kill_switch"`
	APIPort      int       `json:"api_port,omitempty"`
	Account      string    `json:"account,omitempty"`
	Connected    bool      `json:"connected"`
	Server       string    `json:"server,omitempty"`
	ServerCity   string    `json:"server_city,omitempty"`
	HandshakeAgo int64     `json:"last_handshake_seconds,omitempty"`
	ExitIP       string    `json:"exit_ip,omitempty"`
	Protected    *bool     `json:"protected,omitempty"`
	Transmission TrStatus  `json:"transmission"`
	Error        string    `json:"error,omitempty"`
	Version      string    `json:"version"`
	Updated      time.Time `json:"updated"`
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

func writeStatus(s *Status) {
	s.Version = version
	s.Updated = time.Now().UTC()
	b, _ := json.MarshalIndent(s, "", "  ")
	for _, dir := range []string{rootDir, varDir} {
		if _, err := os.Stat(dir); err == nil {
			writeFileAtomic(filepath.Join(dir, "status.json"), b, 0644, -1, -1)
		}
	}
}

func writeFileAtomic(path string, data []byte, mode os.FileMode, uid, gid int) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, mode); err != nil {
		return err
	}
	if uid >= 0 {
		_ = os.Chown(tmp, uid, gid)
	}
	_ = os.Chmod(tmp, mode)
	return os.Rename(tmp, path)
}

// ---------------------------------------------------------------------------
// Shell helpers

func run(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "PATH=/usr/syno/bin:/usr/syno/sbin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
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
		return fmt.Errorf("NordVPN API %s: HTTP %d", path, resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}

func privateKey(token string) (string, error) {
	if b, err := os.ReadFile(keyPath); err == nil && len(bytes.TrimSpace(b)) > 0 {
		return string(bytes.TrimSpace(b)), nil
	}
	var cred struct {
		Key string `json:"nordlynx_private_key"`
	}
	if err := apiGet("/users/services/credentials", token, &cred); err != nil {
		return "", err
	}
	if cred.Key == "" {
		return "", errors.New("NordVPN didn't return a NordLynx key for this account")
	}
	_ = os.MkdirAll(rootDir, 0700)
	_ = writeFileAtomic(keyPath, []byte(cred.Key+"\n"), 0600, 0, 0)
	return cred.Key, nil
}

type Server struct {
	Hostname string
	City     string
	IP       string
	PubKey   string
	Load     int
}

func countryID(code string) (int, error) {
	var list []struct {
		ID   int    `json:"id"`
		Code string `json:"code"`
		Name string `json:"name"`
	}
	if err := apiGet("/servers/countries", "", &list); err != nil {
		return 0, err
	}
	for _, c := range list {
		if strings.EqualFold(c.Code, code) || strings.EqualFold(c.Name, code) {
			return c.ID, nil
		}
	}
	return 0, fmt.Errorf("unknown country %q (use a two-letter code such as NL or CH)", code)
}

// servers returns P2P servers that support NordLynx, best first.
func servers(country string) ([]Server, error) {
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
func (t *Tunnel) up(key string) error {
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
		t.dev = dev
		t.server = nil
	}
	return routing()
}

func routing() error {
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
	if err := killSwitch(); err != nil {
		return err
	}
	_ = os.WriteFile("/proc/sys/net/ipv4/conf/"+ifName+"/rp_filter", []byte("2"), 0644)
	return nil
}

// killSwitch makes sure traffic from the tunnel address can only leave
// through the tunnel. It stays in place even when this program stops.
func killSwitch() error {
	out, err := ip("rule", "show")
	if err != nil {
		return err
	}
	if !strings.Contains(out, "from "+tunAddr+" lookup "+tableID) && !regexp.MustCompile(`from `+regexp.QuoteMeta(tunAddr)+` .*`+tableID).MatchString(out) {
		if _, err := ip("rule", "add", "from", tunAddr, "lookup", tableID, "priority", rulePrio); err != nil {
			return err
		}
	}
	if _, err := ip("route", "replace", "blackhole", "default", "metric", "1000", "table", tableID); err != nil {
		return err
	}
	return nil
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

func (t *Tunnel) connect(cfg Config) error {
	key, err := privateKey(cfg.Token)
	if err != nil {
		return err
	}
	if err := t.up(key); err != nil {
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
	for _, s := range list {
		if when, ok := t.bad[s.Hostname]; ok && time.Since(when) < 15*time.Minute {
			continue
		}
		if err := t.setPeer(s); err != nil {
			return err
		}
		for i := 0; i < 8 && wantedOn(); i++ {
			if t.handshakeAge() >= 0 {
				log.Printf("connected to %s (%s, load %d%%)", s.Hostname, s.City, s.Load)
				return nil
			}
			time.Sleep(time.Second)
		}
		log.Printf("no answer from %s, trying another server", s.Hostname)
		t.bad[s.Hostname] = time.Now()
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
	Kind      string // package, docker, process, file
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

func findTransmission(cfg Config) (*Transmission, error) {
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
		if m := regexp.MustCompile(`[0-9a-f]{64}`).FindString(cg); m != "" && strings.Contains(cg, "docker") {
			t.Kind, t.Name = "docker", m[:12]
			if src := dockerSource(t.Name, t.ConfigDir); src != "" {
				t.HostDir = src
			}
		} else if exe, _ := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); exe != "" {
			if m := regexp.MustCompile(`/(?:@appstore|var/packages)/([^/]+)/`).FindStringSubmatch(exe); m != nil {
				t.Kind, t.Name = "package", m[1]
			} else {
				t.Kind = "process"
			}
		}
		if cfg.SettingsPath != "" {
			t.Settings = cfg.SettingsPath
			t.HostDir = filepath.Dir(cfg.SettingsPath)
		}
		return t, nil
	}
	return nil, errors.New("Transmission isn't running")
}

func dockerBin() string {
	for _, p := range []string{"/usr/local/bin/docker", "/usr/bin/docker"} {
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	return "docker"
}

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

// boundToTunnel reports whether Transmission's TCP listener and its UDP
// socket (uTP, DHT, UDP trackers) are both on 10.5.0.2.
func boundToTunnel(pid int) bool {
	for _, f := range []string{"net/tcp", "net/udp"} {
		if !hasTunnelSocket(fmt.Sprintf("/proc/%d/%s", pid, f)) {
			return false
		}
	}
	return true
}

func hasTunnelSocket(path string) bool {
	fh, err := os.Open(path)
	if err != nil {
		return false
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) > 3 && strings.HasPrefix(fields[1], tunAddrHx+":") {
			return true
		}
	}
	return false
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
		_, err := exec.LookPath("synopkg")
		if err != nil {
			_, err = os.Stat("/usr/syno/bin/synopkg")
		}
		return err == nil
	case "docker":
		_, err := os.Stat(dockerBin())
		return err == nil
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
	if _, err := os.Stat(backupPath); err != nil && str(cur.m["bind-address-ipv4"]) != tunAddr {
		bk := map[string]any{"_kind": t.Kind, "_name": t.Name, "_settings": filepath.Join(t.HostDir, "settings.json")}
		for _, k := range managed {
			if v, ok := cur.m[k]; ok {
				bk[k] = v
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
	lastBind   time.Time
	lastTry    time.Time
	status     Status
	failStreak int
}

func (d *daemon) step() {
	s := &d.status
	s.Error = ""
	cfg, cfgErr := loadConfig()
	on := wantedOn() && packageInstalled() && cfgErr == nil && cfg.Token != ""
	s.Enabled = on
	s.Country = cfg.Country
	s.APIPort = apiPort(cfg)
	s.Account = ""
	if len(cfg.Token) >= 4 {
		s.Account = "…" + cfg.Token[len(cfg.Token)-4:]
	}
	defer func() { s.KillSwitch = ruleExists() }()
	if d.reconnect.Swap(false) && d.tun.server != nil {
		if d.tun.bad == nil {
			d.tun.bad = map[string]time.Time{}
		}
		// Only "Switch server" skips the current server; a new country or
		// account doesn't mean anything is wrong with it.
		if d.avoidCur.Swap(false) {
			d.tun.bad[d.tun.server.Hostname] = time.Now()
		}
		d.tun.server = nil
		d.lastTry = time.Time{}
		d.failStreak = 0
	}

	tr, trErr := findTransmission(cfg)
	d.mu.Lock()
	d.tr = tr
	d.mu.Unlock()
	s.Transmission = TrStatus{}
	if trErr == nil {
		s.Transmission = TrStatus{Found: true, Kind: tr.Kind, Name: tr.Name, Bound: boundToTunnel(tr.PID)}
		if !tr.SameNet {
			s.Transmission.Notice = "Transmission runs in its own network (for example a Docker bridge network), so it can't use the tunnel. Switch its container to the host network."
		} else if !tr.canRestart() && !s.Transmission.Bound {
			s.Transmission.Notice = "Transmission isn't a DSM package or container, so it can't be restarted automatically. Restart it once to move all of its traffic onto the VPN."
		}
	}

	if !on {
		if _, err := os.Stat(backupPath); err == nil {
			if err := restoreTransmission(tr); err != nil {
				s.Error = err.Error()
			}
		}
		if d.tun.dev != nil || ruleExists() {
			log.Printf("stopping the tunnel")
			d.tun.down()
		}
		s.Connected, s.Server, s.ServerCity, s.ExitIP, s.Protected, s.HandshakeAgo = false, "", "", "", nil, 0
		if cfgErr != nil && wantedOn() {
			s.Error = "No settings found. Reinstall the package and enter your NordVPN access token."
		}
		return
	}

	// 1. Kill switch and tunnel address first, so nothing can leak.
	key, err := privateKey(cfg.Token)
	if err != nil {
		s.Error = err.Error()
		_ = killSwitch()
		return
	}
	if err := d.tun.up(key); err != nil {
		s.Error = err.Error()
		return
	}

	// 2. Transmission onto the tunnel address.
	if tr != nil && tr.SameNet {
		cur, _ := readSettings(tr.Settings)
		needsFile := cur != nil && str(cur.m["bind-address-ipv4"]) != tunAddr
		// A package or container can be restarted until every socket is on
		// the tunnel; a bare process only gets its settings file changed.
		needsRebind := !s.Transmission.Bound && tr.canRestart()
		if (needsFile || needsRebind) && time.Since(d.lastBind) > 3*time.Minute {
			d.lastBind = time.Now()
			if err := bindTransmission(tr); err != nil {
				s.Error = "Couldn't move Transmission onto the VPN: " + err.Error()
			}
		}
	} else if trErr != nil {
		s.Transmission.Notice = "Transmission isn't running. It will be moved onto the VPN when it starts."
	}

	// 3. A live connection to a P2P server.
	age := d.tun.handshakeAge()
	stale := d.tun.server == nil || (age < 0 && time.Since(d.tun.since) > 30*time.Second) || age > 300
	if stale && time.Since(d.lastTry) > backoff(d.failStreak) {
		d.lastTry = time.Now()
		if d.tun.server != nil {
			if d.tun.bad == nil {
				d.tun.bad = map[string]time.Time{}
			}
			d.tun.bad[d.tun.server.Hostname] = time.Now()
		}
		if err := d.tun.connect(cfg); err != nil {
			d.failStreak++
			d.lastErr = err.Error()
			log.Printf("connect: %v", err)
		} else {
			d.failStreak = 0
			d.lastErr = ""
			d.tun.checked = time.Time{}
		}
		age = d.tun.handshakeAge()
	}
	s.Connected = d.tun.server != nil && age >= 0 && age < 300
	if !s.Connected && s.Error == "" {
		s.Error = d.lastErr
	}
	if d.tun.server != nil {
		s.Server, s.ServerCity = d.tun.server.Hostname, d.tun.server.City
	}
	s.HandshakeAgo = age
	if s.Connected && time.Since(d.tun.checked) > 10*time.Minute {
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
	return err == nil && strings.Contains(out, "from "+tunAddr)
}

func runDaemon() error {
	if os.Geteuid() != 0 {
		return errors.New("must run as root (use a Task Scheduler boot-up task with user root)")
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

	rotateLog()
	log.Printf("nordvpnd %s started", version)
	d := &daemon{wake: make(chan struct{}, 1)}
	writePortFile(apiPort(mustConfig()))
	writeCGIKey()
	if cfg, err := loadConfig(); err == nil || os.IsNotExist(err) {
		go d.serveAPI(apiPort(cfg))
	}
	// Fetch NordVPN's country list early (it's large), so the web UI's
	// country picker is filled straight away; refresh it daily.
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
		writeStatus(&d.status)
		d.mu.Lock()
		d.snap = d.status
		d.mu.Unlock()
		publishToWebUI(d.tr, &d.status)
		if !packageInstalled() && d.tun.dev == nil && !ruleExists() {
			if _, err := os.Stat(backupPath); err != nil {
				log.Printf("package removed; exiting")
				publishToWebUI(d.tr, nil)
				return nil
			}
		}
		select {
		case <-sig:
			// Leave the kill switch in place: Transmission stays off the
			// internet until the tunnel is back or the package is stopped.
			log.Printf("stopping (kill switch stays on)")
			if d.tun.dev != nil {
				d.tun.dev.Close()
			}
			return nil
		case <-tick.C:
		case <-d.wake:
		}
	}
}

func rotateLog() {
	if fi, err := os.Stat(logPath); err == nil && fi.Size() > 1<<20 {
		_ = os.Rename(logPath, logPath+".1")
	}
}

func startDetached() error {
	if os.Geteuid() != 0 {
		return errors.New("must run as root (use a Task Scheduler task with user root)")
	}
	exe, _ := os.Executable()
	lf, err := os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	cmd := exec.Command(exe, "run")
	cmd.Stdout, cmd.Stderr = lf, lf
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
