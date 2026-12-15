package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRuntimeRejectsTraversalAndLinks(t *testing.T) {
	for _, h := range []*tar.Header{{Name: "../escape", Mode: 0700, Size: 1}, {Name: "/escape", Mode: 0700, Size: 1}, {Name: "lib/link", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}} {
		var b bytes.Buffer
		g := gzip.NewWriter(&b)
		w := tar.NewWriter(g)
		w.WriteHeader(h)
		if h.Size > 0 {
			w.Write([]byte("x"))
		}
		w.Close()
		g.Close()
		if unpackRuntime(&b, t.TempDir()) == nil {
			t.Fatalf("unsafe member accepted: %s", h.Name)
		}
	}
}
func TestSoloistSetupStepAndIndependentBinding(t *testing.T) {
	data, err := os.ReadFile("plugin.json")
	if err != nil {
		t.Fatal(err)
	}
	var manifest struct {
		Settings []struct {
			Key     string `json:"key"`
			Type    string `json:"type"`
			Default any    `json:"default"`
		}
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, field := range manifest.Settings {
		if field.Key == "autoplay" {
			found = field.Type == "boolean" && field.Default == true
		}
	}
	if !found {
		t.Fatal("autoplay preference cannot be rendered by the panel")
	}
	a := testApp(t)
	a.useSoloist = true
	status := a.status()
	if status.NextStep != "runtime" || len(status.Wizard) != 11 {
		t.Fatal("wrong setup entry", status.NextStep, len(status.Wizard))
	}
	if err := os.MkdirAll(filepath.Join(a.soloistRuntime(), "bin"), 0700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(a.soloistRuntime(), "bin", "soloist"), []byte("test"), 0700)
	if a.status().NextStep != "key" {
		t.Fatal("missing key skipped")
	}
	a.soloistKey = "private-test-key"
	if a.status().NextStep != "player" {
		t.Fatal("missing native pairing skipped")
	}
	// Old librespot pairing must never authenticate the official player.
	os.WriteFile(filepath.Join(a.p.DataDir, "playback-binding.json"), []byte(`{"user":"test-user","device":"goy Spotify"}`), 0600)
	if a.binding().User != "" {
		t.Fatal("reused a different receiver's binding")
	}
}
func TestSilentMonitorDoesNotPassSoundVerification(t *testing.T) {
	a := testApp(t)
	a.outputAllowed.Store(true)
	w := audioActivity{Writer: io.Discard, app: a}
	w.Write(make([]byte, 3528))
	if a.audioTime.Load() != 0 {
		t.Fatal("silence counted as decoded music")
	}
	w.Write([]byte{1, 0, 2, 0})
	if a.audioTime.Load() == 0 {
		t.Fatal("music activity missing")
	}
}
func TestSoloistLocalControlsAndAtomicQueueRequireOwner(t *testing.T) {
	commands := make(chan string, 10)
	playURIs := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, e := websocket.Accept(w, r, nil)
		if e != nil {
			return
		}
		defer c.CloseNow()
		for {
			var in map[string]any
			if wsjson.Read(r.Context(), c, &in) != nil {
				return
			}
			name, _ := in["command"].(string)
			commands <- name
			if name == "play" {
				uri, _ := in["uri"].(string)
				playURIs <- uri
			}
			wsjson.Write(r.Context(), c, map[string]string{"type": "command_result", "command": name})
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, _, e := websocket.Dial(ctx, "ws"+server.URL[4:], nil)
	if e != nil {
		t.Fatal(e)
	}
	defer conn.CloseNow()
	a := testApp(t)
	a.soloist = &soloistReceiver{events: soloistEvents{conn: conn, state: map[string]json.RawMessage{}}}
	a.soloist.events.active = false
	if a.soloistCommand(ctx, nativeCommand{Action: "pause"}, nil) == nil {
		t.Fatal("unverified owner controlled")
	}
	s := &a.soloist.events
	s.ownerOK.Store(true)
	s.deviceID = "native-device"
	loads := 0
	expectedURIs := 2
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "PUT" || r.URL.Path != "/v1/me/player/play" || r.URL.Query().Get("device_id") != "native-device" {
			t.Fatal("wrong queue endpoint")
		}
		var body struct {
			URIs []string `json:"uris"`
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || len(body.URIs) != expectedURIs {
			t.Fatal("queue not replaced atomically")
		}
		loads++
		return response(204, ""), nil
	})
	go func() {
		for {
			var ev map[string]string
			if wsjson.Read(ctx, conn, &ev) != nil {
				return
			}
			s.mu.Lock()
			if ev["command"] == "activate" {
				s.active = true
			}
			if s.pending != nil && ev["command"] == s.pendingName {
				select {
				case s.pending <- true:
				default:
				}
			}
			s.mu.Unlock()
		}
	}()
	if e = a.soloistCommand(ctx, nativeCommand{Action: "play", URIs: []string{"spotify:track:6dOtVTDdiauQNBQEDOtlAB", "spotify:track:6dOtVTDdiauQNBQEDOtlAC"}}, nil); e != nil {
		t.Fatal(e)
	}
	if loads != 1 {
		t.Fatal("queue load missing")
	}
	if cmd := <-commands; cmd != "activate" {
		t.Fatal("inactive native session not activated", cmd)
	}
	select {
	case cmd := <-commands:
		t.Fatal("unexpected queue append", cmd)
	default:
	}
	// Single-track requests retain Spotify's native seed context for Autoplay;
	// opting out keeps the finite Web API URI list. Multi-track loads above
	// continue to use one API request instead of adding manual queue entries.
	seed := "spotify:track:6dOtVTDdiauQNBQEDOtlAB"
	if e = a.soloistCommand(ctx, nativeCommand{Action: "play", URIs: []string{seed}}, nil); e != nil {
		t.Fatal(e)
	}
	if <-commands != "play" || <-playURIs != seed || loads != 1 {
		t.Fatal("native autoplay seed not used")
	}
	a.autoplay = false
	expectedURIs = 1
	if e = a.soloistCommand(ctx, nativeCommand{Action: "play", URIs: []string{seed}}, nil); e != nil {
		t.Fatal(e)
	}
	if loads != 2 {
		t.Fatal("autoplay opt-out did not load finite context")
	}
	a.autoplay = true
	if e = a.soloistCommand(ctx, nativeCommand{Action: "pause"}, nil); e != nil {
		t.Fatal(e)
	}
	if <-commands != "pause" {
		t.Fatal("pause missing")
	}
	// Restoring a saved login must tolerate delayed cloud activation on the
	// first command, while keeping output closed until the exact ID matches.
	a.useSoloist = true
	os.MkdirAll(a.soloistData(), 0700)
	marker, _ := json.Marshal(playbackBinding{User: "owner", Device: a.deviceName(), DeviceID: "native-device"})
	os.WriteFile(a.bindingPath(), marker, 0600)
	info := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{"deviceID": "native-device", "remoteName": a.deviceName()})
	}))
	defer info.Close()
	a.soloist.infoURL = info.URL
	s.mu.Lock()
	s.loggedIn = true
	s.active = false
	s.mu.Unlock()
	s.ownerOK.Store(false)
	reads := 0
	transfers := 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/me/player/devices":
			return response(200, `{"devices":[{"id":"native-device","name":"`+a.deviceName()+`"}]}`), nil
		case "/v1/me/player":
			if r.Method == "PUT" {
				transfers++
				return response(204, ""), nil
			}
			reads++
			if reads < 3 {
				return response(500, ""), nil
			}
			id := "other"
			if reads >= 3 {
				id = "native-device"
				s.mu.Lock()
				s.active = true
				s.mu.Unlock()
			}
			return response(200, `{"device":{"id":"`+id+`"}}`), nil
		}
		t.Fatal("unexpected restoration request")
		return nil, nil
	})
	if e = a.soloistCommand(ctx, nativeCommand{Action: "resume"}, nil); e != nil {
		t.Fatal(e)
	}
	if reads != 3 || transfers != 0 || !s.ownerOK.Load() {
		t.Fatal("saved login not restored safely")
	}
	if <-commands != "activate" || <-commands != "play" {
		t.Fatal("native recovery sequence")
	}
	// The actual wizard action must restore the same saved binding without
	// requesting another phone pairing or loading any music.
	os.MkdirAll(filepath.Join(a.soloistRuntime(), "bin"), 0700)
	os.WriteFile(filepath.Join(a.soloistRuntime(), "bin", "soloist"), []byte("test"), 0700)
	a.soloistKey = "private-test-key"
	s.ownerOK.Store(false)
	s.mu.Lock()
	s.active = false
	s.mu.Unlock()
	reads = 0
	status := a.activateSoloist(ctx, goyplugin.ServiceRequest{Step: "player"})
	if status.Pending || len(status.Checks) != 1 || !status.Checks[0].OK || !s.ownerOK.Load() {
		t.Fatal("wizard did not restore saved binding", status.Checks)
	}
	if <-commands != "activate" {
		t.Fatal("wizard did not activate locally")
	}
	select {
	case cmd := <-commands:
		t.Fatal("wizard loaded music", cmd)
	default:
	}
	s.ownerOK.Store(false)
	s.mu.Lock()
	s.loggedIn = false
	s.mu.Unlock()
	status = a.activateSoloist(ctx, goyplugin.ServiceRequest{Step: "player"})
	if !status.Pending {
		t.Fatal("wizard did not wait for cached login")
	}
}

