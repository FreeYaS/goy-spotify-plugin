package main

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

func TestLibraryExplicitArtist(t *testing.T) {
	for _, raw := range []string{"Включи трек Invisible от Duran Duran.", "Включи Invisible от Duran Duran"} {
		title, artist := trackRequest(raw)
		cmd, err := normalizeRequest(goyplugin.MediaCommand{Action: "play", Kind: "artist", Query: "Invisible", Source: raw}, "")
		if title != "invisible" || artist != "duran duran" || err != nil || cmd.Kind != "track" {
			t.Errorf("%q: %s / %s / %s", raw, title, artist, cmd.Kind)
		}
	}
	for _, raw := range []string{`Включи трек BB's Theme (From "Death Stranding" Score) от Ludvig Forssell`, `Включи трек «Письмо от мамы» от Пример`} {
		title, artist := trackRequest(raw)
		if artist != "ludvig forssell" && artist != "пример" {
			t.Fatal(title, artist)
		}
	}
	if title, artist := trackRequest("Включи песню «Письмо от мамы»"); title != "письмо от мамы" || artist != "" {
		t.Fatal(title, artist)
	}
}

func likedTest(title, artist, id string) savedSong {
	return savedSong{Name: title, URI: "spotify:track:" + strings.Repeat(id, 22), Artists: []credit{{Name: artist, URI: "spotify:artist:" + strings.Repeat(id, 22)}}}
}
func TestLibraryLocal(t *testing.T) {
	a := testApp(t)
	hit := likedTest("INVISIBLE", "Duran Duran", "a")
	a.library = indexLibrary([]savedSong{hit, likedTest("Invisible (Live)", "Other", "b"), likedTest("Radio Ga Ga", "Queen", "c")})
	for _, src := range []string{"Включи трек Invisible", "Включи Invisible", "Включи песню Инвизибл", "Включи Invisible от Duran Duran"} {
		c, err := a.findCatalog(t.Context(), "Unrelated", src, false)
		if err != nil || c.Item.URI != hit.URI || c.Kind != "track" {
			t.Fatal(src, c, err)
		}
	}
	c, err := a.findCatalog(t.Context(), "Queen", "", true)
	if err != nil || c.Item.Name != "Queen" || c.Kind != "artist" {
		t.Fatal(c, err)
	}
	for _, src := range []string{"Включи Invisible", "Включи группу Invisible"} {
		cmd, err := a.musicRequest(goyplugin.MediaCommand{Action: "play", Source: src, Query: "Invisible", Kind: "artist"})
		if err != nil || (src == "Включи Invisible") != (cmd.Kind == "track") {
			t.Fatal(cmd, err)
		}
	}
}
func TestLikedNumericTitleBeforeCatalogArtist(t *testing.T) {
	for _, kind := range []string{"", "track", "artist"} {
		t.Run("kind="+kind, func(t *testing.T) {
			a, r := recallApp(t)
			hit := likedTest("Windows98", "frutiger dillon", "a")
			a.library = indexLibrary([]savedSong{likedTest("Windows To Reality", "saveroom", "b"), hit, likedTest("Windows", "AWOLNATION", "c")})
			cmd := goyplugin.MediaCommand{Action: "play", Source: "Включи Windows 98.", Query: "Windows 98", Kind: kind}
			if err := a.commandLocked(t.Context(), cmd); err != nil || len(r.URIs) != 1 || r.URIs[0] != hit.URI || r.ContextURI != "" {
				t.Fatal(err, r.nativeCommand)
			}
		})
	}
}
func TestNumericTitleBoundaries(t *testing.T) {
	l := indexLibrary([]savedSong{likedTest("Windows98", "A", "a"), likedTest("Windows 98", "B", "b"), likedTest("Track 12", "C", "c"), likedTest("AB12", "D", "d"), likedTest("Chapter1 2", "E", "e")})
	for _, tc := range []struct{ q, want string }{{"Windows 98", "Windows 98"}, {"Windows98", "Windows98"}, {"Track12", "Track 12"}, {"AB 12", "AB12"}, {"A B 12", ""}, {"AB 1 2", ""}, {"Chapter 1 2", ""}, {"Windows 99", ""}} {
		c, err := l.lookup(tc.q, "", false, false)
		if err != nil || c.Item.Name != tc.want {
			t.Error(tc.q, c.Item.Name, err)
		}
	}
	if c, err := l.lookup("AB 12", "Wrong", false, false); err != nil || c.Kind != "" {
		t.Fatal(c, err)
	}
	if c, err := l.lookup("AB 12", "", true, true); err != nil || c.Kind != "" {
		t.Fatal(c, err)
	}
}
func TestLibraryConstraints(t *testing.T) {
	a := testApp(t)
	first := likedTest("INVISIBLE", "Duran Duran", "a")
	second := likedTest("Invisible", "Other", "b")
	a.library = indexLibrary([]savedSong{first, second})
	if _, err := a.findCatalog(t.Context(), "", "Включи трек Invisible", false); err == nil || !strings.Contains(err.Error(), "Duran Duran") {
		t.Fatal(err)
	}
	c, err := a.findCatalog(t.Context(), "", "Включи Invisible от Other", false)
	if err != nil || c.Item.URI != second.URI {
		t.Fatal(c, err)
	}
	a.library = indexLibrary([]savedSong{first})
	n := 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		n++
		if r.URL.Query().Get("type") != "track" {
			t.Fatal(r.URL)
		}
		raw, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []item{song("Invisible", "Other", "b"), song("Invisible", "Duran Duran", "a"), song("Signal", "Other", "c"), song("Signal", "Duran Duran", "d")}}})
		return response(200, string(raw)), nil
	})
	for _, tc := range []struct{ q, id string }{{"Включи Invisible от Other", "b"}, {"Включи трек Signal", "d"}} {
		c, err := a.findCatalog(t.Context(), "", tc.q, false)
		if err != nil || !strings.HasSuffix(c.Item.URI, tc.id) {
			t.Fatal(tc, c, err)
		}
	}
	if n != 2 {
		t.Fatal(n)
	}
}
func TestSpokenCorrectionBeforeSearchAndPlay(t *testing.T) {
	a := testApp(t)
	a.library = indexLibrary([]savedSong{likedTest("Left Hand Free", "alt-J", "a"), likedTest("Неправильно", "Other", "b")})
	for _, src := range []string{"Нет, неправильно, Alt J.", "Нет не то, Alt J", "Нет, я имел в виду Alt J", "Нет, неверно, включи Alt J"} {
		cmd, err := a.musicRequest(goyplugin.MediaCommand{Action: "play", Source: src, Query: "Alt-J", Kind: "artist"})
		if err != nil || cmd.Kind != "artist" || !strings.EqualFold(cmd.Query, "alt-J") {
			t.Errorf("%q: %+v %v", src, cmd, err)
			continue
		}
		c, err := a.findCatalog(t.Context(), "Alt J Дерек Поп", src, false)
		if err != nil || c.Item.Name != "alt-J" || c.Kind != "artist" {
			t.Errorf("%q: %+v %v", src, c, err)
		}
	}
	for _, src := range []string{"Нет, неправильно.", "Нет, не то"} {
		if _, err := a.musicRequest(goyplugin.MediaCommand{Action: "play", Source: src, Query: "Alt-J", Kind: "artist"}); err == nil {
			t.Errorf("empty correction %q", src)
		}
	}
	c, err := a.findCatalog(t.Context(), "", "Включи трек Неправильно", false)
	if err != nil || c.Item.Name != "Неправильно" {
		t.Fatal(c, err)
	}
}
func TestKnownArtistPronunciation(t *testing.T) {
	a := testApp(t)
	a.library = indexLibrary([]savedSong{likedTest("Left Hand Free", "alt-J", "a"), likedTest("АЙСПИК", "Other", "b"), likedTest("Signal", "Other", "d")})
	a.taste = indexLibrary([]savedSong{likedTest("Смерти больше нет", "IC3PEAK", "c"), likedTest("Night", "Signal", "e")})
	a.taste.weights = map[string]int{}
	for _, tc := range []struct{ source, proposal, kind, want string }{
		{"Включи Аль-Джей.", "Eldzhey", "artist", "alt-J"},
		{"Включи Альт Джей", "Eldzhey", "artist", "alt-J"},
		{"Включи айспик.", "АЙСПИК Маленький ярче, Nikitsunami", "", "IC3PEAK"},
		{"Включи группу Айс Пик", "АЙСПИК", "track", "IC3PEAK"},
		{"Нет, неправильно, Alt J.", "Eldzhey", "artist", "alt-J"},
		{"Включи Signal", "Signal", "track", "Signal"},
	} {
		cmd, err := a.musicRequest(goyplugin.MediaCommand{Action: "play", Source: tc.source, Query: tc.proposal, Kind: tc.kind})
		if err != nil || cmd.Kind != "artist" || cmd.Query != tc.want || !groundedArtistEvidence(cmd.Source, cmd.Query, "") {
			t.Errorf("%q command: %+v %v", tc.source, cmd, err)
			continue
		}
		for _, artistOnly := range []bool{false, true} {
			proposal, src := tc.proposal, tc.source
			if artistOnly {
				proposal, src = cmd.Query, ""
			}
			c, err := a.findCatalog(t.Context(), proposal, src, artistOnly)
			if err != nil || c.Kind != "artist" || c.Item.Name != tc.want {
				t.Errorf("%q search: %+v %v", tc.source, c, err)
			}
		}
	}
	for _, src := range []string{"Включи трек айспик", "Включи айспик от Other", "Включи песню Signal"} {
		c, err := a.findCatalog(t.Context(), "IC3PEAK", src, false)
		if err != nil || c.Kind != "track" || c.Item.Artists[0].Name != "Other" {
			t.Fatal(src, c, err)
		}
	}
	cmd, err := a.musicRequest(goyplugin.MediaCommand{Action: "play", Source: "Включи Элджей", Kind: "artist", Query: "Eldzhey"})
	if err != nil || cmd.Query != "Eldzhey" {
		t.Fatal(cmd, err)
	}
	a.taste.addArtist(credit{Name: "Icepeak", URI: "spotify:artist:" + strings.Repeat("f", 22)})
	if _, err := a.findCatalog(t.Context(), "", "Включи айспик", false); err != errTrackUnclear {
		t.Fatal("same pronunciation", err)
	}
}
func TestArtistPronunciationAfterUnlike(t *testing.T) {
	a := testApp(t)
	one, two := likedTest("A", "IC3PEAK", "a"), likedTest("B", "IC3PEAK", "b")
	two.Artists = one.Artists
	a.library = indexLibrary([]savedSong{one, two})
	a.libraryLike(item{URI: a.library.songs[0].URI}, false)
	if c, err := a.personalArtist("айспик"); err != nil || c.Item.Name != "IC3PEAK" {
		t.Fatal(c, err)
	}
	a.libraryLike(item{URI: a.library.songs[0].URI}, false)
	if len(a.library.spoken) != 0 {
		t.Fatal("stale aliases", a.library.spoken)
	}
}
func TestSpokenArtistAcrossScripts(t *testing.T) {
	a := testApp(t)
	hit := likedTest("Run Boy Run", "Woodkid", "w")
	a.library = indexLibrary([]savedSong{hit, likedTest("Song", "Westwood", "c")})
	for _, tc := range []struct{ source, proposal, want string }{
		{"Включи Вудкит.", "Вудкит", "Woodkid"}, {"Включи Вудкид", "Woodkid", "Woodkid"},
		{"Включи Вуд Кит", "Вуд Кит", "Woodkid"}, {"Включи группу Вест-вуд", "Вест-вуд", "Westwood"},
	} {
		cmd, known, err := a.prepareCommand(goyplugin.MediaCommand{Action: "play", Source: tc.source, Query: tc.proposal, Kind: "artist"})
		if err != nil || known.Kind != "" || cmd.Kind != "artist" || cmd.Query != tc.want || !groundedArtistEvidence(cmd.Source, cmd.Query, "") {
			t.Errorf("%q command: %+v err=%v score=%.3f", tc.source, cmd, err, artistScore(tc.proposal, tc.want))
			continue
		}
		body, err := a.resolve(t.Context(), cmd.Query, cmd.Kind)
		if err != nil || body.(map[string]any)["expected_artist"] != tc.want {
			t.Fatal(tc, body, err)
		}
		c, err := a.findCatalog(t.Context(), tc.proposal, tc.source, false)
		if err != nil || c.Kind != "artist" || c.Item.Name != tc.want || c.Route != "library" {
			t.Fatal(tc, c, err)
		}
	}
	a.library = indexLibrary([]savedSong{hit, likedTest("Вудкит", "Other", "b")})
	c, err := a.findCatalog(t.Context(), "Woodkid", "Включи трек Вудкит", false)
	if err != nil || c.Kind != "track" {
		t.Fatal(c, err)
	}
	a.taste = indexLibrary([]savedSong{likedTest("Other", "Voodkit", "e")})
	if _, err := a.personalArtist("вудкит"); err != errTrackUnclear {
		t.Error("ambiguous pronunciation was not rejected", err)
	}
}
