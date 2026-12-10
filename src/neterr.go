package main

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"syscall"
)

// reachErr says in plain words why name (Jellyfin, Radarr…) couldn't be
// reached, instead of Go's "Get \"…\": dial tcp: lookup … no such host".
func reachErr(name string, err error) error {
	host := ""
	var ue *url.Error
	if errors.As(err, &ue) {
		if u, perr := url.Parse(ue.URL); perr == nil {
			host = u.Host
		}
	}
	hostname := host
	if h, _, e := net.SplitHostPort(host); e == nil {
		hostname = h
	}
	var dnsErr *net.DNSError
	var certErr *x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	switch {
	case strings.HasSuffix(strings.ToLower(hostname), ".quickconnect.to"):
		return fmt.Errorf("couldn't reach %s at %s: QuickConnect addresses don't work for this. Use the NAS's own address and %s's port, like http://<NAS address>:%s", name, host, name, map[string]string{"Radarr": "7878", "Sonarr": "8989", "Jellyfin": "8096", "Prowlarr": "9696", "Jackett": "9117"}[name])
	case errors.As(err, &dnsErr):
		return fmt.Errorf("couldn't find %s: check %s's address", dnsErr.Name, name)
	case errors.Is(err, syscall.ECONNREFUSED):
		return fmt.Errorf("%s refused the connection: is %s running, and on that port?", host, name)
	case errors.Is(err, os.ErrDeadlineExceeded) || isTimeout(err):
		return fmt.Errorf("no answer from %s: check %s's address, and that it's running", host, name)
	case errors.As(err, &certErr) || errors.As(err, &hostErr):
		return fmt.Errorf("%s's HTTPS certificate isn't trusted: use its http:// address on your network", name)
	case errors.Is(err, syscall.EHOSTUNREACH) || errors.Is(err, syscall.ENETUNREACH):
		return fmt.Errorf("can't reach %s from the NAS: check %s's address", host, name)
	}
	return fmt.Errorf("couldn't reach %s: %v", name, err)
}

func isTimeout(err error) bool {
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}
