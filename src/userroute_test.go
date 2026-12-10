package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFirewallWhy(t *testing.T) {
	if w := firewallWhy(`iptables v1.8.3 (legacy): Couldn't load match "owner":No such file or directory`); !strings.Contains(w, "owner") {
		t.Error(w)
	}
	if w := firewallWhy("something odd"); !strings.Contains(w, "refused") {
		t.Error(w)
	}
	if w := firewallWhy("iptables v1.8.3 (legacy): Couldn't load match `mark':No such file or directory"); !strings.Contains(w, "mark match") {
		t.Error(w)
	}
	// DSM's iptables 1.8.3 has none of these
	for _, r := range userRules(1026) {
		a := strings.Join(r.args, " ")
		for _, bad := range []string{"CONNMARK", "conntrack", "-m mark", "comment"} {
			if strings.Contains(a, bad) {
				t.Errorf("uses %s, missing on DSM: %s", bad, a)
			}
		}
	}
}

func TestOwnerMatchPossible(t *testing.T) {
	old := procMatches
	defer func() { procMatches = old }()
	f := filepath.Join(t.TempDir(), "m")
	procMatches = f
	os.WriteFile(f, []byte("mark\nconntrack\nudp\ntcp\n"), 0644) // a DS720+ on DSM 7.2
	if m, _ := filepath.Glob("/lib/modules/*/kernel/net/netfilter/xt_owner.ko*"); len(m) == 0 && ownerMatchPossible() {
		t.Error("no owner match anywhere, yet possible")
	}
	os.WriteFile(f, []byte("mark\nowner\n"), 0644)
	if !ownerMatchPossible() {
		t.Error("owner listed, yet not possible")
	}
	procMatches = filepath.Join(t.TempDir(), "unreadable")
	if !ownerMatchPossible() {
		t.Error("can't tell: should try")
	}
}
