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
		{"Включи Снежный берег", "Invented Artist", "artist", "track", "Invented Artist"},
		{"Включи плейлист Вечерние огни", "Other Playlist", "playlist", "playlist", "вечерние огни"},
		{"Включи жанр джаз", "Wrong", "genre", "genre", "джаз"},
		{"Включи мои любимые треки", "Wrong", "artist", "favorites", ""},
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
	for _, source := range []string{"Включи музыку", "Алиса, просто включи музыку пожалуйста", "Поставь что-нибудь", "Включи какую-нибудь музыку"} {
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
