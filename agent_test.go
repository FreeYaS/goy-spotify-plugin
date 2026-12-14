package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

func askAgent(t *testing.T, a *app, args string) []agentHit {
	t.Helper()
	s, err := a.searchTool(t.Context(), json.RawMessage(args))
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Context struct {
			Results []agentHit `json:"results"`
		} `json:"goy_context"`
	}
	if json.Unmarshal([]byte(s), &v) != nil {
		t.Fatal(s)
	}
	return v.Context.Results
}
func TestAgentSelectLiked(t *testing.T) {
	a, r := recallApp(t)
	hit := likedTest("Windows98", "frutiger dillon", "a")
	hit.Artists = append(hit.Artists, credit{Name: "Gregory Dillon"})
	a.library = indexLibrary([]savedSong{likedTest("Windows To Reality", "saveroom", "b"), hit, likedTest("Windows", "AWOLNATION", "c")})
	a.taste = indexLibrary([]savedSong{likedTest("Windows 98", "Other", "d")})
	for _, q := range []string{`{"query":"Windows 98"}`, `{"query":"Windows 98","scope":"liked","artist":"Gregory Dillon","type":"track"}`} {
		list := askAgent(t, a, q)
		if len(list) != 1 || list[0].Name != "Windows98" || list[0].ID == "" || !list[0].Liked {
			t.Fatal(list)
		}
		c := goyplugin.MediaCommand{Action: "play", Kind: "result", Query: list[0].ID, Source: "Нет, не этот, давай другой из моих любимых."}
		if err := a.commandLocked(t.Context(), c); err != nil || len(r.URIs) != 1 || r.URIs[0] != hit.URI || r.ContextURI != "" {
			t.Fatal(err, r.nativeCommand)
		}
	}
	for _, q := range []string{`{"query":"Windows 99","scope":"liked"}`, `{"query":"Windows98","artist":"Other","scope":"liked"}`} {
		if got := askAgent(t, a, q); len(got) != 0 {
			t.Fatal(got)
		}
	}
}
func TestAgentSpokenTitle(t *testing.T) {
	a, r := recallApp(t)
	hit := likedTest("She Works Out Too Much", "MGMT", "a")
	a.library = indexLibrary([]savedSong{likedTest("She Works at the Store", "Other", "b"), hit, likedTest("Windows99", "Other", "c"), likedTest("Удивительная история", "Band", "d")})
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/search" {
			t.Fatal(req.URL)
		}
		return response(200, `{}`), nil
	})
	for _, q := range []string{"SheWorks out too much", "Works out too much", "she works", "She Works Out To Much", "She Works Out Too M uch", "She Wroks Out Too Much"} {
		got := askAgent(t, a, `{"type":"track","query":"`+q+`"}`)
		if len(got) == 0 || got[0].Name != hit.Name || !got[0].Liked || r.Action != "" {
			t.Errorf("%q: %v", q, got)
			continue
		}
		if c, err := a.selectedChoice(got[0].ID); err != nil || c.Item.URI != hit.URI {
			t.Fatal(err, c)
		}
	}
	if got := askAgent(t, a, `{"scope":"liked","query":"Удивителная история"}`); len(got) != 1 {
		t.Error(got)
	}
	for _, q := range []string{"windows 98", "it", "she work", "works out too much 2"} {
		if got := askAgent(t, a, `{"scope":"liked","query":"`+q+`"}`); len(got) != 0 {
			t.Errorf("%q: %v", q, got)
		}
	}
}

func TestAgentAutoPartialTitleChecksCatalog(t *testing.T) {
	a, r := recallApp(t)
	a.library = indexLibrary([]savedSong{likedTest("Hello Goodbye", "The Beatles", "a")})
	requests := 0
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Path != "/v1/search" || req.URL.Query().Get("q") != "Hello" {
			t.Fatal(req.URL)
		}
		data, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []savedSong{likedTest("Hello", "Adele", "b")}}})
		return response(200, string(data)), nil
	})
	if got := askAgent(t, a, `{"query":"Hello","limit":1}`); len(got) != 1 || got[0].Name != "Hello" || requests != 1 || r.Action != "" {
		t.Fatalf("expected exact catalog hit without playback: %v, requests=%d, action=%q", got, requests, r.Action)
	}
	for _, q := range []string{`{"query":"Hello","scope":"liked"}`, `{"query":"Hello Goodbye"}`} {
		if got := askAgent(t, a, q); len(got) != 1 || got[0].Name != "Hello Goodbye" || requests != 1 {
			t.Fatal(q, got, requests)
		}
	}
}

