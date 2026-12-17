package main

import "testing"

func TestSameHost(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"http://192.168.1.10:7878", "https://192.168.1.10:7878", true},
		{"http://localhost:7878", "http://127.0.0.1:7878", true},
		{"http://localhost:7878", "http://127.0.0.1:8989", false},
		{"http://192.168.1.10:7878", "http://example.com:7878", false},
		{"", "http://127.0.0.1:7878", false},
	} {
		if got := sameHost(c.a, c.b); got != c.want {
			t.Errorf("sameHost(%q, %q) = %v", c.a, c.b, got)
		}
	}
}
