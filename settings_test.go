package main

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestProxyRoutingAndSecretScope(t *testing.T) {
	a := testApp(t)
	key := strings.Repeat("peer-", 9)
	a.applySettings(map[string]any{"use_proxy": true, "api_base_url": "https://proxy.example.invalid/v1", "proxy_key": key})
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "proxy.example.invalid" || r.URL.Path != "/v1/me/player" || r.Header.Get("X-Spotify-Proxy-Key") != key || r.Header.Get("Authorization") != "Bearer private-access" {
			t.Fatal("wrong proxy request")
		}
		return response(204, ""), nil
	})
	if err := a.request(context.Background(), "GET", "/me/player", nil, nil); err != nil {
		t.Fatal(err)
	}
	a.applySettings(map[string]any{"use_proxy": false, "proxy_key": key})
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.spotify.com" || r.Header.Get("X-Spotify-Proxy-Key") != "" {
			t.Fatal("proxy key leaked to direct Spotify")
		}
		return response(204, ""), nil
	})
	if err := a.request(context.Background(), "GET", "/me/player", nil, nil); err != nil {
		t.Fatal(err)
	}
}
func TestProxyRejectsInvalidConfigBeforeHTTP(t *testing.T) {
	a := testApp(t)
	for _, base := range []string{"http://proxy.example/v1", "https://user:pass@proxy.example/v1", "https://proxy.example/v1?key=x", "https://api.spotify.com/v1"} {
		a.applySettings(map[string]any{"use_proxy": true, "api_base_url": base, "proxy_key": strings.Repeat("x", 40)})
		if a.settingsError == "" {
			t.Fatal("accepted unsafe proxy", base)
		}
		if err := a.request(context.Background(), "GET", "/me/player", nil, nil); err == nil {
			t.Fatal("request reached network")
		}
	}
	a.applySettings(map[string]any{"use_proxy": true, "api_base_url": "https://proxy.example/v1"})
	if a.settingsError == "" || a.status().Ready {
		t.Fatal("missing proxy key accepted")
	}
}
func TestProxyPeerDenialDoesNotRefreshSpotifyToken(t *testing.T) {
	a := testApp(t)
	a.applySettings(map[string]any{"use_proxy": true, "api_base_url": "https://proxy.example/v1", "proxy_key": strings.Repeat("x", 40)})
	calls := 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host != "proxy.example" {
			t.Fatal("unexpected token refresh")
		}
		res := response(401, "denied")
		res.Header.Set("Content-Type", "text/html")
		return res, nil
	})
	if a.request(context.Background(), "GET", "/me/player", nil, nil) == nil || calls != 1 {
		t.Fatal("peer denial retried")
	}
}

func TestFullGatewayOriginBindingSurvivesReconfigure(t *testing.T) {
	a := testApp(t)
	key := strings.Repeat("a", 48)
	values := map[string]any{"transport_mode": "Полный Spotify-прокси", "gateway_url": "https://first.example/goy/tunnel", "gateway_key": key}
	a.applySettings(values)
	if a.settingsError != "" || a.gateway == nil {
		t.Fatal("full gateway not configured", a.settingsError)
	}
	values["gateway_url"] = "https://other.example/goy/tunnel"
	a.applySettings(values)
	if a.settingsError == "" || a.gateway != nil {
		t.Fatal("saved key forwarded to changed origin")
	}
	values["gateway_key"] = strings.Repeat("b", 48)
	a.applySettings(values)
	if a.settingsError != "" || a.gateway == nil {
		t.Fatal("new origin/key rejected", a.settingsError)
	}
	values["gateway_url"] = "https://other.example/v1"
	a.applySettings(values)
	if a.settingsError == "" {
		t.Fatal("legacy endpoint accepted as full transport")
	}
}

func TestAutoplayPreferenceDoesNotRestartConnect(t *testing.T) {
	a := testApp(t)
	a.settingsSnapshot = map[string]any{"client_id": "test-publisher", "autoplay": true}
	r := &soloistReceiver{cancel: func() { t.Fatal("preference restarted Connect") }}
	a.soloist = r
	r.events.ownerOK.Store(true)
	a.outputAllowed.Store(true)
	a.applySettings(map[string]any{"client_id": "test-publisher", "autoplay": false})
	if a.autoplay || a.soloist != r || !r.events.ownerOK.Load() || !a.outputAllowed.Load() {
		t.Fatal("preference changed playback session")
	}
	a.applySettings(map[string]any{"client_id": "test-publisher"})
	if !a.autoplay || a.soloist != r {
		t.Fatal("default autoplay did not keep saved session")
	}
}