func TestAgentAutoExactCatalogEditionBeatsPartialLikedTitle(t *testing.T) {
	a := testApp(t)
	a.library = indexLibrary([]savedSong{likedTest("Hello (Acoustic) Reprise", "Adele", "a")})
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/search" || req.URL.Query().Get("q") != "Hello (Acoustic)" {
			t.Fatal(req.URL)
		}
		data, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []savedSong{
			likedTest("Hello", "Adele", "b"), likedTest("Hello (Acoustic)", "Adele", "c"),
		}}})
		return response(200, string(data)), nil
	})
	for _, scope := range []string{"auto", "catalog"} {
		t.Run(scope, func(t *testing.T) {
			got := askAgent(t, a, `{"scope":"`+scope+`","query":"Hello (Acoustic)","limit":1}`)
			if len(got) != 1 || got[0].Name != "Hello (Acoustic)" || got[0].Liked {
				t.Fatalf("expected the exact catalog edition: %v", got)
			}
		})
	}
}

func TestAgentTitleArtistAndRank(t *testing.T) {
	a := testApp(t)
	hit := likedTest("She Works Out Too Much", "MGMT", "b")
	cover := likedTest(hit.Name, "Other", "a")
	weak := likedTest("She Works Out Too Much Live Remix", "Other", "c")
	a.library = indexLibrary([]savedSong{weak, cover, hit, likedTest("Hotel California", "Eagles", "d"), likedTest("The Eagles Are Coming", "Band", "e")})
	a.taste = indexLibrary([]savedSong{weak, hit, likedTest("California", "Elsewhere", "f")})
	a.taste.weights = map[string]int{weak.URI: 4, hit.URI: 3}
	for _, q := range []string{"MGMT SheWorks out too much", "She Works MGMT", "MGMT works out too much", "She works", "Works out too much"} {
		got := askAgent(t, a, `{"query":"`+q+`","scope":"liked","limit":1}`)
		if len(got) != 1 || got[0].Artist != "MGMT" {
			t.Errorf("%q: %v", q, got)
		}
	}
	for _, q := range []string{`{"query":"works out too much","artist":"Other","scope":"liked"}`, `{"query":"works out too much","artist":"Missing","scope":"liked"}`} {
		got := askAgent(t, a, q)
		if strings.Contains(q, "Missing") && len(got) != 0 || strings.Contains(q, "Other") && (len(got) == 0 || got[0].Artist != "Other") {
			t.Fatal(got)
		}
	}
	if got := askAgent(t, a, `{"query":"Eagles","limit":1}`); len(got) != 1 || got[0].Type != "artist" {
		t.Errorf("partial title hid exact artist: %v", got)
	}
	if got := askAgent(t, a, `{"query":"California","limit":1}`); len(got) != 1 || got[0].Name != "California" {
		t.Errorf("partial title hid exact song: %v", got)
	}
}

func TestAgentPlaylistTitleSearch(t *testing.T) {
	a, r := recallApp(t)
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/me/playlists" {
			t.Fatal(req.URL)
		}
		return response(200, `{"items":[
 {"name":"Night Drive","uri":"spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa","items":{"total":0}},
 {"name":"My Night Drive Mix","uri":"spotify:playlist:bbbbbbbbbbbbbbbbbbbbbb"},
 {"name":"Night Drive","uri":"spotify:playlist:cccccccccccccccccccccc"},
 {"name":"My Top Songs 2025","uri":"spotify:playlist:dddddddddddddddddddddd"}
 ]}`), nil
	})
	for _, q := range []string{"nightdrive", "Night Drvie", "night drive", "drive", "nig ht drive"} {
		got := askAgent(t, a, `{"query":"`+q+`","type":"playlist","limit":1}`)
		if len(got) != 1 || got[0].Name != "Night Drive" || r.Action != "" {
			t.Errorf("%q: %v", q, got)
			continue
		}
		if c, err := a.selectedChoice(got[0].ID); err != nil || c.Item.URI != "spotify:playlist:cccccccccccccccccccccc" {
			t.Fatal(c, err)
		}
	}
	if got := askAgent(t, a, `{"type":"playlist","query":"My Top Songs 2026"}`); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestAgentCatalogFragmentWithArtist(t *testing.T) {
	a := testApp(t)
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		data, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []savedSong{likedTest("She Works Out Too Much", "Cover Band", "a"), likedTest("She Works Out Too Much", "MGMT", "b"), likedTest("She Is Gone", "MGMT", "c")}}})
		return response(200, string(data)), nil
	})
	got := askAgent(t, a, `{"scope":"catalog","query":"she works","artist":"MGMT"}`)
	if len(got) != 1 || got[0].Artist != "MGMT" || got[0].Name != "She Works Out Too Much" {
		t.Fatal(got)
	}
}