func TestSoloistBindingWithoutActiveUserRequiresExactAccountPlayer(t *testing.T) {
	for _, currentID := range []string{"native-device", "another-device"} {
		t.Run(currentID, func(t *testing.T) {
			a := testApp(t)
			a.useSoloist = true
			a.pairUser = "account-owner"
			a.pairUntil = time.Now().Add(time.Minute)
			os.MkdirAll(a.soloistData(), 0700)
			info := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]any{"deviceID": "native-device", "remoteName": a.deviceName(), "status": 101})
			}))
			defer info.Close()
			a.soloist = &soloistReceiver{infoURL: info.URL, events: soloistEvents{loggedIn: true}}
			transfers := 0
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method == "PUT" && r.URL.Path == "/v1/me/player" {
					var v struct {
						Devices []string `json:"device_ids"`
						Play    bool     `json:"play"`
					}
					json.NewDecoder(r.Body).Decode(&v)
					if len(v.Devices) != 1 || v.Devices[0] != "native-device" || v.Play {
						t.Fatal("wrong activation")
					}
					transfers++
					return response(204, ""), nil
				}
				if r.URL.Path == "/v1/me/player" {
					return response(200, `{"device":{"id":"`+currentID+`"}}`), nil
				}
				if r.URL.Path == "/v1/me/player/devices" {
					return response(200, `{"devices":[{"id":"native-device","name":"`+a.deviceName()+`"}]}`), nil
				}
				t.Fatalf("unexpected owner request %s", r.URL.Path)
				return nil, nil
			})
			if err := a.pollSoloistPairing(context.Background()); err != nil {
				t.Fatal(err)
			}
			if a.soloist.events.ownerOK.Load() != (currentID == "native-device") {
				t.Fatal("wrong account accepted or actual account rejected")
			}
			if currentID == "native-device" && a.binding().User != "account-owner" {
				t.Fatal("owner was not persisted")
			}
			if currentID == "another-device" {
				if transfers != 1 {
					t.Fatal("saved device not activated")
				}
				if err := a.pollSoloistPairing(context.Background()); err != nil {
					t.Fatal(err)
				}
				if transfers != 1 {
					t.Fatal("activation repeated too quickly")
				}
			}

		})
	}
}

