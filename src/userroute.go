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
	"strconv"
	"strings"
	"time"
)

const (
	fwMark   = "0x5182"
	markPrio = "99" // just ahead of the source rule (100)
	userCh   = "NORDVPND"
)

// NordVPN's DNS servers, reached through the tunnel.
var nordDNS = []string{"103.86.96.100", "103.86.99.100"}

// privateNets stay off the tunnel: the home network, link-local, multicast.
var privateNets = []string{"127.0.0.0/8", "10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "169.254.0.0/16", "224.0.0.0/4", "255.255.255.255/32"}

type userRoute struct {
	uid     int    // applied for this user; -1 when off
	why     string // why it's off, for the status
	checked bool
	// A failed attempt for this user, retried every 10 minutes (not every
	// few seconds, which would fill the log).
	failedUID int
	failedAt  time.Time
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
	var r []fwCmd
	add := func(args ...string) { r = append(r, fwCmd{ipt, args}) }
	// mangle: mark the user's packets for the tunnel: DNS always (it follows
	// its redirect to NordVPN), everything else unless it's for the home
	// network. Every packet is marked, not just a connection's first: the
	// owner match sees them all, and DSM's iptables has no CONNMARK to
	// remember a mark per connection.
	add("-t", "mangle", "-A", userCh, "-s", tunAddr, "-j", "RETURN") // already on the tunnel
	add("-t", "mangle", "-A", userCh, "-p", "udp", "--dport", "53", "-j", "MARK", "--set-mark", fwMark)
	add("-t", "mangle", "-A", userCh, "-p", "tcp", "--dport", "53", "-j", "MARK", "--set-mark", fwMark)
	add("-t", "mangle", "-A", userCh, "-m", "mark", "--mark", fwMark, "-j", "RETURN")
	for _, n := range privateNets {
		add("-t", "mangle", "-A", userCh, "-d", n, "-j", "RETURN")
	}
	add("-t", "mangle", "-A", userCh, "-j", "MARK", "--set-mark", fwMark)
	add("-t", "mangle", "-A", "OUTPUT", "-m", "owner", "--uid-owner", u, "-j", userCh)
	// nat: the user's DNS goes to NordVPN; marked packets leave as 10.5.0.2.
	add("-t", "nat", "-A", userCh, "-p", "udp", "--dport", "53", "-j", "DNAT", "--to-destination", nordDNS[0])
	add("-t", "nat", "-A", userCh, "-p", "tcp", "--dport", "53", "-j", "DNAT", "--to-destination", nordDNS[0])
	add("-t", "nat", "-A", "OUTPUT", "-m", "owner", "--uid-owner", u, "-j", userCh)
	add("-t", "nat", "-A", "POSTROUTING", "-o", ifName, "-m", "mark", "--mark", fwMark, "-j", "SNAT", "--to-source", tunAddr)
	// Marked traffic only ever leaves through the tunnel. Checked after
	// routing (POSTROUTING): in OUTPUT the firewall still sees the interface
	// chosen before the mark re-routed the packet.
	add("-t", "mangle", "-A", "POSTROUTING", "-m", "mark", "--mark", fwMark, "!", "-o", ifName, "-j", "DROP")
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
				if len(f) > 2 && f[0] == "-A" && (strings.Contains(line, "-j "+userCh) ||
					(f[1] == "POSTROUTING" && strings.Contains(line, "--mark "+fwMark))) {
					_, _ = run(bin, append([]string{"-t", table, "-D"}, f[1:]...)...)
				}
			}
			_, _ = run(bin, "-t", table, "-F", userCh)
			_, _ = run(bin, "-t", table, "-X", userCh)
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
func (u *userRoute) apply(uid int) {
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
		if u.uid >= 0 {
			removeUserRules()
		}
		u.uid, u.why, u.checked = -1, "Transmission runs as root", true
		return
	}
	if u.uid == uid && userRulesPresent(uid) {
		return
	}
	if u.uid < 0 && u.failedUID == uid && !u.failedAt.IsZero() && time.Since(u.failedAt) < 10*time.Minute {
		return
	}
	if which("iptables") == "iptables" {
		u.uid, u.why, u.checked = -1, "the NAS has no iptables", true
		return
	}
	removeUserRules()
	err := func() error {
		ipt := which("iptables")
		for _, t := range []string{"mangle", "nat"} {
			if _, err := run(ipt, "-t", t, "-N", userCh); err != nil {
				return fmt.Errorf("%s table: %v", t, firstLine(err.Error()))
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
		authLog("routing by user is off: " + err.Error())
		return
	}
	if u.uid != uid {
		log.Printf("Transmission's user (uid %d) goes through the VPN, DNS included", uid)
	}
	u.uid, u.why, u.checked = uid, "", true
	u.failedAt = time.Time{}
}

// firewallWhy turns an iptables error into a short reason for the panel;
// the full error goes to the log.
func firewallWhy(e string) string {
	for _, m := range []struct{ key, name string }{
		{"owner", "owner"}, {"--uid-owner", "owner"}, {"MARK", "MARK"}, {"mark", "mark"},
		{"DNAT", "DNAT"}, {"SNAT", "SNAT"}, {"nat", "NAT"}, {"mangle", "mangle"},
	} {
		if strings.Contains(e, m.key) && (strings.Contains(e, "unknown") || strings.Contains(e, "No chain") ||
			strings.Contains(e, "not found") || strings.Contains(e, "Couldn't load") || strings.Contains(e, "can't initialize")) {
			return "DSM's firewall lacks the " + m.name + " feature this needs (details in the log)"
		}
	}
	return "DSM's firewall refused a rule (details in the log)"
}