func TestAgentChoiceLifecycle(t *testing.T) {
	a, r := recallApp(t)
	a.library = indexLibrary([]savedSong{likedTest("Genesis", "Other", "a"), likedTest("Genesis", "Justice", "b")})
	const q = `{"query":"Genesis","scope":"liked"}`
	got := askAgent(t, a, q)
	if len(got) != 2 || got[0].ID == got[1].ID || r.Action != "" {
		t.Fatal(got)
	}
	play := func(id string) error {
		return a.commandLocked(t.Context(), goyplugin.MediaCommand{Action: "play", Kind: "result", Query: id, Source: "А давай-ка лучше вторую"})
	}
	if play("invented") == nil || r.Action != "" {
		t.Fatal("played unknown id")
	}
	if err := play(got[1].ID); err != nil || r.URIs[0] != a.library.songs[1].URI {
		t.Fatal(err, r.nativeCommand)
	}
	fresh := askAgent(t, a, q)
	if play(got[0].ID) == nil {
		t.Fatal("stale selection")
	}
	a.selection.at = time.Now().Add(-10 * time.Minute)
	if play(fresh[0].ID) == nil {
		t.Fatal("expired id")
	}
	fresh = askAgent(t, a, q)
	a.clearCatalogContext()
	if play(fresh[0].ID) == nil {
		t.Fatal("id survived account change")
	}
}
func TestAgentLikedDurationAndPerformer(t *testing.T) {
	a := testApp(t)
	var songs []savedSong
	for i, d := range []int{56000, 48000, 51000, 27000, 93000, 9000, 11000} {
		s := likedTest(fmt.Sprint(i), "Queen", string(rune('a'+i)))
		s.Duration = d
		songs = append(songs, s)
	}
	songs = append(songs, likedTest("Cover", "Other", "x"))
	a.library = indexLibrary(songs)
	got := askAgent(t, a, `{"scope":"liked","artist":"Queen","sort":"shortest","limit":2}`)
	if len(got) != 2 || got[0].Duration != 9000 || got[1].Duration != 11000 {
		t.Fatal(got)
	}
	a.library.songs[0].Duration = 0
	if _, err := a.searchTool(t.Context(), json.RawMessage(`{"scope":"liked","artist":"Queen","sort":"longest"}`)); err == nil {
		t.Fatal("claimed a global maximum with missing durations")
	}
}
func TestAgentCatalogCorrectsPerformer(t *testing.T) {
	a, r := recallApp(t)
	n := 0
	const title = "With a Little Help From My Friends"
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		n++
		if req.URL.Path != "/v1/search" || req.URL.Query().Get("type") != "track" || req.URL.Query().Get("q") != title+" The Beatles" {
			t.Fatal(req.URL)
		}
		data, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []savedSong{likedTest(title, "Sérgio Mendes", "a"), likedTest(title, "The Beatles", "b"), likedTest("Yesterday", "The Beatles", "c")}}})
		return response(200, string(data)), nil
	})
	a.heardText = "Нет, это не тот исполнитель, я имел в виду Битлз"
	a.heardAt = time.Now()
	hits := askAgent(t, a, `{"scope":"catalog","query":"With a Little Help From My Friends","artist":"The Beatles","type":"track"}`)
	if len(hits) != 1 || hits[0].Artist != "The Beatles" || r.Action != "" {
		t.Fatal(hits, r.nativeCommand)
	}
	if err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Kind: "result", Query: hits[0].ID, Action: "play"}); err != nil || len(r.URIs) != 1 || r.URIs[0] != likedTest("", "", "b").URI || n != 1 {
		t.Fatal(err, n, r.nativeCommand)
	}
}
func TestAgentNoUnrelatedCatalogSong(t *testing.T) {
	a := testApp(t)
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		data, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []savedSong{likedTest("Windows", "AWOLNATION", "a"), likedTest("Windows 99", "Other", "b")}}})
		return response(200, string(data)), nil
	})
	if hits := askAgent(t, a, `{"scope":"catalog","query":"Windows 98","type":"track"}`); len(hits) != 0 {
		t.Fatal(hits)
	}
}

func TestAgentCatalogCombinedTitleAndNumericArtist(t *testing.T) {
	a := testApp(t)
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/search" {
			t.Fatal(req.URL)
		}
		data, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []savedSong{
			likedTest("One", "Other", "a"), likedTest("One", "U2", "b"),
			likedTest("Windows 99", "U2", "c"), likedTest("Windows 98", "U2", "d"),
		}}})
		return response(200, string(data)), nil
	})
	for _, tc := range []struct{ query, title string }{
		{"One U2", "One"},
		{"U2 One", "One"},
		{"Windows 98 U2", "Windows 98"},
	} {
		got := askAgent(t, a, `{"scope":"catalog","query":"`+tc.query+`","type":"track"}`)
		if len(got) != 1 || got[0].Name != tc.title || got[0].Artist != "U2" {
			t.Errorf("%q: %v", tc.query, got)
		}
	}
}

func TestAgentCatalogLiteralTitleBeforeArtistSplit(t *testing.T) {
	split := likedTest("One", "U2", "a")
	literal := likedTest("One U2", "Other", "b")
	edition := likedTest("One U2 (Acoustic)", "Other", "c")
	for _, tc := range []struct {
		name          string
		rows          []savedSong
		title, artist string
	}{
		{"split first", []savedSong{split, literal}, "One U2", "Other"},
		{"literal first", []savedSong{literal, split}, "One U2", "Other"},
		{"edition last", []savedSong{split, edition}, "One", "U2"},
		{"edition first", []savedSong{edition, split}, "One", "U2"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testApp(t)
			a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != "/v1/search" || req.URL.Query().Get("q") != "One U2" {
					t.Fatal(req.URL)
				}
				data, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": tc.rows}})
				return response(200, string(data)), nil
			})
			got := askAgent(t, a, `{"scope":"catalog","query":"One U2","limit":1}`)
			if len(got) != 1 || got[0].Name != tc.title || got[0].Artist != tc.artist {
				t.Fatalf("want %s by %s, got %v", tc.title, tc.artist, got)
			}
		})
	}
}

