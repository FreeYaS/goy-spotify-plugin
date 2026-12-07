package main

import (
	"context"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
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