func TestFavoritesUseAccountCollectionAndAlias(t *testing.T) {
	a := testApp(t)
	testPlaybackBinding(t, a, "account-owner")
	for _, in := range []struct{ kind, query string }{{"favorites", ""}, {"playlist", "моих любимых треков"}} {
		body, err := a.resolve(context.Background(), in.query, in.kind)
		if err != nil {
			t.Fatal(err)
		}
		b, _ := json.Marshal(body)
		if string(b) != `{"context_uri":"spotify:user:account-owner:collection"}` {
			t.Fatal("favorites were confused with a catalog playlist")
		}
	}
}

func TestIdempotentQueueRetriesOnlyServerFailures(t *testing.T) {
	a := testApp(t)
	calls := 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if calls < 3 {
			return response(500, `{}`), nil
		}
		return response(204, ""), nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := a.loadSoloistQueue(ctx, "native-device", map[string]any{"uris": []string{"spotify:track:5fdNHVZHbWB1AaXk4RBGVD"}}); err != nil || calls != 3 {
		t.Fatal("transient queue failure not recovered", err, calls)
	}
	calls = 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) { calls++; return response(403, `{}`), nil })
	if a.loadSoloistQueue(ctx, "native-device", nil) == nil || calls != 1 {
		t.Fatal("access denial retried")
	}
	calls = 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) { calls++; return response(500, `{}`), nil })
	short, stop := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer stop()
	if a.loadSoloistQueue(short, "native-device", nil) == nil || calls != 1 {
		t.Fatal("cancelled load retried")
	}
}

func TestSoloistReopenCollection(t *testing.T) {
	const favorites = "spotify:user:owner:collection"
	s := &soloistEvents{loggedIn: true, active: true, state: map[string]json.RawMessage{
		"status": json.RawMessage(`"playing"`),
		"item":   json.RawMessage(`{"uri":"spotify:track:same"}`),
	}}
	s.ownerOK.Store(true)
	for _, tc := range []struct {
		wantURI, actualURI, name string
		ok                       bool
	}{
		{favorites, "spotify:playlist:internal", "Liked Songs", true},
		{favorites, favorites, "", true},
		{favorites, "spotify:playlist:other", "Other", false},
		{favorites, "spotify:album:other", "Liked Songs", false},
		{favorites, "spotify:user:other:collection", "Liked Songs", false},
		{"spotify:playlist:a", "spotify:playlist:a", "List", true},
		{"spotify:playlist:a", "spotify:playlist:b", "Liked Songs", false},
	} {
		s.state["context"] = json.RawMessage(fmt.Sprintf(`{"uri":%q,"decorations":{"identity":{"name":%q}}}`, tc.actualURI, tc.name))
		_, _, current := s.snapshot()
		cmd := nativeCommand{Action: "play", ContextURI: tc.wantURI}
		if requestedPlayback(cmd, current.Item.URI, current) != tc.ok {
			t.Errorf("unexpected confirmation for %+v", tc)
		}
	}
}

