package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
)

func TestShuffleCapabilitiesOldAndNewHost(t *testing.T) {
	a := testApp(t)
	if slices.Contains(a.mediaCapabilities(), "shuffle") {
		t.Fatal("old host received unknown action")
	}
	a.p.MediaActions = []string{"play", "shuffle", "unshuffle"}
	if !slices.Contains(a.mediaCapabilities(), "shuffle") || !slices.Contains(a.mediaCapabilities(), "unshuffle") {
		t.Fatal("new host missing shuffle")
	}
}

func TestSoloistShuffleEventsAndConfirmation(t *testing.T) {
	for _, confirm := range []bool{true, false} {
		t.Run(fmt.Sprint(confirm), func(t *testing.T) {
			a := testApp(t)
			a.useSoloist = true
			a.soloist = &soloistReceiver{}
			s := &a.soloist.events
			commands := make(chan map[string]any, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				c, err := websocket.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer c.CloseNow()
				wsjson.Write(r.Context(), c, map[string]any{"type": "auth_state", "logged_in": true, "is_active": true})
				wsjson.Write(r.Context(), c, map[string]any{"type": "playback_state", "status": "paused", "is_active": true, "options": map[string]bool{"shuffle": false}, "item": map[string]string{"uri": "spotify:track:original"}, "position": map[string]int{"position_ms": 45000}})
				for {
					var in map[string]any
					if wsjson.Read(r.Context(), c, &in) != nil {
						return
					}
					commands <- in
					wsjson.Write(r.Context(), c, map[string]any{"type": "command_result", "command": in["command"]})
					if confirm {
						wsjson.Write(r.Context(), c, map[string]any{"type": "options_changed", "options": map[string]any{"shuffle": in["enabled"]}})
					}
				}
			}))
			u, _ := url.Parse(server.URL)
			if err := os.MkdirAll(a.soloistData(), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(a.soloistData(), "ws.port"), []byte(u.Port()), 0600); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			done := make(chan struct{})
			go func() { defer close(done); a.soloistEventLoop(ctx, s) }()
			t.Cleanup(func() { cancel(); <-done; server.Close() })
			for {
				logged, active, p := s.snapshot()
				if logged && active && p.Item.URI != "" {
					break
				}
				if !waitSoloist(ctx, time.Millisecond) {
					t.Fatal("no initial state")
				}
			}
			// An unverified owner cannot send even a shuffle command.
			if err := a.commandLocked(ctx, goyplugin.MediaCommand{Action: "shuffle"}); err == nil {
				t.Fatal("owner check bypassed")
			}
			s.ownerOK.Store(true)
			control, stop := context.WithTimeout(ctx, 150*time.Millisecond)
			defer stop()
			err := a.commandLocked(control, goyplugin.MediaCommand{Action: "shuffle"})
			if (err == nil) != confirm {
				t.Fatalf("ack alone treated as confirmation: %v", err)
			}
			if !confirm {
				if a.last.Shuffle != nil {
					t.Fatal("unconfirmed state reported")
				}
				return
			}
			// Repeated 'on' is idempotent; only the eventual 'off' is sent.
			if err = a.commandLocked(ctx, goyplugin.MediaCommand{Action: "shuffle"}); err != nil {
				t.Fatal(err)
			}
			if err = a.commandLocked(ctx, goyplugin.MediaCommand{Action: "unshuffle"}); err != nil {
				t.Fatal(err)
			}
			for _, enabled := range []bool{true, false} {
				in := <-commands
				if in["command"] != "set_shuffle" || in["enabled"] != enabled {
					t.Fatalf("unexpected playback command: %v", in)
				}
			}
			if len(commands) != 0 {
				t.Fatal("repeat changed queue")
			}
			_, _, p := s.snapshot()
			if p.Playing || p.Item.URI != "spotify:track:original" || p.Progress != 45000 || p.Shuffle == nil || *p.Shuffle {
				t.Fatalf("playback changed: %+v", p)
			}
		})
	}
}

