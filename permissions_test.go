package main

import (
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

const newReads = "user-top-read user-read-recently-played user-follow-read"

func TestUpgradeSpotifyPermissions(t *testing.T) {
	for _, who := range []string{"owner", "other", "unavailable"} {
		t.Run(who, func(t *testing.T) {
			a := testApp(t)
			testPlaybackBinding(t, a, "owner")
			a.loadRecall("owner")
			a.library = indexLibrary([]savedSong{likedTest("Genesis", "Justice", "a")})
			for _, path := range []string{a.libraryPath(), a.recallPath()} {
				if err := os.WriteFile(path, []byte("prior"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if err := a.saveToken(a.token); err != nil {
				t.Fatal(err)
			}
			before, _ := os.ReadFile(a.tokenPath())
			origin := "http://192.168.1.3:8080"
			out, err := a.service(t.Context(), goyplugin.ServiceRequest{Action: "connect", Origin: origin})
			if err != nil {
				t.Fatal(err)
			}
			u, _ := url.Parse(out.(goyplugin.ServiceStatus).URL)
			for _, scope := range strings.Fields(newReads) {
				if !strings.Contains(" "+u.Query().Get("scope")+" ", " "+scope+" ") {
					t.Error("missing", scope)
				}
			}
			if a.status().NextStep != "authorize" {
				t.Error("no upgrade step")
			}
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/token":
					return response(200, `{"access_token":"new-test","refresh_token":"new-refresh","expires_in":3600,"scope":"`+newReads+`"}`), nil
				case "/v1/me":
					if !strings.HasSuffix(r.Header.Get("Authorization"), " new-test") {
						t.Fatal("wrong account checked")
					}
					if who == "unavailable" {
						return response(503, "{}"), nil
					}
					return response(200, `{"id":"`+who+`"}`), nil
				default:
					t.Fatal(r.URL.Path)
					return nil, nil
				}
			})
			_, err = a.service(t.Context(), goyplugin.ServiceRequest{Action: "callback", State: a.pending.state, Code: "single-use", Origin: origin})
			after, _ := os.ReadFile(a.tokenPath())
			var saved struct{ Scope string }
			json.Unmarshal(after, &saved)
			if who == "unavailable" {
				if err == nil || string(before) != string(after) {
					t.Error("failed verification replaced previous login")
				}
			} else if err != nil || saved.Scope != newReads {
				t.Error("missing grant", err)
			}
			keep := who != "other"
			if (a.binding().User == "owner") != keep || (a.library != nil) != keep || (a.voice.user == "owner") != keep {
				t.Error("binding, likes or preferences")
			}
			for _, path := range []string{a.libraryPath(), a.recallPath()} {
				_, err := os.Stat(path)
				if (err == nil) != keep {
					t.Error("cache isolation")
				}
			}
			if who == "owner" {
				if a.status().NextStep != "check" {
					t.Error("upgrade loop")
				}
				a.token.Expires = time.Time{}
				a.httpClient.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
					return response(200, `{"access_token":"renewed","expires_in":3600}`), nil
				})
				if _, err = a.access(t.Context()); err != nil || a.status().NextStep != "check" {
					t.Error("lost grants after refresh", err)
				}
			}
		})
	}
}
func TestUpgradeSoloistDeniedOrPartial(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	if err := os.MkdirAll(a.soloistData(), 0700); err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(playbackBinding{User: "owner", Device: a.deviceName(), DeviceID: "native"})
	if err := os.WriteFile(a.bindingPath(), b, 0600); err != nil {
		t.Fatal(err)
	}
	a.loadRecall("owner")
	old := a.token
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/me" {
			return response(200, `{"id":"owner"}`), nil
		}
		return response(200, `{"access_token":"test","refresh_token":"test","scope":"user-top-read","expires_in":3600}`), nil
	})
	for _, denied := range []string{"access_denied", ""} {
		_, err := a.service(t.Context(), goyplugin.ServiceRequest{Action: "connect", Origin: "http://192.168.1.3:8080"})
		if err != nil {
			t.Fatal(err)
		}
		_, err = a.service(t.Context(), goyplugin.ServiceRequest{Action: "callback", State: a.pending.state, Code: "test", Error: denied})
		if err == nil || a.token != old || a.binding().DeviceID != "native" || a.voice.user != "owner" {
			t.Fatal("incomplete consent changed original account")
		}
	}
}