func TestSoloistIncompleteBaselineRejectsRestoration(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	a.soloist = &soloistReceiver{}
	s := &a.soloist.events
	s.loggedIn, s.active = true, true
	s.ownerOK.Store(true)
	s.state = map[string]json.RawMessage{}
	full := map[string]json.RawMessage{
		"status":  json.RawMessage(`"playing"`),
		"item":    json.RawMessage(`{"uri":"spotify:track:old"}`),
		"context": json.RawMessage(`{"uri":"spotify:playlist:old"}`),
	}
	s.applyPlaybackLocked("playback_state", full)
	s.applyPlaybackLocked("playback_state", map[string]json.RawMessage{"status": full["status"]})
	_, _, before := s.snapshot()
	s.applyPlaybackLocked("playback_state", full)
	_, _, current := s.snapshot()
	a.last.Track.URI, a.last.Track.Liked = current.Item.URI, new(bool)
	_, updates := serveStopTestPlayer(t, t.Context(), a)
	for _, uri := range []string{"spotify:playlist:new", "spotify:playlist:old"} {
		t.Run(uri, func(t *testing.T) {
			cmd := nativeCommand{Action: "play", ContextURI: uri}
			priorUpdates := len(updates)
			if uri != current.Context.URI && requestedPlayback(cmd, "", current) {
				t.Error("unknown previous item counted as a track change")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
			defer cancel()
			if err := a.awaitSoloistPlayback(ctx, cmd, before); err == nil || len(updates) != priorUpdates {
				t.Fatal("restored item confirmed playlist load")
			}
		})
	}
}

func TestSoloistPlaylistStartsFromIdleOrPaused(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	a.soloist = &soloistReceiver{}
	s := &a.soloist.events
	s.loggedIn, s.active, s.deviceID = true, true, "native"
	s.ownerOK.Store(true)
	s.state = map[string]json.RawMessage{
		"status":  json.RawMessage(`"playing"`),
		"item":    json.RawMessage(`{"uri":"spotify:track:same"}`),
		"context": json.RawMessage(`{"uri":"spotify:playlist:same"}`),
	}
	_, _, paused := s.snapshot()
	paused.Playing = false
	a.last.Track.URI, a.last.Track.Liked = paused.Item.URI, new(bool)
	serveStopTestPlayer(t, t.Context(), a)
	cmd := nativeCommand{Action: "play", ContextURI: paused.Context.URI}
	for _, before := range []playback{{}, paused} {
		if err := a.awaitSoloistPlayback(t.Context(), cmd, before); err != nil {
			t.Fatal(err)
		}
	}
	// Older receivers can confirm the context through the account player.
	delete(s.state, "context")
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/me/player" {
			t.Fatal(r.URL.Path)
		}
		return response(200, `{"device":{"id":"native"},"context":{"uri":"spotify:playlist:same"}}`), nil
	})
	if err := a.awaitSoloistPlayback(t.Context(), cmd, playback{}); err != nil {
		t.Fatal(err)
	}
}

func TestSoloistReopenRequiresFreshPlayback(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	a.soloist = &soloistReceiver{}
	s := &a.soloist.events
	s.loggedIn, s.active = true, true
	s.ownerOK.Store(true)
	s.state = map[string]json.RawMessage{
		"status":  json.RawMessage(`"playing"`),
		"item":    json.RawMessage(`{"uri":"spotify:track:same"}`),
		"context": json.RawMessage(`{"uri":"spotify:playlist:same"}`),
	}
	_, _, before := s.snapshot()
	liked := true
	a.last.Track.URI, a.last.Track.Liked = before.Item.URI, &liked
	_, updates := serveStopTestPlayer(t, t.Context(), a)
	cmd := nativeCommand{Action: "play", ContextURI: "spotify:playlist:same"}
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	if err := a.awaitSoloistPlayback(ctx, cmd, before); err == nil || len(updates) != 0 {
		t.Fatal("pre-command playback confirmed a new request")
	}
	// A get_state requested before the command can restore the old playlist.
	if !s.applyPlaybackLocked("track_changed", map[string]json.RawMessage{"item": s.state["item"]}) {
		t.Fatal("expected a state refresh")
	}
	_, _, invalidated := s.snapshot()
	if invalidated.Context.URI != "" || !invalidated.Playing || invalidated.Item.URI != before.Item.URI {
		t.Fatal("expected continuous playback with unknown context")
	}
	s.applyPlaybackLocked("playback_state", map[string]json.RawMessage{
		"context": json.RawMessage(`{"uri":"spotify:playlist:same"}`),
		"item":    s.state["item"], "status": json.RawMessage(`"playing"`), "is_active": json.RawMessage(`true`),
	})
	late, stopLate := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer stopLate()
	if err := a.awaitSoloistPlayback(late, cmd, invalidated); err == nil || len(updates) != 0 {
		t.Fatal("late get_state confirmed a same-playlist reopen")
	}
	s.startSeq++
	if err := a.awaitSoloistPlayback(t.Context(), cmd, before); err != nil {
		t.Fatal(err)
	}
	if update := <-updates; update.State != goyplugin.MediaPlaying || update.Track.URI != before.Item.URI {
		t.Fatal("new playback of the same track not published")
	}

	_, _, before = s.snapshot()
	cmd.ContextURI = "spotify:playlist:other"
	item := s.state["item"]
	next := json.RawMessage(`{"uri":"spotify:playlist:other"}`)
	refresh := s.applyPlaybackLocked("context_changed", map[string]json.RawMessage{
		"context": next, "available_actions": json.RawMessage(`[]`),
	})
	if !refresh || s.state["context"] != nil {
		t.Fatal("context change must invalidate the cached context and request get_state")
	}
	intermediate, cancelIntermediate := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancelIntermediate()
	if err := a.awaitSoloistPlayback(intermediate, cmd, before); err == nil || len(updates) != 0 {
		t.Fatal("context_changed published the previous track before playback_state")
	}
	s.applyPlaybackLocked("playback_state", map[string]json.RawMessage{"context": next})
	if _, _, partial := s.snapshot(); requestedPlayback(cmd, before.Item.URI, partial) {
		t.Fatal("incomplete playback_state confirmed the previous track")
	}
	s.applyPlaybackLocked("playback_state", map[string]json.RawMessage{
		"context": next, "item": item, "status": json.RawMessage(`"playing"`),
	})
	fresh, stop := context.WithTimeout(t.Context(), 250*time.Millisecond)
	defer stop()
	if err := a.awaitSoloistPlayback(fresh, cmd, before); err != nil {
		t.Fatal("changed playlist with continuous playback", err)
	}
	if len(updates) != 1 {
		t.Fatal("playlist switch not published")
	}
}

