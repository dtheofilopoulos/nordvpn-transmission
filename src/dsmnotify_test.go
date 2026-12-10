package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDSM installs a synodsmnotify that behaves like DSM 7: plain text is
// refused; mail strings work only when mails is true (the sysnotify resource
// merged them); i18n keys always work.
func fakeDSM(t *testing.T, mails bool) string {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	ok := "no"
	if mails {
		ok = "yes"
	}
	script := `#!/bin/sh
echo "$*" >> ` + log + `
if [ "$1" = "-c" ]; then
  case "$4" in *:*:*) exit 0;; esac
  echo "title: '$4' is neither mail string key nor i18n format."; exit 1
fi
case "$2" in NordVPNTransmissionInfo|NordVPNTransmissionWarn) [ ` + ok + ` = yes ] && exit 0;; esac
echo "title: '$2' is neither mail string key nor i18n format."; exit 1
`
	bin := filepath.Join(dir, "synodsmnotify")
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	whichMu.Lock()
	whichCache["synodsmnotify"] = whichHit{bin, time.Now()}
	whichMu.Unlock()
	dsmWay = -1
	t.Cleanup(func() {
		whichMu.Lock()
		delete(whichCache, "synodsmnotify")
		whichMu.Unlock()
		dsmWay = -1
	})
	return log
}

func TestDSMNotifyMailString(t *testing.T) {
	log := fakeDSM(t, true)
	if err := dsmNotify("download", "Download finished", "Big 50% file"); err != nil {
		t.Fatal(err)
	}
	if dsmNotifyWay() != "full" {
		t.Fatalf("way %q", dsmNotifyWay())
	}
	b, _ := os.ReadFile(log)
	line := strings.TrimSpace(string(b))
	if !strings.HasPrefix(line, "@administrators NordVPNTransmissionInfo {") {
		t.Fatalf("call %q", line)
	}
	var vars map[string]string
	json.Unmarshal([]byte(line[strings.Index(line, "{"):]), &vars)
	if vars["%TITLE%"] != "Download finished" || vars["%MESSAGE%"] != "Big 50 percent file" || vars["DESKTOP_NOTIFY_CLASSNAME"] != dsmApp {
		t.Fatalf("vars %v", vars)
	}
	// VPN lost is a warning.
	os.Remove(log)
	dsmNotify("vpn", "VPN connection lost", "down")
	b, _ = os.ReadFile(log)
	if !strings.Contains(string(b), "NordVPNTransmissionWarn") {
		t.Fatalf("lost: %q", b)
	}
}

func TestDSMNotifyFallsBackToI18n(t *testing.T) {
	log := fakeDSM(t, false)
	if err := dsmNotify("vpn", "VPN back on", "Transmission is protected again."); err != nil {
		t.Fatal(err)
	}
	if dsmNotifyWay() != "fixed" {
		t.Fatalf("way %q", dsmNotifyWay())
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "-c SYNO.SDS.NordVPNTransmission.Instance @administrators NordVPNTransmission:notify:title NordVPNTransmission:notify:vpn_back") {
		t.Fatalf("calls %q", b)
	}
	// The way that worked goes first next time: one call.
	os.Remove(log)
	dsmNotify("download", "Added from Feed", "x")
	b, _ = os.ReadFile(log)
	if n := strings.Count(string(b), "\n"); n != 1 || !strings.Contains(string(b), "notify:download_added") {
		t.Fatalf("second: %q", b)
	}
}

// Every key the code can send exists in the strings file and is preloaded.
func TestDSMKeysShipped(t *testing.T) {
	strs, err := os.ReadFile("../spk/ui/texts/enu/strings")
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := os.ReadFile("../spk/ui/config")
	mails, _ := os.ReadFile("../spk/ui/texts/enu/mails")
	for _, c := range []struct{ kind, title string }{
		{"vpn", "NordVPN Transmission"}, {"vpn", "VPN connection lost"}, {"vpn", "VPN back on"},
		{"download", "Download finished"}, {"download", "Added from X"}, {"download", "Moved to Y"},
		{"download", "Cleanup"}, {"download", "Transmissionic is back"}, {"download", "Other"},
	} {
		k := dsmKey(c.kind, c.title)
		if !strings.Contains(string(strs), "\n"+k+"=") || !strings.Contains(string(cfg), `"notify:`+k+`"`) {
			t.Errorf("%s: key %s missing from strings or preloadTexts", c.title, k)
		}
	}
	for _, k := range []string{"[NordVPNTransmissionInfo]", "[NordVPNTransmissionWarn]", "Desktop: %TITLE%: %MESSAGE%"} {
		if !strings.Contains(string(mails), k) {
			t.Errorf("mails lacks %s", k)
		}
	}
}