func TestAgentPersonalRanking(t *testing.T) {
	a := testApp(t)
	g, j := likedTest("Genesis", "Grimes", "a"), likedTest("Genesis", "Justice", "b")
	a.library = indexLibrary([]savedSong{g, j})
	a.taste = indexLibrary([]savedSong{g, j})
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/search" {
			t.Fatal(req.URL)
		}
		data, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []savedSong{g, j}}})
		return response(200, string(data)), nil
	})
	for _, uri := range []string{j.URI, j.Artists[0].URI} {
		a.taste.weights = map[string]int{uri: 3}
		for _, scope := range []string{"auto", "liked", "catalog"} {
			got := askAgent(t, a, `{"query":"Genesis","type":"track","limit":1,"scope":"`+scope+`"}`)
			if len(got) != 1 || got[0].Artist != "Justice" {
				t.Errorf("%s: %v", scope, got)
				continue
			}
			if got[0].Preference != "high" || !got[0].Liked {
				t.Errorf("missing signals: %+v", got[0])
			}
		}
	}
	if got := askAgent(t, a, `{"query":"Genesis","artist":"Grimes"}`); len(got) != 1 || got[0].Artist != "Grimes" {
		t.Fatal(got)
	}
	a.library = nil
	if got := askAgent(t, a, `{"query":"Genesis","type":"track","limit":1}`); len(got) != 1 || got[0].Artist != "Justice" {
		t.Fatal(got)
	}
}
func TestAgentListeningFeedback(t *testing.T) {
	a, _ := recallApp(t)
	g, j := likedTest("Genesis", "Grimes", "a"), likedTest("Genesis", "Justice", "b")
	a.library = indexLibrary([]savedSong{g, j})
	a.taste = indexLibrary([]savedSong{g})
	a.taste.weights = map[string]int{g.URI: 4}
	const q = `{"query":"Genesis","scope":"liked"}`
	got := askAgent(t, a, q)
	if len(got) != 2 || got[1].Artist != "Justice" {
		t.Fatal(got)
	}
	if err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Action: "play", Kind: "result", Query: got[1].ID}); err != nil {
		t.Fatal(err)
	}
	if first := askAgent(t, a, q)[0]; first.Artist != "Grimes" {
		t.Fatal("learned from launch alone", first)
	}
	now := time.Now()
	a.voiceProgress(playback{Playing: true, Item: song("Genesis", "Justice", "b")}, now)
	a.voiceLike(j.URI, true, now)
	got = askAgent(t, a, q)
	if len(got) != 2 || got[0].Artist != "Justice" || !got[0].PreviouslySelected {
		t.Errorf("ignored confirmed selection: %+v", got)
	}
	if first := askAgent(t, a, `{"query":"Genesis","artist":"Grimes"}`)[0]; first.Artist != "Grimes" {
		t.Fatal(first)
	}
	a.rejectPlay(now)
	a.taste.weights = map[string]int{j.URI: 4}
	got = askAgent(t, a, q)
	if len(got) != 2 || got[0].Artist != "Grimes" || !got[1].PreviouslyRejected || got[1].Preference != "low" {
		t.Errorf("ignored rejection: %v", got)
	}
	if first := askAgent(t, a, `{"query":"Genesis","artist":"Justice"}`)[0]; first.Artist != "Justice" {
		t.Fatal(first)
	}
	a.voice.Entries[0].At = now.Add(-181 * 24 * time.Hour).Unix()
	if first := askAgent(t, a, q)[0]; first.Artist != "Justice" {
		t.Fatal("expired vote", first)
	}
}
func TestAgentAutoArtistAndTrack(t *testing.T) {
	a, _ := recallApp(t)
	hit := likedTest("Genesis", "Justice", "a")
	band := likedTest("Mama", "Genesis", "b")
	a.library = indexLibrary([]savedSong{band})
	a.taste = indexLibrary([]savedSong{hit})
	a.taste.weights = map[string]int{hit.URI: 4}
	got := askAgent(t, a, `{"query":"Genesis","limit":1}`)
	if len(got) != 1 || got[0].Artist != "Justice" {
		t.Errorf("ignored preference across types: %v", got)
	}
	got = askAgent(t, a, `{"query":"Genesis","type":"artist"}`)
	if len(got) != 1 || got[0].Liked || got[0].Type != "artist" {
		t.Fatal(got)
	}
	if c, err := a.selectedChoice(got[0].ID); err != nil || c.Item.URI != band.Artists[0].URI {
		t.Fatal(c, err)
	}
}
func TestAgentSDK(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	a, r := recallApp(t)
	a.library = indexLibrary([]savedSong{likedTest("Windows98", "frutiger dillon", "a")})
	c, p := net.Pipe()
	defer c.Close()
	defer p.Close()
	cleared := make(chan bool, 1)
	core := goyplugin.NewConn(c, c, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		if method == goyplugin.MList {
			return []goyplugin.PointInfo{{Name: "history.clear_choices"}}, nil
		}
		if method == goyplugin.MCall && strings.Contains(string(raw), "history.clear_choices") {
			cleared <- true
			return struct{}{}, nil
		}
		return nil, fmt.Errorf("unexpected %s", method)
	})
	a.p.OnInit = func(_ *goyplugin.Plugin) error { a.registerOptionalMedia(ctx); return nil }
	go core.Run(ctx)
	go a.p.Serve(ctx, p, p)
	var init goyplugin.InitResult
	if err := core.Call(ctx, "initialize", goyplugin.InitParams{ID: "spotify", Dir: a.p.Dir, DataDir: a.p.DataDir}, &init); err != nil {
		t.Fatal(err)
	}
	if len(init.Tools) != 1 || init.Tools[0].Name != "spotify_search" {
		t.Fatal("wrong toolset", init.Tools)
	}
	if len(init.Events) != 1 || init.Events[0] != "dialog.heard" {
		t.Error("wrong subscriptions", init.Events)
	}
	var schema struct {
		Properties map[string]struct{ Default string }
	}
	if err := json.Unmarshal(init.Tools[0].Parameters, &schema); err != nil || schema.Properties["type"].Default != "auto" || schema.Properties["scope"].Default != "auto" {
		t.Fatalf("unqualified search must advertise both auto defaults: %v %+v", err, schema.Properties)
	}
	for _, args := range []string{`{"query":"Windows 98"}`, `{"scope":"liked","query":"Windows 98"}`} {
		var out goyplugin.ToolCallResult
		if err := core.Call(ctx, goyplugin.MToolCall, goyplugin.ToolCallParams{Name: "spotify_search", Arguments: json.RawMessage(args)}, &out); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(out.Result, "Windows98") || strings.Contains(out.Result, "spotify:track:") || r.Action != "" {
			t.Fatal(out.Result, r.Action)
		}
	}
	const query = `{"scope":"liked","query":"Windows 98"}`
	hits := askAgent(t, a, query)
	if len(hits) != 1 {
		t.Fatal(hits)
	}
	a.mu.Lock()
	err := a.commandLocked(ctx, goyplugin.MediaCommand{Kind: "result", Query: hits[0].ID, Action: "play"})
	a.voiceProgress(playback{Playing: true, Item: song("Windows98", "frutiger dillon", "a")}, time.Now())
	a.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	heard := func(transcript string) {
		t.Helper()
		data, _ := json.Marshal(map[string]string{"text": transcript})
		if err := core.Call(ctx, goyplugin.MEvent, goyplugin.Event{Name: "dialog.heard", Data: data}, &struct{}{}); err != nil {
			t.Fatal(err)
		}
	}
	for _, transcript := range []string{"Нет, спасибо", "Алиса, нет, спасибо", "Алисам, нет, не это", "Алиса, нет, не это имелось в виду"} {
		heard(transcript)
		if got := askAgent(t, a, query); len(got) != 1 || got[0].PreviouslyRejected {
			t.Fatalf("ordinary dialog counted as rejection: %q, %v", transcript, got)
		}
	}
	heard("Алиса, нет, не это")
	if got := askAgent(t, a, query); len(got) != 1 || !got[0].PreviouslyRejected || got[0].Preference != "low" {
		t.Fatal("search missed rejection before the next playback update", got)
	}
	a.heardMu.Lock()
	retained := a.heardText
	a.heardMu.Unlock()
	if retained != "" {
		t.Fatal("agent retained transcript")
	}
	a.mu.Lock()
	a.clearCatalogContext()
	a.mu.Unlock()
	select {
	case <-cleared:
	case <-ctx.Done():
		t.Fatal("account change did not invalidate choices")
	}
}
func TestAgentBrowseLikedAndPersonalPlaylist(t *testing.T) {
	a, r := recallApp(t)
	a.library = indexLibrary([]savedSong{likedTest("Song", "Name", "z")})
	if list := askAgent(t, a, `{"scope":"liked","limit":1}`); len(list) != 1 || list[0].Name != "Song" {
		t.Fatal(list)
	}
	requests := 0
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Path != "/v1/me/playlists" {
			t.Fatal(req.URL)
		}
		return response(200, `{"items":[{"name":"Empty","uri":"spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa","items":{"total":0}},{"name":"Night","uri":"spotify:playlist:bbbbbbbbbbbbbbbbbbbbbb"}]}`), nil
	})
	list := askAgent(t, a, `{"type":"playlist"}`)
	if len(list) != 1 || list[0].Name != "Night" || list[0].Type != "playlist" || r.Action != "" {
		t.Fatal(list, r.Action)
	}
	if err := a.commandLocked(t.Context(), goyplugin.MediaCommand{Kind: "result", Query: list[0].ID, Action: "play"}); err != nil || r.ContextURI != "spotify:playlist:bbbbbbbbbbbbbbbbbbbbbb" || requests != 1 {
		t.Fatal(err, r.nativeCommand, requests)
	}
	if got := askAgent(t, a, `{"type":"playlist","query":"Missing"}`); len(got) != 0 {
		t.Fatal(got)
	}
}