func TestPlaybackConfirmationRejectsPreviousTrackMetadata(t *testing.T) {
	old := playback{Playing: true, Item: song("Old Song", "Old Artist", "a")}
	target := playback{Playing: true, Item: song("Requested Song", "Requested Artist", "b")}
	track := nativeCommand{Action: "play", URIs: []string{target.Item.URI}}
	if requestedPlayback(track, old.Item.URI, old) {
		t.Fatal("old playing track confirmed new request")
	}
	if !requestedPlayback(track, old.Item.URI, target) {
		t.Fatal("requested URI not confirmed")
	}
	artist := nativeCommand{Action: "play", ContextURI: "spotify:artist:any", ExpectedArtist: "Requested Artist"}
	if requestedPlayback(artist, old.Item.URI, old) || !requestedPlayback(artist, old.Item.URI, target) {
		t.Fatal("artist metadata not grounded")
	}
	target.Playing = false
	if requestedPlayback(track, old.Item.URI, target) {
		t.Fatal("paused track confirmed as playing")
	}
}
func TestSoloistRetryAfterExit(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	done := make(chan struct{})
	close(done)
	a.soloist = &soloistReceiver{cancel: func() {}, done: done}
	if err := a.ensureReceiver(t.Context()); err == nil || a.soloist != nil {
		t.Fatal("dead receiver kept")
	}
	first := a.receiverRetryAt
	if delay := time.Until(first); delay <= 0 || delay > 5*time.Second {
		t.Fatal("first retry", delay)
	}
	if err := a.ensureReceiver(t.Context()); err == nil || a.receiverRetryAt != first {
		t.Fatal("early retry or sliding deadline")
	}
	// A process that repeatedly dies before login must not spin.
	a.receiverRetryAt = time.Now().Add(-time.Second)
	a.soloist = &soloistReceiver{cancel: func() {}, done: done}
	_ = a.ensureReceiver(t.Context())
	if delay := time.Until(a.receiverRetryAt); delay < 9*time.Second || delay > 10*time.Second {
		t.Fatal("second retry", delay)
	}
}
func TestStalledSoloistRestartsWithoutDroppingBinding(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	if err := os.MkdirAll(a.soloistData(), 0700); err != nil {
		t.Fatal(err)
	}
	marker, _ := json.Marshal(playbackBinding{User: "owner", Device: a.deviceName(), DeviceID: "native"})
	if err := os.WriteFile(a.bindingPath(), marker, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	r := &soloistReceiver{cancel: func() { close(done) }, done: done}
	a.soloist = r
	r.events.offlineSince = time.Now().Add(-time.Minute)
	a.pairUntil = time.Now().Add(time.Minute)
	if err := a.ensureReceiver(t.Context()); err != nil || a.soloist != r {
		t.Fatal("pairing interrupted")
	}
	a.pairUntil = time.Time{}
	if err := a.ensureReceiver(t.Context()); err == nil || a.soloist != nil || a.binding().DeviceID != "native" || a.receiverRetryAt.IsZero() {
		t.Fatal("stalled process not recycled safely")
	}
	a.soloist = &soloistReceiver{events: soloistEvents{loggedIn: true}}
	if err := a.ensureReceiver(t.Context()); err != nil || a.soloistBackoff != 0 {
		t.Fatal("login did not reset backoff")
	}
}

func TestStopClearsPlaybackWaitingForSoloistLogin(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	if err := os.MkdirAll(a.soloistData(), 0700); err != nil {
		t.Fatal(err)
	}
	testPlaybackBinding(t, a, "owner")
	done := make(chan struct{})
	r := &soloistReceiver{done: done, cancel: func() { close(done) }}
	a.soloist = r

	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	call, updates := serveStopTestPlayer(t, ctx, a)
	if err := call("play", "spotify:track:1234567890123456789012"); err != nil {
		t.Fatal(err)
	}
	defer func() { a.cancelOperation(); a.operationWG.Wait() }()
	for {
		r.events.mu.Lock()
		waiting := r.events.loginReady != nil
		if waiting {
			// Running receiver maintenance now would recycle the offline process.
			r.events.offlineSince = time.Now().Add(-time.Minute)
		}
		r.events.mu.Unlock()
		if waiting {
			break
		}
		if !waitSoloist(ctx, time.Millisecond) {
			t.Fatal("play never waited for login")
		}
	}
	if err := call("stop", ""); err != nil {
		t.Fatalf("stop while login is pending: %v", err)
	}
	a.operationWG.Wait()
	if a.soloist != r || !a.receiverRetryAt.IsZero() {
		t.Fatal("stop tried to recover the offline receiver")
	}
	r.events.mu.Lock()
	r.events.loggedIn = true
	r.events.loginReadyLocked()
	r.events.mu.Unlock()
	readUpdate := func() goyplugin.MediaState {
		select {
		case state := <-updates:
			return state
		case <-ctx.Done():
			t.Fatal("missing media update")
			return goyplugin.MediaState{}
		}
	}
	pending, stopped := readUpdate(), readUpdate()
	if !pending.Pending || stopped.Pending || stopped.State != goyplugin.MediaStopped || stopped.Error != "" {
		t.Fatalf("media updates: pending=%+v stopped=%+v", pending, stopped)
	}
}

func serveStopTestPlayer(t *testing.T, ctx context.Context, a *app) (func(string, string) error, <-chan goyplugin.MediaState) {
	t.Helper()
	hostSide, pluginSide := net.Pipe()
	t.Cleanup(func() { hostSide.Close(); pluginSide.Close() })
	updates := make(chan goyplugin.MediaState, 4)
	host := goyplugin.NewConn(hostSide, hostSide, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		var in struct {
			Point string
			Input goyplugin.MediaState
		}
		if err := json.Unmarshal(raw, &in); err != nil {
			return nil, err
		}
		if method != goyplugin.MCall || in.Point != "media.update" {
			t.Errorf("unexpected RPC: %s %s", method, in.Point)
			return nil, nil
		}
		updates <- in.Input
		return struct{}{}, nil
	})
	a.p.Player("spotify", a.command)
	go host.Run(ctx)
	go a.p.Serve(ctx, pluginSide, pluginSide)
	if err := host.Call(ctx, goyplugin.MInitialize, goyplugin.InitParams{ID: "spotify", Dir: a.p.Dir, DataDir: a.p.DataDir}, nil); err != nil {
		t.Fatal(err)
	}
	call := func(action, query string) error {
		return host.Call(ctx, goyplugin.MProvide, map[string]any{
			"point": "media.player",
			"input": goyplugin.MediaCommand{Player: "spotify", Action: action, Query: query},
		}, nil)
	}
	return call, updates
}

