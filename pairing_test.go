package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestUnverifiedLegacyCacheCannotStartReceiver(t *testing.T) {
	a := testApp(t)
	testPlaybackBinding(t, a, "owner")
	os.Remove(a.bindingPath())
	err := a.ensureReceiver(context.Background())
	if err == nil || err.Error() != pairingRequired || a.receiver != nil {
		t.Fatal("legacy AP cache reused without native pairing", err)
	}
}
func TestPairingChecksAccountDeviceAndPersists(t *testing.T) {
	for _, scenario := range []string{"correct", "saved-session", "other-account", "other-device", "expired"} {
		t.Run(scenario, func(t *testing.T) {
			a := testApp(t)
			testPlaybackBinding(t, a, "owner")
			os.Remove(a.bindingPath())
			a.pairUser = "owner"
			a.pairUntil = time.Now().Add(time.Minute)
			user := "owner"
			if scenario == "saved-session" {
				a.pairUsingSaved = true
				user = ""
			}
			if scenario == "other-account" {
				user = "other"
			}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"activeUser":"` + user + `"}`))
			}))
			defer server.Close()
			a.pairInfoURL = server.URL
			calls := 0
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				if r.URL.Path != "/v1/me/player/devices" {
					t.Fatal("unexpected API")
				}
				if scenario == "other-device" {
					return response(200, `{"devices":[{"id":"phone","name":"Phone"}]}`), nil
				}
				return response(200, `{"devices":[{"id":"local","name":"goy Spotify"}]}`), nil
			})
			if scenario == "expired" {
				a.pairUntil = time.Now().Add(-time.Second)
			}
			err := a.pollPairing(context.Background())
			switch scenario {
			case "correct", "saved-session":
				if err != nil || a.binding().User != "owner" || !a.pairUntil.IsZero() || calls != 1 {
					t.Fatal("pairing not saved", err)
				}
				info, _ := os.Stat(a.bindingPath())
				if info.Mode().Perm() != 0600 {
					t.Fatal("public binding file")
				}
			case "other-account":
				if err == nil || !strings.Contains(err.Error(), "другой аккаунт") || a.binding().User != "" || calls != 0 {
					t.Fatal("other account accepted", err)
				}
			case "other-device":
				if err != nil || a.binding().User != "" || calls != 1 {
					t.Fatal("phone mistaken for this receiver", err)
				}
			case "expired":
				if err == nil || a.binding().User != "" || calls != 0 {
					t.Fatal("expired pairing continued", err)
				}
			}
		})
	}
}