func TestAgentPlaylistSurvivesLibraryLike(t *testing.T) {
	a, r := recallApp(t)
	a.library = indexLibrary(nil)
	requests := 0
	const playlist = "spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa"
	a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		requests++
		if req.URL.Path != "/v1/me/playlists" {
			t.Fatal(req.URL)
		}
		return response(200, `{"items":[{"name":"Night Drive","uri":"`+playlist+`"}]}`), nil
	})
	hits := askAgent(t, a, `{"type":"playlist","query":"Night Drive"}`)
	if len(hits) != 1 {
		t.Fatal(hits)
	}
	a.libraryLike(song("Song", "Artist", "a"), true)
	play := goyplugin.MediaCommand{Kind: "result", Query: hits[0].ID, Action: "play"}
	if err := a.commandLocked(t.Context(), play); err != nil || r.ContextURI != playlist || requests != 1 {
		t.Fatal(err, r.nativeCommand, requests)
	}
	if err := a.clearBinding(); err != nil {
		t.Fatal(err)
	}
	if err := a.commandLocked(t.Context(), play); err == nil {
		t.Fatal("playlist ID survived account invalidation")
	}
}
func TestSpokenSavedRecording(t *testing.T) {
	a, _ := recallApp(t)
	songs := []savedSong{likedTest("Грезы", "IC3PEAK", "a"), likedTest("Грезы", "Another Band", "b"), likedTest("Smoke 'Em Out", "Example", "c"), likedTest("Smoke & Retribution", "Flume", "d")}
	a.library = indexLibrary(songs)
	for _, tt := range []struct{ q, want string }{
		{`{"query":"Ispic Грёзы","scope":"liked"}`, "IC3PEAK"},
		{`{"query":"Грёзы","artist":"Ispic","scope":"liked"}`, "IC3PEAK"},
		{`{"query":"Грезы Айспи","scope":"liked"}`, "IC3PEAK"},
		{`{"query":"Айспид Грёзы","scope":"liked"}`, "IC3PEAK"},
		{`{"query":"Smoke him out","scope":"liked"}`, "Example"},
		{`{"query":"Смоук эм аут","scope":"liked"}`, "Example"},
		{`{"query":"Smoke him out 2","scope":"liked"}`, ""},
		{`{"query":"Грезы","artist":"Ispica Records","scope":"liked"}`, ""},
	} {
		got := askAgent(t, a, tt.q)
		if tt.want == "" && len(got) != 0 || tt.want != "" && (len(got) != 1 || got[0].Artist != tt.want) {
			t.Errorf("%s: %v", tt.q, got)
		}
	}
	a.library = indexLibrary(append(songs, likedTest("Грезы", "Ispic", "e")))
	if got := askAgent(t, a, `{"query":"Ispic Грезы","scope":"liked"}`); len(got) != 1 || got[0].Artist != "Ispic" {
		t.Fatal(got)
	}
}