type soloistPipeUpgrade struct {
	*httptest.ResponseRecorder
	conn net.Conn
}

func (w soloistPipeUpgrade) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return w.conn, bufio.NewReadWriter(bufio.NewReader(w.conn), bufio.NewWriter(w.conn)), nil
}

func connectSoloistPipe(t *testing.T, ctx context.Context, s *soloistEvents) *websocket.Conn {
	t.Helper()
	client, server := net.Pipe()
	t.Cleanup(func() { client.Close(); server.Close() })

	var receiver *websocket.Conn
	dialer := &http.Client{Transport: roundTrip(func(req *http.Request) (*http.Response, error) {
		upgrade := soloistPipeUpgrade{httptest.NewRecorder(), server}
		var err error
		receiver, err = websocket.Accept(upgrade, req, nil)
		res := upgrade.Result()
		res.Body = client
		return res, err
	})}
	conn, _, err := websocket.Dial(ctx, "ws://soloist.test", &websocket.DialOptions{HTTPClient: dialer})
	if err != nil {
		t.Fatal(err)
	}
	s.conn = conn

	return receiver
}

func TestSoloistActivationCannotConfirmQueueLoad(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	a := testApp(t)
	a.useSoloist = true
	a.soloist = &soloistReceiver{}
	s := &a.soloist.events
	s.loggedIn, s.deviceID = true, "native"
	s.ownerOK.Store(true)
	const playlist = "spotify:playlist:1234567890123456789012"
	s.state = map[string]json.RawMessage{
		"status":  json.RawMessage(`"playing"`),
		"item":    json.RawMessage(`{"uri":"spotify:track:cached"}`),
		"context": json.RawMessage(`{"uri":"` + playlist + `"}`),
	}
	receiver := connectSoloistPipe(t, ctx, s)
	_, updates := serveStopTestPlayer(t, ctx, a)
	loaded := false
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method == "PUT" && r.URL.Path == "/v1/me/player/play" {
			loaded = true
			return response(204, ""), nil
		}
		return response(200, `[true]`), nil
	})
	go func() {
		var cmd struct{ Command string }
		if wsjson.Read(ctx, receiver, &cmd) != nil || cmd.Command != "activate" {
			return
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.active = true
		s.startSeq++
		s.pending <- true
	}()
	short, stop := context.WithTimeout(ctx, 150*time.Millisecond)
	defer stop()
	err := a.commandLocked(short, goyplugin.MediaCommand{Action: "play", Query: playlist})
	if !loaded {
		t.Fatal("missing queue load", err)
	}
	if err == nil || len(updates) != 0 {
		t.Fatal("activation confirmed cached playlist before any load effect")
	}
}

