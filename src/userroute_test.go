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
	for _, r := range userRules(1026) {
		if strings.Contains(strings.Join(r.args, " "), "CONNMARK") {
			t.Fatal("CONNMARK is missing on DSM")
		}
	}
}