func TestAgentNormalizedTitleBeforeSpokenSplit(t *testing.T) {
	a, _ := recallApp(t)
	a.library = indexLibrary([]savedSong{
		likedTest("Night 2", "Friday", "a"),
		likedTest("Friday Night2", "Example", "b"),
	})
	got := askAgent(t, a, `{"query":"Friday Night 2","scope":"liked"}`)
	if len(got) != 1 || got[0].Name != "Friday Night2" || got[0].Artist != "Example" {
		t.Fatal(got)
	}
}

func TestAgentLiteralArtistBeforeSpokenTitle(t *testing.T) {
	a := testApp(t)
	a.library = indexLibrary([]savedSong{
		likedTest("Starlight", "Muse", "a"),
		likedTest("Muse Sterlighte", "Example", "b"),
	})
	for _, query := range []string{"Muse Starlight", "Starlight Muse"} {
		got := askAgent(t, a, `{"query":"`+query+`","scope":"liked","limit":1}`)
		if len(got) != 1 || got[0].Name != "Starlight" || got[0].Artist != "Muse" {
			t.Errorf("%q: expected Starlight by Muse, got %v", query, got)
		}
	}
	a.library = indexLibrary(append(a.library.songs, likedTest("Muse Starl ight", "Example", "c")))
	if got := askAgent(t, a, `{"query":"Muse Starlight","scope":"liked","limit":1}`); len(got) != 1 || got[0].Name != "Muse Starl ight" {
		t.Errorf("expected the whole title despite misplaced spaces, got %v", got)
	}
}