func TestStopPausesSoloistBeforePlaybackEvent(t *testing.T) {
	for _, scenario := range []string{"play acknowledged", "play awaiting acknowledgement", "queue load"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			a := testApp(t)
			a.useSoloist = true
			a.soloist = &soloistReceiver{events: soloistEvents{loggedIn: true, active: true}}
			s := &a.soloist.events
			s.ownerOK.Store(true)
			loaded := make(chan struct{}, 1)
			if scenario == "queue load" {
				a.autoplay = false
				s.deviceID = "local-speaker"
				a.httpClient.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
					if req.Method != "PUT" || req.URL.Path != "/v1/me/player/play" || req.URL.Query().Get("device_id") != s.deviceID {
						return nil, fmt.Errorf("unexpected Spotify request: %s %s", req.Method, req.URL)
					}
					loaded <- struct{}{}
					return response(204, ""), nil
				})
			}
			receiver := connectSoloistPipe(t, ctx, s)
			call, _ := serveStopTestPlayer(t, ctx, a)
			if err := call("play", "spotify:track:1234567890123456789012"); err != nil {
				t.Fatal(err)
			}
			defer func() { a.cancelOperation(); a.operationWG.Wait() }()
			if scenario == "queue load" {
				select {
				case <-loaded:
				case <-ctx.Done():
					t.Fatal("play did not load the queue")
				}
			} else {
				var cmd struct{ Command string }
				if err := wsjson.Read(ctx, receiver, &cmd); err != nil || cmd.Command != "play" {
					t.Fatalf("expected play dispatch, got %q (%v)", cmd.Command, err)
				}
			}
			if scenario == "play acknowledged" {
				s.mu.Lock()
				s.pending <- true
				s.mu.Unlock()
				s.commandMu.Lock()
				s.commandMu.Unlock()
			}
			// Keep the event snapshot idle while Stop cancels Play.
			paused := make(chan error, 1)
			go func() {
				var pause struct{ Command string }
				err := wsjson.Read(ctx, receiver, &pause)
				if err == nil && pause.Command != "pause" {
					err = fmt.Errorf("expected pause, got %q", pause.Command)
				}
				paused <- err
				if err == nil {
					s.mu.Lock()
					s.pending <- true
					s.mu.Unlock()
				}
			}()
			if err := call("stop", ""); err != nil {
				t.Fatalf("stop returned an error: %v", err)
			}
			select {
			case err := <-paused:
				if err != nil {
					t.Fatal(err)
				}
			default:
				t.Fatal("stop returned success before sending pause")
			}
		})
	}
}