func TestLegacyShuffleTargetsLocalDeviceAndConfirmsState(t *testing.T) {
	for _, scenario := range []string{"change", "already on", "phone active", "unconfirmed", "rejected"} {
		t.Run(scenario, func(t *testing.T) {
			a := testApp(t)
			on := scenario == "already on"
			mutations := 0
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v1/me/player/devices":
					return response(200, `{"devices":[{"id":"phone","name":"Phone"},{"id":"local","name":"goy Spotify"}]}`), nil
				case "/v1/me/player":
					if r.Method != "GET" {
						t.Fatal("playback activated or reloaded")
					}
					id := "local"
					if scenario == "phone active" {
						id = "phone"
					}
					return response(200, fmt.Sprintf(`{"device":{"id":%q},"shuffle_state":%t,"item":{"uri":"spotify:track:original"},"progress_ms":45000}`, id, on)), nil
				case "/v1/me/player/shuffle":
					if r.Method != "PUT" || r.URL.Query().Get("device_id") != "local" || r.URL.Query().Get("state") != "true" {
						t.Fatalf("wrong target: %s %s", r.Method, r.URL)
					}
					mutations++
					if scenario == "rejected" {
						return response(403, ""), nil
					}
					if scenario != "unconfirmed" {
						on = true
					}
					return response(204, ""), nil
				}
				t.Fatalf("unexpected request: %s %s", r.Method, r.URL)
				return nil, nil
			})
			err := a.commandLocked(context.Background(), goyplugin.MediaCommand{Action: "shuffle"})
			wantOK := scenario == "change" || scenario == "already on"
			if (err == nil) != wantOK {
				t.Fatalf("scenario %s: %v", scenario, err)
			}
			if scenario == "phone active" || scenario == "already on" {
				if mutations != 0 {
					t.Fatal("unnecessary mutation")
				}
			} else if mutations != 1 {
				t.Fatal("mutation retried")
			}
			if wantOK && (a.last.Shuffle == nil || !*a.last.Shuffle) {
				t.Fatal("confirmed state missing")
			}
			if !wantOK && a.last.Shuffle != nil {
				t.Fatal("failure reported success")
			}
		})
	}
}

func TestSoloistShuffleStateUnknownIsNotOff(t *testing.T) {
	s := &soloistEvents{state: map[string]json.RawMessage{}}
	_, _, p := s.snapshot()
	if p.Shuffle != nil {
		t.Fatal("unknown became false")
	}
	s.state["options"] = json.RawMessage(`{"shuffle":false}`)
	_, _, p = s.snapshot()
	if p.Shuffle == nil || *p.Shuffle {
		t.Fatal("explicit false missing")
	}
}

func TestAdvertisedQueueWithoutShuffleRejectsImmediately(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	a.soloist = &soloistReceiver{}
	a.p.MediaActions = []string{"shuffle", "unshuffle"}
	s := &a.soloist.events
	s.ownerOK.Store(true)
	s.setActionsLocked(json.RawMessage(`{"pause":{},"seek":{}}`))
	if slices.Contains(a.mediaCapabilities(), "shuffle") {
		t.Fatal("unsupported shuffle exposed")
	}
	start := time.Now()
	err := a.setShuffle(context.Background(), true)
	if err == nil || time.Since(start) > time.Second {
		t.Fatal("unsupported shuffle waited", err)
	}
	s.setActionsLocked(json.RawMessage(`{"shuffle":{}}`))
	if !slices.Contains(a.mediaCapabilities(), "shuffle") {
		t.Fatal("available shuffle hidden")
	}
}
func TestDisconnectedShuffleCannotUseOldOptions(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	a.soloist = &soloistReceiver{}
	s := &a.soloist.events
	s.loggedIn, s.active = true, true
	s.ownerOK.Store(true)
	s.state = map[string]json.RawMessage{"options": json.RawMessage(`{"shuffle":true}`), "item": json.RawMessage(`{"uri":"spotify:track:old"}`)}
	if err := a.setShuffle(t.Context(), true); err == nil || a.last.Shuffle != nil {
		t.Fatal("cached state accepted after disconnect")
	}
}
