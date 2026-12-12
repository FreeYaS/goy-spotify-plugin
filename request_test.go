package main

import (
	"context"
	"encoding/json"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRequestGroundingDoesNotInventArtist(t *testing.T) {
	cases := []struct{ source, proposal, kind, wantKind, wantQuery string }{
		{"Включи Снежный берег", "Invented Artist", "artist", "artist", "снежный берег"},
		{"Включи плейлист Вечерние огни", "Other Playlist", "playlist", "playlist", "вечерние огни"},
		{"Включи жанр джаз", "Wrong", "genre", "genre", "джаз"},
		{"Включи мои любимые треки", "Wrong", "artist", "favorites", ""},
		{"Включи треки из избранного.", "", "favorites", "favorites", ""},
		{"Включи песню Северный ветер группы Пример", "Wrong Artist", "artist", "track", "Wrong Artist"},
	}
	for _, tt := range cases {
		c, e := normalizeRequest(goyplugin.MediaCommand{Action: "play", Source: tt.source, Query: tt.proposal, Kind: tt.kind}, "")
		if e != nil || c.Kind != tt.wantKind || c.Query != tt.wantQuery {
			t.Fatalf("%q: %+v %v", tt.source, c, e)
		}
	}
	c, e := normalizeRequest(goyplugin.MediaCommand{Action: "play", Source: "Ещё одну его песню", Query: "Wrong"}, "Current Artist")
	if e != nil || c.Kind != "artist" || c.Query != "Current Artist" || c.Source != "" {
		t.Fatal(c, e)
	}
}
func TestSpokenArtistKeepsGroundedSpelling(t *testing.T) {
	for _, tc := range []struct{ source, proposal, want string }{
		{"Включи джастис.", "Justice", "Justice"},
		{"Включи группу Джастис", "Justice", "Justice"},
		{"Включи Тиесто", "Tiësto", "Tiësto"},
		{"Включи Диджей Снейк", "DJ Snake", "DJ Snake"},
		{"Включи квин.", "Queen", "Queen"},
		{"Включи Джей Зи", "Jay-Z", "Jay-Z"},
		{"Включи Кэш", "Cash", "Cash"},
		{"Включи джастис.", "Justin Bieber", "джастис"},
		{"Включи Джордж Майкл", "George Michael", "George Michael"},
		{"Включи Майкл Джексон", "Michael Jackson", "Michael Jackson"},
		{"Включи Найтвиш", "Nightwish", "Nightwish"},
		{"Включи квин.", "IOWA", "квин"},
		{"Включи квин.", "MitiS", "квин"},
		{"Включи квин.", "The Beatles", "квин"},
		{"Включи квин.", "Queeniband Freddie Mercury", "квин"},
		{"Включи группу Куин", "Queen", "Queen"},
		{"Включи Ю Ту", "U2", "U2"},
		{"Включи Ай Си Ди Си", "AC/DC", "AC/DC"},
		{"Включи Кэш", "Tiesto", "кэш"},
		{"Включи Битлз.", "The Beatles", "The Beatles"},
		{"Включ Битлз.", "Битлз", "Битлз"},
		{"Включ Битлз.", "The Beatles", "The Beatles"},
		{"Включай Кино.", "Kino", "Kino"},
		{"Нет, Битлз.", "The Beatles", "The Beatles"},
		{"Нет, Битлз.", "Битлз", "Битлз"},
		{"Включи группу Битлз", "The Beatles", "The Beatles"},
		{"Включи Битлз", "IOWA", "битлз"},
		{"Включи Митлз.", "MitiS", "митлз"},
		{"Включи Роллинг Стоунз", "The Rolling Stones", "The Rolling Stones"},
		{"Включи группу Кино", "Kino", "Kino"},
	} {
		c, err := normalizeRequest(goyplugin.MediaCommand{Action: "play", Kind: "artist", Source: tc.source, Query: tc.proposal}, "")
		if err != nil || c.Kind != "artist" || c.Query != tc.want || !groundedArtistEvidence(c.Source, c.Query, "") {
			t.Errorf("%q / %q → %q %q, err=%v", tc.source, tc.proposal, c.Kind, c.Query, err)
		}
	}
}

func TestPlayAcceptedWithoutWaitingForSessionAndNewCommandCancelsIt(t *testing.T) {
	a := testApp(t)
	a.mu.Lock()
	start := time.Now()
	if e := a.command(context.Background(), goyplugin.MediaCommand{Action: "play", Query: "first"}); e != nil {
		t.Fatal(e)
	}
	if time.Since(start) > 100*time.Millisecond {
		t.Fatal("play blocked on session lock")
	}
	a.operationMu.Lock()
	firstCancel := a.operationCancel
	oldSeq := a.operationSeq
	a.operationMu.Unlock()
	if firstCancel == nil {
		t.Fatal("missing cancellation")
	}
	if e := a.command(context.Background(), goyplugin.MediaCommand{Action: "play", Query: "second"}); e != nil {
		t.Fatal(e)
	}
	a.operationMu.Lock()
	newSeq := a.operationSeq
	a.operationMu.Unlock()
	if newSeq <= oldSeq {
		t.Fatal("commands not ordered")
	}
	a.cancelOperation()
	a.mu.Unlock()
	a.operationWG.Wait()
}
func TestConnectReusesPendingState(t *testing.T) {
	a := testApp(t)
	a.token = token{}
	one, e := a.service(context.Background(), goyplugin.ServiceRequest{Action: "connect", Origin: "http://127.0.0.1:18080"})
	if e != nil {
		t.Fatal(e)
	}
	two, e := a.service(context.Background(), goyplugin.ServiceRequest{Action: "connect", Origin: "http://127.0.0.1:18080"})
	if e != nil {
		t.Fatal(e)
	}
	if one.(goyplugin.ServiceStatus).URL != two.(goyplugin.ServiceStatus).URL {
		t.Fatal("pending OAuth restarted")
	}
	_, e = a.service(context.Background(), goyplugin.ServiceRequest{Action: "connect", Origin: "http://127.0.0.1:18081"})
	if e == nil || !strings.Contains(e.Error(), "другой панели") {
		t.Fatal("second browser replaced pending login", e)
	}
}

func TestServiceReadyRequiresActualPlayer(t *testing.T) {
	a := testApp(t)
	testPlaybackBinding(t, a, "test-user")
	result, err := a.service(context.Background(), goyplugin.ServiceRequest{Action: "status"})
	if err != nil {
		t.Fatal(err)
	}
	if result.(goyplugin.ServiceStatus).Ready {
		t.Fatal("saved binding without player reported ready")
	}
	a.receiver = &receiver{}
	result, err = a.service(context.Background(), goyplugin.ServiceRequest{Action: "status"})
	if err != nil || !result.(goyplugin.ServiceStatus).Ready {
		t.Fatal("configured player not ready", err)
	}
}
func TestManualReturnForPhoneAndLocalCallback(t *testing.T) {
	a := testApp(t)
	if !a.manualLogin("http://192.168.3.19:8080", "http://127.0.0.1:18080/api/services/spotify/callback") {
		t.Fatal("phone cannot receive loopback callback")
	}
	if a.manualLogin("http://127.0.0.1:18080", "http://127.0.0.1:18080/api/services/spotify/callback") {
		t.Fatal("local panel callback should return automatically")
	}
	if a.manualLogin("http://192.168.3.19:8080", "https://bridge.example/callback") {
		t.Fatal("hosted bridge should return automatically")
	}
}

func TestSavedInactiveSoloistIsReadyWithoutTakingOverPhone(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	if err := os.MkdirAll(a.soloistData(), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(a.soloistRuntime(), "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(a.soloistRuntime(), "bin", "soloist"), []byte("fixture"), 0700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(playbackBinding{User: "owner", Device: a.deviceName(), DeviceID: "saved-native"})
	if err := os.WriteFile(a.bindingPath(), b, 0600); err != nil {
		t.Fatal(err)
	}
	a.soloist = &soloistReceiver{events: soloistEvents{loggedIn: true, deviceID: "saved-native", state: map[string]json.RawMessage{}}}
	result, err := a.service(context.Background(), goyplugin.ServiceRequest{Action: "status"})
	if err != nil || !result.(goyplugin.ServiceStatus).Ready {
		t.Fatal("valid standby login not ready", err)
	}
	if a.soloist.events.ownerOK.Load() || a.soloist.events.active || a.outputAllowed.Load() {
		t.Fatal("status activated a device or opened audio gate")
	}
	a.soloist.events.deviceID = "different-native"
	result, err = a.service(context.Background(), goyplugin.ServiceRequest{Action: "status"})
	if err != nil || result.(goyplugin.ServiceStatus).Ready {
		t.Fatal("wrong native id accepted", err)
	}
}

func TestGenericMusicRequestsKeepEmptySearchAndNamedSongsStaySpecific(t *testing.T) {
	for _, source := range []string{"Включи музыку", "Включ музыку", "Включай музыку", "Алиса, просто включи музыку пожалуйста", "Поставь что-нибудь", "Включи какую-нибудь музыку"} {
		c, e := normalizeRequest(goyplugin.MediaCommand{Action: "play", Source: source, Query: "model proposal", Kind: "track"}, "")
		if e != nil || c.Query != "" || c.Kind != "" || c.Source != "" {
			t.Fatal("generic request became a song search", source, c, e)
		}
	}
	for _, source := range []string{"Включи песню Музыка", "Включи плейлист Музыка", "Включи Музыка группы Пример"} {
		if genericMusicRequest(source) {
			t.Fatal("named request treated as generic", source)
		}
	}
}

func TestConversationalSongReferenceUsesResolvedDialogQuery(t *testing.T) {
	for _, source := range []string{"Включи её", "Поставь этот трек", "Включи эту песню пожалуйста", "Включи его"} {
		c, err := normalizeRequest(goyplugin.MediaCommand{Action: "play", Source: source, Query: "Discussed Song Actual Artist"}, "")
		if err != nil || c.Source != "" || c.Query != "Discussed Song Actual Artist" || c.Kind != "track" {
			t.Fatal(source, c, err)
		}
	}
	for _, source := range []string{"Включи её влюбленные глаза", "Включи этот трек группы Пример", "Включи песню Девочка"} {
		c, err := normalizeRequest(goyplugin.MediaCommand{Action: "play", Source: source, Query: "Invented Historical Artist"}, "")
		if err != nil || c.Source != source {
			t.Fatal("named request delegated to history", source, c, err)
		}
	}
	if _, err := normalizeRequest(goyplugin.MediaCommand{Action: "play", Source: "Включи её", Query: "её"}, ""); err == nil {
		t.Fatal("pronoun searched as a title")
	}
}
func TestSpotifySpokenConfirmation(t *testing.T) {
	a := testApp(t)
	hit := likedTest("Смерти больше нет", "IC3PEAK", "a")
	a.library = indexLibrary([]savedSong{hit})
	a.heardTurn = 1
	a.heardText = "Включи айспик."
	a.heardAt = time.Now()
	out, err := a.findMusicTool(t.Context(), json.RawMessage(`{"query":"айспик"}`))
	if err != nil || !strings.Contains(out, hit.Artists[0].URI) {
		t.Fatal(out, err)
	}
	a.heardTurn++
	c, choice, err := a.prepareCommand(goyplugin.MediaCommand{Action: "play", Source: "Включи.", Kind: "artist", Query: "IC3PEAK"})
	if err != nil || c.Query != "IC3PEAK" || c.Kind != "artist" || c.Source != "" {
		t.Fatalf("%+v %v", c, err)
	}
	body, err := catalogPlayback(choice)
	if err != nil || body.(map[string]any)["context_uri"] != hit.Artists[0].URI || body.(map[string]any)["expected_artist"] != "IC3PEAK" {
		t.Fatal(body, err)
	}
	if _, _, err = a.prepareCommand(goyplugin.MediaCommand{Action: "play", Source: "Включи.", Kind: "artist", Query: "IC3PEAK"}); err == nil {
		t.Fatal("reused a consumed confirmation")
	}
}
func TestSpotifyConfirmationBoundaries(t *testing.T) {
	for _, tc := range []string{"expired", "another turn", "mismatch", "question", "lookup outside dialog", "same turn"} {
		t.Run(tc, func(t *testing.T) {
			a := testApp(t)
			a.library = indexLibrary([]savedSong{likedTest("Left Hand Free", "alt-J", "c")})
			if tc != "lookup outside dialog" {
				a.heardText = "Включи Аль-Джей"
				a.heardAt = time.Now()
				a.heardTurn = 1
			}
			if _, err := a.findMusicTool(t.Context(), json.RawMessage(`{"query":"alt-J"}`)); err != nil {
				t.Fatal(err)
			}
			c := goyplugin.MediaCommand{Action: "play", Source: "Включи.", Kind: "artist", Query: "alt-J"}
			if tc != "same turn" {
				a.heardTurn++
			}
			switch tc {
			case "expired":
				a.searchAt = time.Now().Add(-time.Minute)
				a.queryMemory.At = a.searchAt
			case "another turn":
				a.heardTurn++
			case "mismatch":
				c.Query = "Eldzhey"
			case "question":
				c.Source = "Включи?"
			}
			if _, _, err := a.prepareCommand(c); err != errTrackUnclear {
				t.Fatal("unexpected confirmation", err)
			}
		})
	}
}