func TestSavedSoloistRecoversEmptyCloudPlayer(t *testing.T) {
	for _, scenario := range []string{"idle", "login delayed", "warming", "phone", "wrong account", "lost session", "no confirmation", "late player", "late device", "unlisted", "unlisted then phone"} {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			a := testApp(t)
			a.useSoloist = true
			if err := os.MkdirAll(a.soloistData(), 0700); err != nil {
				t.Fatal(err)
			}
			marker, _ := json.Marshal(playbackBinding{User: "owner", Device: a.deviceName(), DeviceID: "native"})
			if err := os.WriteFile(a.bindingPath(), marker, 0600); err != nil {
				t.Fatal(err)
			}
			info := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]string{"deviceID": "native", "remoteName": a.deviceName()})
			}))
			defer info.Close()
			a.soloist = &soloistReceiver{infoURL: info.URL, events: soloistEvents{loggedIn: true, active: true}}
			s := &a.soloist.events
			transfers, loads, reads := 0, 0, 0
			if scenario == "login delayed" {
				s.loggedIn = false
				timer := time.AfterFunc(50*time.Millisecond, func() { s.mu.Lock(); s.loggedIn = true; s.loginReadyLocked(); s.mu.Unlock() })
				defer timer.Stop()
			}
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				switch r.Method + " " + r.URL.Path {
				case "GET /v1/me/player/devices":
					if scenario == "unlisted" || scenario == "unlisted then phone" {
						if reads > 0 && reads < 4 {
							return response(200, `{"devices":[]}`), nil
						}
						if scenario == "unlisted then phone" && reads >= 4 {
							return response(200, `{"devices":[{"id":"native","name":"`+a.deviceName()+`"},{"id":"phone","is_active":true}]}`), nil
						}
					}
					if scenario == "late device" && reads > 8 {
						return response(200, `{"devices":[{"id":"native","name":"`+a.deviceName()+`","is_active":true}]}`), nil
					}
					return response(200, `{"devices":[{"id":"native","name":"`+a.deviceName()+`","is_active":false},{"id":"phone","name":"phone","is_active":false}]}`), nil
				case "GET /v1/me":
					if scenario == "wrong account" {
						return response(200, `{"id":"other"}`), nil
					}
					return response(200, `{"id":"owner"}`), nil
				case "GET /v1/me/player":
					reads++
					if scenario == "warming" && reads <= 2 {
						return response(503, ""), nil
					}
					if scenario == "phone" {
						return response(200, `{"device":{"id":"phone"},"is_playing":true}`), nil
					}
					if scenario == "late player" && reads <= 8 {
						return response(503, ""), nil
					}
					if scenario == "late player" {
						return response(200, `{"device":{"id":"native"}}`), nil
					}
					if transfers == 0 || scenario == "no confirmation" || scenario == "late device" {
						return response(204, ""), nil
					}
					return response(200, `{"device":{"id":"native"}}`), nil
				case "PUT /v1/me/player":
					var in struct {
						IDs  []string `json:"device_ids"`
						Play *bool    `json:"play"`
					}
					if json.NewDecoder(r.Body).Decode(&in) != nil || len(in.IDs) != 1 || in.IDs[0] != "native" || in.Play == nil || *in.Play || s.ownerOK.Load() {
						t.Fatal("wrong activation")
					}
					transfers++
					if scenario == "lost session" {
						s.session++
					}
					return response(204, ""), nil
				case "PUT /v1/me/player/play":
					if r.URL.Query().Get("device_id") != "native" || !s.ownerOK.Load() {
						t.Fatal("unconfirmed load")
					}
					loads++
					return response(204, ""), nil
				}
				t.Fatal("unexpected request", r.Method, r.URL.Path)
				return nil, nil
			})
			timeout := 1200 * time.Millisecond
			if scenario == "unlisted" || scenario == "unlisted then phone" {
				timeout = 3 * time.Second
			}
			if scenario == "late player" || scenario == "late device" {
				timeout = 8 * time.Second
			}
			ctx, cancel := context.WithTimeout(t.Context(), timeout)
			defer cancel()
			err := a.soloistCommand(ctx, nativeCommand{Action: "play", ContextURI: "spotify:user:owner:collection"}, nil)
			if scenario == "idle" || scenario == "login delayed" || scenario == "warming" || scenario == "late player" || scenario == "late device" || scenario == "unlisted" {
				wantTransfers := 1
				if scenario == "late player" {
					wantTransfers = 0
				}
				if err != nil || transfers != wantTransfers || loads != 1 || !s.ownerOK.Load() {
					t.Fatal("idle recovery failed", err, transfers, loads)
				}
				return
			}
			if err == nil || loads != 0 || s.ownerOK.Load() || transfers > 1 || ((scenario == "phone" || scenario == "wrong account" || scenario == "unlisted then phone") && transfers != 0) {
				t.Fatal("unsafe activation", err, transfers, loads)
			}
			if scenario == "unlisted then phone" && reads < 4 {
				t.Fatal("gave up before the device list caught up", err, reads)
			}
		})
	}
}
func TestSoloistSnapshotOnlyPlaysLocally(t *testing.T) {
	s := soloistEvents{loggedIn: true, active: true, state: map[string]json.RawMessage{"status": json.RawMessage(`"playing"`), "item": json.RawMessage(`{"uri":"spotify:track:remote"}`)}}
	s.ownerOK.Store(true)
	for _, tc := range []struct{ logged, active, owner, want bool }{
		{true, true, true, true}, {true, false, true, false}, {false, true, true, false}, {true, true, false, false},
	} {
		s.loggedIn, s.active = tc.logged, tc.active
		s.ownerOK.Store(tc.owner)
		_, _, p := s.snapshot()
		if p.Playing != tc.want || p.Item.URI != "spotify:track:remote" {
			t.Errorf("logged=%t active=%t owner=%t: playing=%t track=%q", tc.logged, tc.active, tc.owner, p.Playing, p.Item.URI)
		}
	}
}

func TestColdSoloistRetryBudget(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	if err := os.MkdirAll(a.soloistData(), 0700); err != nil {
		t.Fatal(err)
	}
	marker, _ := json.Marshal(playbackBinding{User: "owner", Device: a.deviceName(), DeviceID: "native"})
	if err := os.WriteFile(a.bindingPath(), marker, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	r := &soloistReceiver{cancel: func() { close(done) }, done: done}
	a.soloist = r
	r.events.offlineSince = time.Now().Add(-20 * time.Second)
	if err := a.ensureReceiver(t.Context()); err != nil || a.soloist != r {
		t.Fatal("normal reconnect grace lost", err)
	}
	r.events.cold = true
	if r.events.nextCheck(time.Minute) > time.Second {
		t.Fatal("cold retry not scheduled")
	}
	if err := a.ensureReceiver(t.Context()); err != errDeviceConnecting || a.soloist != nil {
		t.Fatal("still waiting for the first stalled login", err)
	}
}

func TestLoginWaitCancelledBeforePlayback(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	if err := os.MkdirAll(a.soloistData(), 0700); err != nil {
		t.Fatal(err)
	}
	marker, _ := json.Marshal(playbackBinding{User: "owner", Device: a.deviceName(), DeviceID: "native"})
	if err := os.WriteFile(a.bindingPath(), marker, 0600); err != nil {
		t.Fatal(err)
	}
	a.soloist = &soloistReceiver{done: make(chan struct{})}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	timer := time.AfterFunc(15*time.Millisecond, cancel)
	defer timer.Stop()
	if err := a.soloistCommand(ctx, nativeCommand{Action: "play", ContextURI: "spotify:artist:demo"}, nil); err != context.Canceled {
		t.Fatal(err)
	}
	if a.soloist.events.ownerOK.Load() {
		t.Fatal("claimed ownership without login")
	}
}
