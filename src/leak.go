package main

import (
	"encoding/json"
	"io"
	"net/http"
	"time"
)

// A leak test: the same questions a careful user would ask, answered by
// looking, not by trusting the status. Each check has a plain verdict.
type LeakCheck struct {
	ID     string `json:"id"` // address, sockets, killswitch, dns
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type LeakReport struct {
	OK      bool        `json:"ok"`
	Unknown bool        `json:"unknown,omitempty"` // fine as far as could be seen; the address wasn't checked
	HomeIP  string      `json:"home_ip,omitempty"` // the address of the NAS's own connection
	VPNIP   string      `json:"vpn_ip,omitempty"`  // the address Transmission is seen from
	Checks  []LeakCheck `json:"checks"`
	At      time.Time   `json:"at"`
}

// homeIP asks the same service on the NAS's own connection.
func homeIP() string {
	c := &http.Client{Timeout: 12 * time.Second}
	resp, err := c.Get(apiBase + "/helpers/ips/insights")
	if err != nil {
		return ""
	}
	defer resp.Body.Close()
	var r struct {
		IP string `json:"ip"`
	}
	_ = json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&r)
	return r.IP
}

func (d *daemon) leakTest() LeakReport {
	d.mu.Lock()
	tr, s := d.tr, d.snap
	d.mu.Unlock()
	rep := LeakReport{At: time.Now().UTC().Truncate(time.Second)}
	if !s.Enabled {
		rep.Checks = []LeakCheck{{"address", false, "The VPN is switched off, so Transmission uses your own connection."}}
		return rep
	}
	type two struct{ home, vpn string }
	ch := make(chan two, 1)
	go func() {
		h := make(chan string, 1)
		go func() { h <- homeIP() }()
		v, _ := exitCheck()
		ch <- two{<-h, v}
	}()
	ips := <-ch
	rep.HomeIP, rep.VPNIP = ips.home, ips.vpn
	switch {
	case ips.vpn == "":
		// Not a leak: with no way out through the VPN the kill switch is
		// holding Transmission back. Said plainly, and judged by the rest.
		rep.Unknown = true
		rep.Checks = append(rep.Checks, LeakCheck{"address", true, "No answer through the VPN just now (it may be reconnecting), so the address couldn't be compared. Nothing leaves while it is down. Try again in a minute."})
	case ips.home != "" && ips.home == ips.vpn:
		rep.Checks = append(rep.Checks, LeakCheck{"address", false, "Transmission is seen from your own address (" + ips.vpn + ")."})
	case ips.home == "":
		rep.Checks = append(rep.Checks, LeakCheck{"address", true, "Transmission is seen from " + ips.vpn + ". Your own address couldn't be looked up to compare."})
	default:
		rep.Checks = append(rep.Checks, LeakCheck{"address", true, "Transmission is seen from " + ips.vpn + ", not from your own address (" + ips.home + ")."})
	}
	if tr == nil {
		rep.Checks = append(rep.Checks, LeakCheck{"sockets", false, "Transmission isn't running, so its connections couldn't be checked."})
	} else if bound, why := boundToTunnel(tr.PID, tr.rpcPort()); bound {
		rep.Checks = append(rep.Checks, LeakCheck{"sockets", true, "Every connection Transmission has open for peers is on the VPN."})
	} else {
		if why == "" {
			why = "it hasn't opened its connections yet"
		}
		rep.Checks = append(rep.Checks, LeakCheck{"sockets", false, "Not all of Transmission's connections are on the VPN: " + why + "."})
	}
	if ruleExists() {
		rep.Checks = append(rep.Checks, LeakCheck{"killswitch", true, "The kill switch is in place: if the VPN drops, Transmission is cut off, not moved to your own connection."})
	} else {
		rep.Checks = append(rep.Checks, LeakCheck{"killswitch", false, "The kill switch isn't in place right now. It is put back on its own within seconds; run the test again."})
	}
	if s.UserRoute == "on" {
		rep.Checks = append(rep.Checks, LeakCheck{"dns", true, "Transmission's name lookups go through the VPN."})
	} else {
		// Not a leak of what is downloaded: stated, never counted as a failure.
		rep.Checks = append(rep.Checks, LeakCheck{"dns", true, "Name lookups (tracker names) use the NAS's own DNS here. Downloads and uploads still go through the VPN."})
	}
	rep.OK = true
	for _, c := range rep.Checks {
		rep.OK = rep.OK && c.OK
	}
	return rep
}

func (d *daemon) leakRoutes(mux *http.ServeMux, guard guardFunc) {
	mux.HandleFunc("/vpn/leak-test", guard("POST", func(w http.ResponseWriter, r *http.Request) {
		reply(w, 200, d.leakTest())
	}))
}
