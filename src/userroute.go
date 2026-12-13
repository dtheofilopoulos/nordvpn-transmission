package main

// Routing by user: everything Transmission's system user sends that its
// binding to 10.5.0.2 doesn't cover (DNS lookups for trackers, anything a
// plugin or a future version opens) goes through the tunnel too, behind the
// same kill switch. Transmission's DNS goes to NordVPN's own servers.
//
// How: packets of new outgoing connections from that user get a firewall
// mark; marked packets use the tunnel's routing table (blackhole behind it)
// and leave with the tunnel address. Local traffic (the home network,
// multicast, replies to someone using the web interface) stays local. IPv6
// from that user is dropped, since the tunnel carries IPv4 only.
//
// It needs the firewall's owner, mark and NAT features. Where DSM's iptables
// lacks one, the layer stays off and the status says why; the binding and the
// kill switch protect Transmission as before.

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	fwMark   = "0x5182"
	markPrio = "99" // just ahead of the source rule (100)
	userCh   = "NORDVPND"
	userOut  = "NORDVPND_OUT" // after routing: what the user may send where
)

// NordVPN's DNS servers, reached through the tunnel.
var nordDNS = []string{"103.86.96.100", "103.86.99.100"}

// AdGuard DNS: blocks ads, trackers and malware; also reached through the tunnel.
var adguardDNS = []string{"94.140.14.14", "94.140.15.15"}

// dnsTarget: where Transmission's user's lookups go.
// dnsFilter: the automation settings' DNS choice, readable by the VPN loop
// without waiting for the automation engine.
var dnsFilter atomic.Value

func init() { dnsFilter.Store("") }

var dnsLoaded atomic.Bool

func dnsTarget() string {
	if !dnsLoaded.Swap(true) {
		auto.mu.Lock()
		auto.load()
		auto.mu.Unlock()
	}
	if f, _ := dnsFilter.Load().(string); f == "adguard" {
		return adguardDNS[0]
	}
	return nordDNS[0]
}

