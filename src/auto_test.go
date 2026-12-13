package main

import "testing"

func TestCleanupPreview(t *testing.T) {
	list := []trTorrent{
		{ID: 1, Name: "done high ratio", PercentDone: 1, UploadRatio: 2.5, Status: 6, Labels: []string{"TV"}},
		{ID: 2, Name: "done low ratio", PercentDone: 1, UploadRatio: 0.3, Status: 6, Labels: []string{"TV"}},
		{ID: 3, Name: "downloading", PercentDone: 0.5, LeftUntilDone: 10, UploadRatio: 9, Status: 4, Labels: []string{"TV"}},
		{ID: 4, Name: "old movie", PercentDone: 1, SecondsSeeding: 40 * 86400, Status: 6, Labels: []string{"Movies"}},
		{ID: 5, Name: "verifying", PercentDone: 1, UploadRatio: 5, Status: 2},
	}
	e := &autoEngine{}
	rules := AutoConfig{Cleanup: []CleanRule{{Label: "tv", Ratio: 2}, {Label: "Movies", Days: 30, DeleteData: true}}}
	got := e.cleanRound(nil, rules, list, true)
	ids := map[int]bool{}
	for _, g := range got {
		ids[g["id"].(int)] = true
	}
	if len(got) != 2 || !ids[1] || !ids[4] {
		t.Fatalf("would remove %v, want 1 and 4", got)
	}
	for _, g := range got {
		if g["id"].(int) == 4 && g["delete_data"] != true {
			t.Error("rule's delete_data lost")
		}
	}
}

func TestValidAuto(t *testing.T) {
	ok := AutoConfig{Sort: []SortRule{{" Movies ", "/volume1/video/Movies"}}, Cleanup: []CleanRule{{Ratio: 2}}, JellyURL: "http://192.168.1.10:8096/", Guard: "slow", SearchKind: "prowlarr", SearchURL: "http://192.168.1.10:9696"}
	if err := validAuto(&ok); err != nil || ok.Sort[0].Label != "Movies" || ok.JellyURL != "http://192.168.1.10:8096" {
		t.Fatal(err, ok)
	}
	for _, bad := range []AutoConfig{
		{Sort: []SortRule{{"Movies", "relative/path"}}},
		{Cleanup: []CleanRule{{Label: "x"}}},
		{JellyURL: "192.168.1.10:8096"},
		{Guard: "stop"},
		{SearchKind: "sonarr"},
	} {
		b := bad
		if validAuto(&b) == nil {
			t.Error("accepted", bad)
		}
	}
}

func TestSummaryHuman(t *testing.T) {
	if human(90) != "1 min" || human(3*3600+120) != "3 h 2 min" || human(3*86400) != "3 days" || speed(2*1048576) != "2.0 MB/s" {
		t.Error(human(90), human(3*3600+120), human(3*86400), speed(2*1048576))
	}
}

// A cross-seed shares its files with the original: removing one of them
// with its files would take them from the other.
func TestCleanupKeepsSharedFiles(t *testing.T) {
	list := []trTorrent{
		{ID: 1, Name: "Film", DownloadDir: "/volume1/dl", PercentDone: 1, SecondsSeeding: 40 * 86400, Status: 6},
		{ID: 2, Name: "Film", DownloadDir: "/volume1/dl/", PercentDone: 1, SecondsSeeding: 2 * 86400, Status: 6, Labels: []string{"cross-seed"}},
		{ID: 3, Name: "Other", DownloadDir: "/volume1/dl", PercentDone: 1, SecondsSeeding: 40 * 86400, Status: 6},
	}
	got := (&autoEngine{}).cleanRound(nil, AutoConfig{Cleanup: []CleanRule{{Days: 30, DeleteData: true}}}, list, true)
	for _, g := range got {
		switch g["id"].(int) {
		case 1:
			if g["delete_data"] != false {
				t.Error("shared files would be deleted")
			}
		case 3:
			if g["delete_data"] != true {
				t.Error("files of an unshared torrent kept")
			}
		}
	}
	if len(got) != 2 {
		t.Fatal(got)
	}
}

func TestTopNames(t *testing.T) {
	tr := trFull{trTorrent: trTorrent{Name: "Show: S1"}, Files: []trFile{{Name: "Show_ S1/ep_1.mkv"}, {Name: "Show_ S1/ep_2.mkv"}}}
	got := topNames(tr)
	if len(got) != 2 || got[0] != "Show: S1" || got[1] != "Show_ S1" {
		t.Fatal(got)
	}
}

// Both sharers removed in one round: the last one takes the files.
func TestCleanupLastSharerTakesFiles(t *testing.T) {
	list := []trTorrent{
		{ID: 1, Name: "Film", DownloadDir: "/volume1/dl", PercentDone: 1, SecondsSeeding: 40 * 86400, Status: 6},
		{ID: 2, Name: "Film", DownloadDir: "/volume1/dl", PercentDone: 1, SecondsSeeding: 40 * 86400, Status: 6},
	}
	got := (&autoEngine{}).cleanRound(nil, AutoConfig{Cleanup: []CleanRule{{Days: 30, DeleteData: true}}}, list, true)
	if len(got) != 2 || got[0]["delete_data"] != false || got[1]["delete_data"] != true {
		t.Fatal(got)
	}
}