func TestAgentVerifiedArtistSplit(t *testing.T) {
	short := likedTest("Starlight", "Muse", "a")
	long := likedTest("Muse", "Starlight", "b")
	other := likedTest("Other Song", "Starlight", "c")
	other.Artists = long.Artists
	longWithArticle := likedTest("Muse", "The Starlight", "b")
	longWithArticle.Artists[0].URI = long.Artists[0].URI
	withArticle := likedTest("Starlight", "The Muse", "a")
	alias := likedTest("Falling Down", "Muse", "b")
	alias.Artists[0].URI = withArticle.Artists[0].URI
	exact := likedTest("Starlight", "Muse", "c")
	exact.Artists = alias.Artists
	spaced := likedTest("Night 2", "Red Fox", "a")
	joined := likedTest("Night2", "Red Fox", "b")
	joined.Artists = spaced.Artists
	for _, tc := range []struct {
		name, by, title string
		rows            []savedSong
		want            savedSong
	}{
		{"short artist", "Muse", "Starlight", []savedSong{
			short, other, likedTest("Muse Sterlighte", "Example", "d"), likedTest("Muse", "Other", "e"),
		}, short},
		{"numeric artist and joined title number", "U2", "Starlight98", []savedSong{
			likedTest("Starlight 98", "U2", "a"), likedTest("Other Song", "Starlight98", "b"),
			likedTest("U2 Sterlighte98", "Example", "c"), likedTest("Sterlighte98 U2", "Example", "d"),
		}, likedTest("Starlight 98", "U2", "a")},
		{"digit artist and spaced title number", "2", "Starlight 98", []savedSong{
			likedTest("Starlight98", "2", "a"), likedTest("Other Song", "Starlight 98", "b"),
			likedTest("2 Sterlighte 98", "Example", "c"), likedTest("Sterlighte 98 2", "Example", "d"),
		}, likedTest("Starlight98", "2", "a")},
		{"longer artist only matches by sound", "U2", "Muse", []savedSong{
			likedTest("Muse", "U2", "a"), likedTest("U2", "Мусе", "b"), likedTest("Other Song", "Muse", "c"),
		}, likedTest("Muse", "U2", "a")},
		{"literal credit beats a transliterated credit", "Muse", "Starlight", []savedSong{
			likedTest("Starlight", "Мусе", "b"), short,
		}, short},
		{"longer verified artist after title credit miss", "Red Fox", "Night2", []savedSong{
			spaced, likedTest("Night2", "Other", "b"), likedTest("Fox Night2", "Red", "c"),
		}, spaced},
		{"literal title beats alternate number spacing", "Red Fox", "Night2", []savedSong{spaced, joined}, joined},
		{"same artist with optional article", "Muse", "Starlight", []savedSong{
			withArticle, alias, likedTest("Muse Sterlighte", "Example", "c"),
		}, withArticle},
		{"exact credit beats article variant", "Muse", "Starlight", []savedSong{withArticle, exact}, exact},
		{"exact credit beats longer article variant", "Muse", "Starlight", []savedSong{short, longWithArticle, other}, short},
		{"longer verified artist", "Muse", "Starlight", []savedSong{short, long, other}, long},
		{"ambiguous longer artist", "Muse", "Starlight", []savedSong{
			short, long, likedTest("Another Song", "Starlight", "c"),
		}, short},
		{"ambiguous short artist", "Muse", "Starlight", []savedSong{
			short, other, likedTest("Another Song", "Muse", "d"),
		}, savedSong{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testApp(t)
			a.library = indexLibrary(tc.rows)
			for _, query := range []string{tc.by + " " + tc.title, tc.title + " " + tc.by} {
				got := askAgent(t, a, `{"query":"`+query+`","scope":"liked","limit":1}`)
				if tc.want.URI == "" {
					if len(got) != 0 {
						t.Errorf("%q: expected no match for ambiguous artist, got %v", query, got)
					}
				} else if len(got) != 1 || got[0].Name != tc.want.Name || got[0].Artist != tc.want.Artists[0].Name {
					t.Errorf("%q: expected %s by %s, got %v", query, tc.want.Name, tc.want.Artists[0].Name, got)
				}
			}
		})
	}
}

func TestAgentArticleVariantRequiresMatchingArtistIdentity(t *testing.T) {
	withArticle := likedTest("Starlight", "The Muse", "a")
	alias := likedTest("Falling Down", "Muse", "b")
	alias.Artists[0].URI = withArticle.Artists[0].URI
	for _, tc := range []struct {
		name string
		rows []savedSong
	}{
		{"different artist", []savedSong{likedTest("Falling Down", "Muse", "b")}},
		{"ambiguous article variant", []savedSong{alias, likedTest("Other Song", "The Muse", "c")}},
		{"ambiguous artist", []savedSong{alias, likedTest("Other Song", "Muse", "c")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testApp(t)
			a.library = indexLibrary(append([]savedSong{withArticle, likedTest("Muse Sterlighte", "Example", "d")}, tc.rows...))
			got := askAgent(t, a, `{"query":"Muse Starlight","scope":"liked","limit":1}`)
			if len(got) != 1 || got[0].Name != "Muse Sterlighte" {
				t.Errorf("expected the whole-query match, got %v", got)
			}
		})
	}
}