// privateNets stay off the tunnel: the home network, link-local, multicast.
var privateNets = []string{"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "224.0.0.0/4", "255.255.255.255/32"}

type userRoute struct {
	uid     int    // applied for this user; -1 when off
	why     string // why it's off, for the status
	checked bool
	// A failed attempt for this user, retried every 10 minutes (not every
	// few seconds, which would fill the log).
	failedUID int
	lastErr   string // logged once, not every retry

	noOwnerLogged bool
	dns           string // the DNS server the rules send lookups to
	failedAt      time.Time
}

// procUID returns the real user id a process runs as.
func procUID(pid int) (int, error) {
	for _, line := range strings.Split(readProc(pid, "status"), "\n") {
		if f := strings.Fields(line); len(f) >= 2 && f[0] == "Uid:" {
			return strconv.Atoi(f[1])
		}
	}
	return -1, errors.New("no Uid line")
}

type fwCmd struct {
	bin  string
	args []string
}

// userRules lists the firewall rules for uid, in the order they're added.
// Custom chains named NORDVPND (in mangle and nat) hold them, so
// removing the layer never touches anyone else's rules.
func userRules(uid int) []fwCmd {
	ipt := which("iptables")
	u := strconv.Itoa(uid)
	dns := dnsTarget()
	var r []fwCmd
	add := func(args ...string) { r = append(r, fwCmd{ipt, args}) }
	// Only features DSM's iptables (1.8.3, legacy) has: the owner match, the
	// MARK target, DNAT and SNAT. No CONNMARK, no conntrack, no mark match.
	//
	// mangle OUTPUT: mark the user's packets for the tunnel, so the fwmark
	// rule routes them there. DNS is marked first and stays marked (MARK
	// doesn't end the chain), so it follows its redirect to NordVPN even when
	// it was meant for a resolver on the home network; other traffic for the
	// home network returns unmarked.
	add("-t", "mangle", "-A", userCh, "-s", tunAddr, "-j", "RETURN") // already on the tunnel
	add("-t", "mangle", "-A", userCh, "-p", "udp", "--dport", "53", "-j", "MARK", "--set-mark", fwMark)
	add("-t", "mangle", "-A", userCh, "-p", "tcp", "--dport", "53", "-j", "MARK", "--set-mark", fwMark)
	for _, n := range privateNets {
		add("-t", "mangle", "-A", userCh, "-d", n, "-j", "RETURN")
	}
	add("-t", "mangle", "-A", userCh, "-j", "MARK", "--set-mark", fwMark)
	add("-t", "mangle", "-A", "OUTPUT", "-m", "owner", "--uid-owner", u, "-j", userCh)
	// nat: the user's DNS goes to NordVPN; whatever leaves through the tunnel
	// leaves as the tunnel's address.
	add("-t", "nat", "-A", userCh, "-p", "udp", "--dport", "53", "-j", "DNAT", "--to-destination", dns)
	add("-t", "nat", "-A", userCh, "-p", "tcp", "--dport", "53", "-j", "DNAT", "--to-destination", dns)
	add("-t", "nat", "-A", "OUTPUT", "-m", "owner", "--uid-owner", u, "-j", userCh)
	add("-t", "nat", "-A", "POSTROUTING", "-o", ifName, "!", "-s", tunAddr, "-j", "SNAT", "--to-source", tunAddr)
	// After routing, the user's packets may only go into the tunnel, to the
	// home network or to the NAS itself: anything else would be a leak.
	// (POSTROUTING: in OUTPUT the firewall still sees the interface chosen
	// before the mark re-routed the packet.)
	add("-t", "mangle", "-A", userOut, "-o", ifName, "-j", "RETURN")
	add("-t", "mangle", "-A", userOut, "-o", "lo", "-j", "RETURN")
	for _, n := range privateNets {
		add("-t", "mangle", "-A", userOut, "-d", n, "-j", "RETURN")
	}
	add("-t", "mangle", "-A", userOut, "-j", "DROP")
	add("-t", "mangle", "-A", "POSTROUTING", "-m", "owner", "--uid-owner", u, "-j", userOut)
	// IPv6: the tunnel is IPv4 only; the user may only talk to itself.
	if ip6 := which("ip6tables"); ip6 != "ip6tables" {
		r = append(r, fwCmd{ip6, []string{"-t", "filter", "-A", userCh, "-o", "lo", "-j", "RETURN"}})
		r = append(r, fwCmd{ip6, []string{"-t", "filter", "-A", userCh, "-j", "DROP"}})
		r = append(r, fwCmd{ip6, []string{"-t", "filter", "-I", "OUTPUT", "1", "-m", "owner", "--uid-owner", u, "-j", userCh}})
	}
	return r
}

// removeUserRules takes the whole layer away (safe to call any time).
func removeUserRules() {
	for _, bin := range []string{which("iptables"), which("ip6tables")} {
		if bin == "iptables" || bin == "ip6tables" {
			continue
		}
		for _, table := range []string{"mangle", "nat", "filter"} {
			// Jumps into our chain, then the chain itself.
			out, _ := run(bin, "-t", table, "-S")
			for _, line := range strings.Split(out, "\n") {
				f := strings.Fields(line)
				if len(f) > 2 && f[0] == "-A" && f[1] != userCh && f[1] != userOut && (strings.Contains(line, "-j "+userCh) ||
					strings.Contains(line, "-j "+userOut) ||
					(f[1] == "POSTROUTING" && strings.Contains(line, "--mark "+fwMark)) ||
					(f[1] == "POSTROUTING" && strings.Contains(line, "-o "+ifName) && strings.Contains(line, "--to-source "+tunAddr))) {
					_, _ = run(bin, append([]string{"-t", table, "-D"}, f[1:]...)...)
				}
			}
			for _, ch := range []string{userCh, userOut} {
				_, _ = run(bin, "-t", table, "-F", ch)
				_, _ = run(bin, "-t", table, "-X", ch)
			}
		}
	}
	for i := 0; i < 4; i++ {
		if _, err := ip("rule", "del", "fwmark", fwMark, "lookup", tableID); err != nil {
			break
		}
	}
}

// userRulesPresent: is the layer in place for uid (the hook rule exists)?
func userRulesPresent(uid int) bool {
	ipt := which("iptables")
	_, err := run(ipt, "-t", "mangle", "-C", "OUTPUT", "-m", "owner", "--uid-owner", strconv.Itoa(uid), "-j", userCh)
	if err != nil {
		return false
	}
	out, _ := ip("rule", "show")
	return strings.Contains(out, "fwmark "+fwMark)
}

// applyUserRoute keeps the layer in place for Transmission's user (or takes
// it away when uid < 0). It returns why it couldn't, if it couldn't.
func (u *userRoute) apply(uid int, full bool) {
	if os.Getenv("NORDVPND_NO_USER_ROUTE") != "" {
		uid = -1
	}
	if uid < 0 {
		if u.uid >= 0 || !u.checked {
			removeUserRules()
		}
		u.uid, u.checked = -1, true
		return
	}
	if uid == 0 {
		// Marking root's traffic would send the whole NAS through the VPN.
		if u.uid >= 0 || !u.checked {
			removeUserRules()
		}
		u.uid, u.why, u.checked = -1, "Transmission runs as root", true
		return
	}
	if u.uid == uid && u.dns == dnsTarget() && (!full || userRulesPresent(uid)) {
		return
	}
	if u.uid < 0 && u.failedUID == uid && !u.failedAt.IsZero() && time.Since(u.failedAt) < 10*time.Minute {
		return
	}
	if which("iptables") == "iptables" {
		u.uid, u.why, u.checked = -1, "the NAS has no iptables", true
		return
	}
	if !ownerMatchPossible() {
		// Nothing to retry: DSM's kernel on some models has no owner match.
		if !u.noOwnerLogged {
			u.noOwnerLogged = true
			log.Printf("routing by user isn't available: this NAS's kernel has no owner match; Transmission's connections stay on the VPN by its bind address")
		}
		u.uid, u.why, u.checked = -1, "On this NAS model, name lookups use the NAS's own DNS. Downloads and uploads still go through the VPN.", true
		return
	}
	removeUserRules()
	loadNetfilterModules()
	err := func() error {
		ipt := which("iptables")
		for _, tc := range [][2]string{{"mangle", userCh}, {"nat", userCh}, {"mangle", userOut}} {
			if _, err := run(ipt, "-t", tc[0], "-N", tc[1]); err != nil {
				return fmt.Errorf("%s table: %v", tc[0], firstLine(err.Error()))
			}
		}
		if ip6 := which("ip6tables"); ip6 != "ip6tables" {
			_, _ = run(ip6, "-t", "filter", "-N", userCh)
		}
		for _, c := range userRules(uid) {
			if _, err := run(c.bin, c.args...); err != nil {
				if strings.HasSuffix(c.bin, "ip6tables") {
					continue // IPv6 is a bonus; IPv4 is what matters
				}
				return fmt.Errorf("%s", firstLine(err.Error()))
			}
		}
		if _, err := ip("rule", "add", "fwmark", fwMark, "lookup", tableID, "priority", markPrio); err != nil {
			return err
		}
		// Replies to the user's tunnel connections arrive on nordlynx for the
		// home-network address they were sent from: loose reverse-path checks.
		for _, k := range []string{"all", ifName} {
			_ = os.WriteFile("/proc/sys/net/ipv4/conf/"+k+"/rp_filter", []byte("2\n"), 0644)
		}
		return nil
	}()
	if err != nil {
		removeUserRules()
		u.uid, u.why, u.checked = -1, firewallWhy(err.Error()), true
		u.failedUID, u.failedAt = uid, time.Now()
		if e := err.Error(); e != u.lastErr {
			u.lastErr = e
			authLog("routing by user is off (Transmission stays on the VPN by its bind address instead): " + e)
		}
		return
	}
	if u.uid != uid {
		log.Printf("Transmission's user (uid %d) goes through the VPN, DNS included", uid)
	}
	u.uid, u.why, u.checked = uid, "", true
	u.failedAt, u.lastErr, u.dns = time.Time{}, "", dnsTarget()
}

// loadNetfilterModules: DSM ships the netfilter matches and targets this
// needs as kernel modules but doesn't always load them (the owner match is
// only loaded once something asks for it). Loading is harmless if they are
// already in, or missing.
func loadNetfilterModules() {
	for _, m := range []string{"xt_owner", "xt_mark", "xt_MARK", "iptable_mangle", "iptable_nat", "nf_nat"} {
		if moduleLoaded(m) {
			continue
		}
		if _, err := run("modprobe", m); err == nil {
			continue
		}
		for _, dir := range []string{"/lib/modules", "/usr/lib/modules"} {
			if p := dir + "/" + m + ".ko"; func() bool { _, err := os.Stat(p); return err == nil }() {
				_, _ = run("insmod", p)
				break
			}
		}
	}
}

// ownerMatchPossible: false when the kernel's match list is readable, has no
// owner match, and no xt_owner module exists to load. (Readable as root,
// which the helper is; when it can't tell, it tries.)
func ownerMatchPossible() bool {
	b, err := os.ReadFile(procMatches)
	if err != nil {
		return true
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(l) == "owner" {
			return true
		}
	}
	for _, pat := range []string{"/lib/modules/xt_owner.ko", "/lib/modules/*/xt_owner.ko", "/lib/modules/*/kernel/net/netfilter/xt_owner.ko*", "/usr/lib/modules/*/kernel/net/netfilter/xt_owner.ko*"} {
		if m, _ := filepath.Glob(pat); len(m) > 0 {
			return true
		}
	}
	return false
}

var procMatches = "/proc/net/ip_tables_matches"

func moduleLoaded(m string) bool {
	b, _ := os.ReadFile("/proc/modules")
	return strings.Contains(string(b), "\n"+m+" ") || strings.HasPrefix(string(b), m+" ")
}

// firewallWhy turns an iptables error into a short reason for the panel;
// the full error goes to the log.
func firewallWhy(e string) string {
	// iptables names what it couldn't load: "Couldn't load match `owner'",
	// "Couldn't load target `MARK'", "unknown option \"--set-mark\"".
	if m := whyRe.FindStringSubmatch(e); m != nil {
		return "DSM's firewall lacks the " + m[2] + " " + m[1] + " this needs (details in the log)"
	}
	if strings.Contains(e, "nat") && strings.Contains(e, "table") {
		return "DSM's firewall has no NAT table, which this needs (details in the log)"
	}
	return "DSM's firewall refused a rule (details in the log)"
}

var whyRe = regexp.MustCompile("Couldn't load (match|target) [`'\"]?([A-Za-z0-9_]+)")
