package main

import "testing"

// Never a crash on any feed or .torrent file.
func FuzzFeedsAndTorrents(f *testing.F) {
	f.Add([]byte(`<rss><channel><item><title>A</title><link>magnet:?xt=urn:btih:aa</link></item></channel></rss>`))
	f.Add([]byte(`d4:infod6:lengthi1e4:name1:a12:piece lengthi16384e6:pieces20:aaaaaaaaaaaaaaaaaaaaee`))
	f.Fuzz(func(t *testing.T, b []byte) {
		parseFeed(b)
		parseTorrent(b)
		infoSpan(b)
	})
}