func TestAgentTransliteratesAfterFilteredTitleMiss(t *testing.T) {
	a := testApp(t)
	a.library = indexLibrary([]savedSong{
		likedTest("Инвизибл 2", "Other", "a"),
		likedTest("Invisible 2", "Example", "b"),
	})
	for _, tc := range []struct{ artist, title string }{
		{"Other", "Инвизибл 2"},
		{"Example", "Invisible 2"},
	} {
		got := askAgent(t, a, `{"query":"Инвизибл2","artist":"`+tc.artist+`","scope":"liked"}`)
		if len(got) != 1 || got[0].Name != tc.title || got[0].Artist != tc.artist {
			t.Errorf("expected %s by %s, got %v", tc.title, tc.artist, got)
		}
	}
}

func TestAgentTransliteratedTitlePreservesNumberGroups(t *testing.T) {
	a := testApp(t)
	a.library = indexLibrary([]savedSong{
		likedTest("Инвизибл 12", "Other", "a"),
		likedTest("Invisible 1 2", "Example", "b"),
	})
	got := askAgent(t, a, `{"query":"Инвизибл12","artist":"Example","scope":"liked","limit":1}`)
	if len(got) != 0 {
		t.Errorf("expected no match for different number groups, got %v", got)
	}
}

func TestAgentShortestLikedFindsExactTitleDespiteTransliterationNumberMismatch(t *testing.T) {
	a := testApp(t)
	exact := likedTest("Инви зибл12", "Example", "a")
	live := likedTest("Инвизибл12 Live", "Example", "b")
	transliterated := likedTest("Invisible 1 2", "Example", "c")
	exact.Duration = 240000
	live.Duration = 180000
	transliterated.Duration = 200000
	live.Artists = exact.Artists
	transliterated.Artists = exact.Artists
	a.library = indexLibrary([]savedSong{exact, live, transliterated})

	got := askAgent(t, a, `{"query":"Инвизибл12","artist":"Example","scope":"liked","sort":"shortest","limit":1}`)
	if len(got) != 1 || got[0].Name != exact.Name {
		t.Fatalf("expected exact title %q, got %v", exact.Name, got)
	}
}

func TestAgentAutoExactCatalogBeforeSpokenTitle(t *testing.T) {
	for _, tc := range []struct{ query, saved string }{
		{"Smoke Him Out", "Smoke 'Em Out"},
		{"Инвизибл", "Invisible"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			a := testApp(t)
			a.library = indexLibrary([]savedSong{likedTest(tc.saved, "Example", "a")})
			requests := 0
			a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				requests++
				if req.URL.Path != "/v1/search" || req.URL.Query().Get("q") != tc.query {
					t.Fatal(req.URL)
				}
				data, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []savedSong{likedTest(tc.query, "Other", "b")}}})
				return response(200, string(data)), nil
			})
			if got := askAgent(t, a, `{"query":"`+tc.query+`","scope":"liked"}`); len(got) != 1 || got[0].Name != tc.saved || requests != 0 {
				t.Fatalf("expected the liked phonetic match, got %v, requests=%d", got, requests)
			}
			if got := askAgent(t, a, `{"query":"`+tc.query+`","scope":"auto","limit":1}`); len(got) != 1 || got[0].Name != tc.query || got[0].Liked || requests != 1 {
				t.Fatalf("expected exact catalog hit, got %v, requests=%d", got, requests)
			}
		})
	}
}

func TestAgentSpokenTitleAfterUnlike(t *testing.T) {
	a := testApp(t)
	a.library = indexLibrary([]savedSong{
		likedTest("Smoke 'Em Out", "Example", "a"),
		likedTest("Smoke Am Out", "Other", "b"),
	})
	const query = `{"query":"Smoke Him Out","scope":"liked"}`
	if got := askAgent(t, a, query); len(got) != 0 {
		t.Fatalf("title collision returned %v", got)
	}
	a.libraryLike(song("Smoke Am Out", "Other", "b"), false)
	if got := askAgent(t, a, query); len(got) != 1 || got[0].Name != "Smoke 'Em Out" {
		t.Errorf("expected the remaining title after unlike, got %v", got)
	}
	artistCollision := song("Other Song", "Smoke Om Out", "c")
	a.libraryLike(artistCollision, true)
	titleCollision := song("Smoke Am Out", "Other", "b")
	a.libraryLike(titleCollision, true)
	a.libraryLike(titleCollision, false)
	if got := askAgent(t, a, query); len(got) != 0 {
		t.Fatalf("remaining artist collision returned %v", got)
	}
	a.libraryLike(artistCollision, false)
	if got := askAgent(t, a, query); len(got) != 1 || got[0].Name != "Smoke 'Em Out" {
		t.Errorf("expected the remaining title after removing its colliding artist, got %v", got)
	}
}
