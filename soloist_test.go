package main

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"io"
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
	if a.soloistCommand(ctx, nativeCommand{Action: "pause"}) == nil {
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
	if e = a.soloistCommand(ctx, nativeCommand{Action: "play", URIs: []string{"spotify:track:6dOtVTDdiauQNBQEDOtlAB", "spotify:track:6dOtVTDdiauQNBQEDOtlAC"}}); e != nil {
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
	if e = a.soloistCommand(ctx, nativeCommand{Action: "play", URIs: []string{seed}}); e != nil {
		t.Fatal(e)
	}
	if <-commands != "play" || <-playURIs != seed || loads != 1 {
		t.Fatal("native autoplay seed not used")
	}
	a.autoplay = false
	expectedURIs = 1
	if e = a.soloistCommand(ctx, nativeCommand{Action: "play", URIs: []string{seed}}); e != nil {
		t.Fatal(e)
	}
	if loads != 2 {
		t.Fatal("autoplay opt-out did not load finite context")
	}
	a.autoplay = true
	if e = a.soloistCommand(ctx, nativeCommand{Action: "pause"}); e != nil {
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
	if e = a.soloistCommand(ctx, nativeCommand{Action: "resume"}); e != nil {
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
