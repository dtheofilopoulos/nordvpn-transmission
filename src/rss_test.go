package main

import "testing"

func TestParseRSS(t *testing.T) {
	b := []byte(`<?xml version="1.0" encoding="ISO-8859-1"?><rss xmlns:torrent="http://xmlns.ezrss.it/0.1/"><channel>
<item><title>Show S01E01 1080p</title><link>https://x/page</link><guid>a1</guid>
<torrent:magnetURI>magnet:?xt=urn:btih:AAA</torrent:magnetURI><pubDate>Tue, 08 Dec 2026 10:00:00 +0000</pubDate></item>
<item><title>Show S01E02 720p</title><enclosure url="https://x/2.torrent" type="application/x-bittorrent"/></item>
<item><title>Magnet link</title><link>magnet:?xt=urn:btih:CCC</link></item>
</channel></rss>`)
	it, err := parseFeed(b)
	if err != nil || len(it) != 3 {
		t.Fatal(err, it)
	}
	if it[0].Link != "magnet:?xt=urn:btih:AAA" || it[0].GUID != "a1" || it[0].Date.IsZero() {
		t.Error(it[0])
	}
	if it[1].Link != "https://x/2.torrent" || it[1].GUID != "https://x/2.torrent" {
		t.Error(it[1])
	}
	if it[2].Link != "magnet:?xt=urn:btih:CCC" {
		t.Error(it[2])
	}
}

func TestParseAtom(t *testing.T) {
	b := []byte(`<feed xmlns="http://www.w3.org/2005/Atom"><entry><title>One</title><id>u1</id>
<link rel="alternate" href="https://x/p"/><link rel="enclosure" type="application/x-bittorrent" href="https://x/1.torrent"/>
<updated>2026-12-08T10:00:00Z</updated></entry></feed>`)
	it, err := parseFeed(b)
	if err != nil || len(it) != 1 || it[0].Link != "https://x/1.torrent" || it[0].GUID != "u1" {
		t.Fatal(err, it)
	}
	if _, err := parseFeed([]byte("not xml")); err == nil {
		t.Error("garbage parsed")
	}
}

func TestFeedMatch(t *testing.T) {
	cases := []struct {
		inc, exc, title string
		want            bool
	}{
		{"", "", "anything", true},
		{"show 1080p", "", "The Show S01E01 1080p WEB", true},
		{"show 1080p", "", "The Show S01E01 720p", false},
		{"show", "720p hdcam", "Show 720p", false},
		{"show", "720p hdcam", "Show HDCAM", false},
		{"show", "720p hdcam", "Show 1080p", true},
		{`/s\d+e\d+/`, "", "x S02E10 y", true},
		{`/s\d+e\d+/`, `/^re/`, "x REPACK S02E10", true},
		{`/s\d+e\d+/`, `/repack/`, "S02E10 REPACK", false},
	}
	for _, c := range cases {
		got, err := Feed{Include: c.inc, Exclude: c.exc}.matches(c.title)
		if err != nil || got != c.want {
			t.Errorf("%q/%q on %q = %v %v", c.inc, c.exc, c.title, got, err)
		}
	}
	if _, err := (Feed{Include: "/[/"}).matches("x"); err == nil {
		t.Error("bad regexp accepted")
	}
}

func TestValidFeed(t *testing.T) {
	f := Feed{ID: "a1", URL: "https://example.com/rss"}
	if err := validFeed(&f); err != nil || f.Name != "example.com" || f.Interval != 15 {
		t.Error(err, f)
	}
	for _, bad := range []Feed{{ID: "A!", URL: "https://x/"}, {ID: "a", URL: "ftp://x/"}, {ID: "a", URL: "https://x/", DownloadDir: "rel"}, {ID: "a", URL: "https://x/", Interval: 2}} {
		if validFeed(&bad) == nil {
			t.Error("accepted", bad)
		}
	}
}
