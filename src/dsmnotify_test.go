package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// fakeDSM installs a synodsmnotify that behaves like DSM 7: plain text is
// refused, package:section:key i18n strings work.
func fakeDSM(t *testing.T) string {
	dir := t.TempDir()
	log := filepath.Join(dir, "calls")
	script := `#!/bin/sh
echo "$*" >> ` + log + `
if [ "$1" = "-c" ]; then
  case "$4" in *:*:*) exit 0;; esac
  echo "title: '$4' is neither mail string key nor i18n format."; exit 1
fi
echo "title: '$2' is neither mail string key nor i18n format."; exit 1
`
	bin := filepath.Join(dir, "synodsmnotify")
	if err := os.WriteFile(bin, []byte(script), 0755); err != nil {
		t.Fatal(err)
	}
	whichMu.Lock()
	whichCache["synodsmnotify"] = whichHit{bin, time.Now()}
	whichMu.Unlock()
	t.Cleanup(func() {
		whichMu.Lock()
		delete(whichCache, "synodsmnotify")
		whichMu.Unlock()
	})
	return log
}

func TestDSMNotifyI18n(t *testing.T) {
	log := fakeDSM(t)
	if err := dsmNotify("vpn", "VPN back on", "Transmission is protected again."); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(log)
	if !strings.Contains(string(b), "-c SYNO.SDS.NordVPNTransmission.Instance @administrators NordVPNTransmission:notify:title NordVPNTransmission:notify:vpn_back") {
		t.Fatalf("calls %q", b)
	}
}

// Every key the code can send exists in the strings file and is preloaded.
func TestDSMKeysShipped(t *testing.T) {
	strs, err := os.ReadFile("../spk/ui/texts/enu/strings")
	if err != nil {
		t.Fatal(err)
	}
	cfg, _ := os.ReadFile("../spk/ui/config")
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
	if _, err := os.Stat("../spk/conf/resource"); err == nil {
		t.Error("conf/resource: DSM refuses sysnotify for non-Synology packages")
	}
}
