package main

import (
	"errors"
	"net"
	"sort"
	"sync"
	"syscall"
	"time"
)

// fastestFirst measures the response time of the five least loaded
// recommendations and puts them in order of response time (with a small
// penalty per percent of load), ahead of the rest. A server that doesn't
// answer goes after those that do. Measuring is a TCP connection attempt to
// port 443: an answer, even a refusal, takes one round trip.
func fastestFirst(list []Server) []Server {
	n := len(list)
	if n > 5 {
		n = 5
	}
	if n < 2 {
		return list
	}
	top := append([]Server(nil), list[:n]...)
	var wg sync.WaitGroup
	for i := range top {
		wg.Add(1)
		go func(s *Server) {
			defer wg.Done()
			s.ping = rtt(s.IP)
		}(&top[i])
	}
	wg.Wait()
	score := func(s Server) time.Duration {
		if s.ping <= 0 {
			return time.Hour
		}
		return s.ping + time.Duration(s.Load)*2*time.Millisecond
	}
	sort.SliceStable(top, func(i, j int) bool { return score(top[i]) < score(top[j]) })
	return append(top, list[n:]...)
}

// rtt is the best of two connection attempts, or 0 when there's no answer.
func rtt(ip string) time.Duration {
	if net.ParseIP(ip) == nil {
		return 0
	}
	best := time.Duration(0)
	for i := 0; i < 2; i++ {
		start := time.Now()
		c, err := net.DialTimeout("tcp4", net.JoinHostPort(ip, "443"), 1500*time.Millisecond)
		took := time.Since(start)
		if err == nil {
			c.Close()
		} else if !errors.Is(err, syscall.ECONNREFUSED) {
			continue // no answer at all
		}
		if best == 0 || took < best {
			best = took
		}
	}
	return best
}