func TestSpotifyAccountReplacement(t *testing.T) {
	for _, scenario := range []string{"save failure", "success"} {
		t.Run(scenario, func(t *testing.T) {
			a := testApp(t)
			testPlaybackBinding(t, a, "owner")
			legacyBinding := a.bindingPath()
			a.useSoloist = true
			if err := os.MkdirAll(a.soloistData(), 0700); err != nil {
				t.Fatal(err)
			}
			marker, err := json.Marshal(playbackBinding{User: "owner", Device: a.deviceName(), DeviceID: "native"})
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(a.bindingPath(), marker, 0600); err != nil {
				t.Fatal(err)
			}
			a.loadRecall("owner")
			library := indexLibrary([]savedSong{likedTest("Genesis", "Justice", "a")})
			a.library, a.taste = library, library
			paths := []string{a.bindingPath(), legacyBinding, a.recallPath(), a.libraryPath(), a.tastePath()}
			for _, path := range paths[2:] {
				if err := os.WriteFile(path, []byte("prior"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			old := a.token
			if err := a.saveToken(old); err != nil {
				t.Fatal(err)
			}
			before := make(map[string]string)
			for _, path := range append(paths, a.tokenPath()) {
				data, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				before[path] = string(data)
			}
			if scenario == "save failure" {
				if err := os.Mkdir(a.tokenPath()+".tmp", 0700); err != nil {
					t.Fatal(err)
				}
			}
			done := make(chan struct{})
			receiver := &soloistReceiver{cancel: func() { close(done) }, done: done}
			a.soloist = receiver
			a.outputAllowed.Store(true)
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/api/token":
					return response(200, `{"access_token":"new-test","refresh_token":"new-refresh","expires_in":3600}`), nil
				case "/v1/me":
					return response(200, `{"id":"other"}`), nil
				default:
					t.Fatal("unexpected request", r.URL.Path)
					return nil, nil
				}
			})
			const origin = "http://192.168.1.3:8080"
			if _, err := a.service(t.Context(), goyplugin.ServiceRequest{Action: "connect", Origin: origin}); err != nil {
				t.Fatal(err)
			}
			_, err = a.service(t.Context(), goyplugin.ServiceRequest{Action: "callback", State: a.pending.state, Code: "test", Origin: origin})
			if scenario == "save failure" {
				if err == nil {
					t.Error("replacement succeeded despite blocked token write")
				}
				if a.token != old || a.binding().User != "owner" || a.soloist != receiver || !a.outputAllowed.Load() {
					t.Error("failed save changed the old login, binding or receiver")
				}
				if a.voice.user != "owner" || a.library != library || a.taste != library {
					t.Error("failed save cleared in-memory preferences")
				}
				for path, want := range before {
					if got, err := os.ReadFile(path); err != nil || string(got) != want {
						t.Errorf("failed save changed %s: %v", path, err)
					}
				}
				return
			}
			if err != nil || a.token.Refresh != "new-refresh" {
				t.Fatal("replacement login failed", err)
			}
			if a.soloist != nil || a.outputAllowed.Load() || a.voice.user != "" || a.library != nil || a.taste != nil {
				t.Error("replacement kept the old receiver or preferences")
			}
			for _, path := range paths {
				if _, err := os.Stat(path); !os.IsNotExist(err) {
					t.Errorf("replacement kept %s: %v", path, err)
				}
			}
			data, err := os.ReadFile(a.tokenPath())
			var saved token
			if err != nil || json.Unmarshal(data, &saved) != nil || saved.Refresh != "new-refresh" {
				t.Fatal("replacement token was not saved", err)
			}
		})
	}
}
