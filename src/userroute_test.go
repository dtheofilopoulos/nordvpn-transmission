package main

import (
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
