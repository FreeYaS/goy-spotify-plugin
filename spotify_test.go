package main

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}
func testApp(t *testing.T) *app {
	t.Helper()
	p := goyplugin.New()
	p.Dir = t.TempDir()
	p.DataDir = t.TempDir()
	if err := os.WriteFile(filepath.Join(p.Dir, "librespot"), []byte("test"), 0700); err != nil {
		t.Fatal(err)
	}
	a := newApp(p, context.Background())
	a.useSoloist = false
	t.Cleanup(a.cancel)
	a.pub = publisher{ClientID: "test-publisher", RedirectURI: "https://callback.example/spotify/auth/callback"}
	a.token = token{Access: "private-access", Refresh: "private-refresh", ClientID: "test-publisher", Expires: time.Now().Add(time.Hour)}
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("unexpected HTTP request: %s %s", r.Method, r.URL.Path)
		return nil, nil
	})
	return a
}
func TestPKCECallbackAndPrivatePersistence(t *testing.T) {
	a := testApp(t)
	a.token = token{}
	out, err := a.service(context.Background(), goyplugin.ServiceRequest{Action: "connect", Origin: "http://192.168.1.3:8080"})
	if err != nil {
		t.Fatal(err)
	}
	result := out.(goyplugin.ServiceStatus)
	u, _ := url.Parse(result.URL)
	q := u.Query()
	if q.Get("client_id") != "test-publisher" || q.Get("redirect_uri") != a.pub.RedirectURI || q.Get("code_challenge_method") != "S256" || !strings.Contains(q.Get("scope"), "streaming") {
		t.Fatal("wrong authorization request")
	}
	hash := sha256.Sum256([]byte(a.pending.verifier))
	if q.Get("code_challenge") != base64.RawURLEncoding.EncodeToString(hash[:]) {
		t.Fatal("PKCE mismatch")
	}
	var state struct{ Origin string }
	b, _ := base64.RawURLEncoding.DecodeString(q.Get("state"))
	if json.Unmarshal(b, &state) != nil || state.Origin != "http://192.168.1.3:8080" {
		t.Fatal("missing bridge origin")
	}
	_, err = a.service(context.Background(), goyplugin.ServiceRequest{Action: "callback", State: "wrong", Code: "test"})
	if err == nil {
		t.Fatal("wrong state accepted")
	}
	verifier := a.pending.verifier
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("code_verifier") != verifier || r.Form.Get("code") != "single-use" || r.Form.Get("client_secret") != "" {
			t.Fatal("bad exchange")
		}
		return response(200, `{"access_token":"secret-access","refresh_token":"secret-refresh","expires_in":3600}`), nil
	})
	in := goyplugin.ServiceRequest{Action: "callback", State: q.Get("state"), Code: "single-use", Origin: state.Origin}
	_, err = a.service(context.Background(), in)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(a.tokenPath())
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("token permissions", err)
	}
	status, _ := json.Marshal(a.status())
	if strings.Contains(string(status), "secret-") {
		t.Fatal("token leaked to panel")
	}
	if _, err = a.service(context.Background(), in); err == nil {
		t.Fatal("callback replay accepted")
	}
}
func TestOAuthExpiryOriginAndDenied(t *testing.T) {
	a := testApp(t)
	for _, origin := range []string{"file:///tmp/x", "https://a.example/extra", "javascript:x", "http://a.example?x=1"} {
		if _, err := a.service(context.Background(), goyplugin.ServiceRequest{Action: "connect", Origin: origin}); err == nil {
			t.Fatalf("accepted origin %s", origin)
		}
	}
	for _, scenario := range []string{"expired", "denied", "wrong-origin"} {
		a.pending = pendingLogin{state: "valid", origin: "http://192.168.1.3", expires: time.Now().Add(time.Minute)}
		in := goyplugin.ServiceRequest{Action: "callback", State: "valid", Code: "test", Origin: "http://192.168.1.3"}
		switch scenario {
		case "expired":
			a.pending.expires = time.Now().Add(-time.Minute)
		case "denied":
			in.Error = "access_denied"
		case "wrong-origin":
			in.Origin = "https://other.example"
		}
		if _, err := a.service(context.Background(), in); err == nil {
			t.Fatal("accepted", scenario)
		}
	}
}
func TestRefreshRotationAnd401Retry(t *testing.T) {
	a := testApp(t)
	calls := 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Host == "accounts.spotify.com" {
			r.ParseForm()
			if r.Form.Get("refresh_token") != "private-refresh" {
				t.Fatal("refresh missing")
			}
			return response(200, `{"access_token":"new-access","refresh_token":"rotated-refresh","expires_in":3600}`), nil
		}
		if calls == 1 {
			return response(401, `{}`), nil
		}
		if r.Header.Get("Authorization") != "Bearer new-access" {
			t.Fatal("stale token")
		}
		return response(204, ""), nil
	})
	if err := a.request(context.Background(), "PUT", "/me/player/pause", nil, nil); err != nil {
		t.Fatal(err)
	}
	if calls != 3 || a.token.Refresh != "rotated-refresh" {
		t.Fatal("wrong refresh/retry", calls)
	}
}
func TestRateLimitDoesNotRetryMutation(t *testing.T) {
	a := testApp(t)
	calls := 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		res := response(429, `{}`)
		res.Header.Set("Retry-After", "60")
		return res, nil
	})
	for i := 0; i < 2; i++ {
		if a.request(context.Background(), "POST", "/me/player/next", nil, nil) == nil {
			t.Fatal("rate limit not reported")
		}
	}
	if calls != 1 || time.Until(a.apiRetryAt) < 59*time.Second {
		t.Fatal("ignored Retry-After")
	}
}

func TestReceiverRecoveryDoesNotThrottleWebAPI(t *testing.T) {
	a := testApp(t)
	a.receiverRetryAt = time.Now().Add(30 * time.Second)
	calls := 0
	a.httpClient.Transport = roundTrip(func(*http.Request) (*http.Response, error) { calls++; return response(200, `{}`), nil })
	if err := a.request(context.Background(), "GET", "/me", nil, nil); err != nil || calls != 1 {
		t.Fatal("receiver recovery blocked unrelated API", err, calls)
	}
}

func TestRetryAfterPreservesLongAndDateBasedLimits(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, test := range []struct {
		header string
		want   time.Duration
	}{
		{"86400", 24 * time.Hour},
		{now.Add(2 * time.Hour).Format(http.TimeFormat), 2 * time.Hour},
		{"invalid", 30 * time.Second},
	} {
		if got := retryAfter(test.header, now); got != test.want {
			t.Fatalf("Retry-After %q: %v", test.header, got)
		}
	}
	a := testApp(t)
	a.apiRetryAt = now.Add(time.Hour)
	a.applySettings(map[string]any{"client_id": a.pub.ClientID, "transport_mode": "Прямое подключение"})
	if !a.apiRetryAt.Equal(now.Add(time.Hour)) {
		t.Fatal("saving unchanged client bypassed API throttle")
	}
}
func TestResolvePlaylistGenreAndEmptyQueue(t *testing.T) {
	for _, kind := range []string{"playlist", "genre", ""} {
		t.Run(kind, func(t *testing.T) {
			a := testApp(t)
			requests := []string{}
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				requests = append(requests, r.URL.Path)
				switch r.URL.Path {
				case "/v1/me/playlists":
					return response(200, `{"items":[{"name":"Вечер","uri":"spotify:playlist:1234567890123456789012"}]}`), nil
				case "/v1/search":
					if r.URL.Query().Get("q") != "genre:jazz" {
						t.Fatal(r.URL.Query())
					}
					return response(200, `{"tracks":{"items":[{"uri":"spotify:track:1234567890123456789012"},{"uri":"spotify:track:1234567890123456789013"}]}}`), nil
				case "/v1/me/player":
					return response(204, ""), nil
				case "/v1/me/tracks":
					return response(200, `{"items":[{"track":{"uri":"spotify:track:1234567890123456789012"}}]}`), nil
				default:
					t.Fatal(r.URL.Path)
					return nil, nil
				}
			})
			query := map[string]string{"playlist": "Вечер", "genre": "джаз", "": ""}[kind]
			out, err := a.resolve(context.Background(), query, kind)
			if err != nil {
				t.Fatal(err)
			}
			b, _ := json.Marshal(out)
			if kind == "playlist" && (len(requests) != 1 || !strings.Contains(string(b), "context_uri")) {
				t.Fatal("playlist queue lost")
			}
			if kind != "playlist" && !strings.Contains(string(b), "uris") {
				t.Fatal("missing track queue")
			}
		})
	}
}
func TestResumePreservesQueueAndURIValidation(t *testing.T) {
	a := testApp(t)
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/me/player" {
			t.Fatal("unnecessary lookup")
		}
		return response(200, `{"device":{"name":"goy Spotify"},"item":{"uri":"spotify:track:1234567890123456789012"}}`), nil
	})
	out, err := a.resolve(context.Background(), "", "")
	if err != nil || out != nil {
		t.Fatal("existing queue rebuilt", err)
	}
	for _, uri := range []string{"spotify:track:../../etc/passwd", "spotify:track:short", "spotify:episode:1234567890123456789012"} {
		if _, err := playURI(uri); err == nil {
			t.Fatal("accepted", uri)
		}
	}
}

func TestResolveSpotifyLinkMatchesRequestedKind(t *testing.T) {
	a := testApp(t)
	const id = "1234567890123456789012"
	for _, tc := range []struct{ name, kind, query, want string }{
		{"track URI as playlist", "playlist", "spotify:track:" + id, ""},
		{"track URL as playlist", "playlist", "https://open.spotify.com/track/" + id + "?si=test", ""},
		{"track URI as album", "album", "spotify:track:" + id, ""},
		{"track URI as genre", "genre", "spotify:track:" + id, ""},
		{"playlist URI as album", "album", "spotify:playlist:" + id, ""},
		{"matching playlist URI", "playlist", "spotify:playlist:" + id, `{"context_uri":"spotify:playlist:` + id + `"}`},
		{"matching album URL", "album", "https://open.spotify.com/album/" + id, `{"context_uri":"spotify:album:` + id + `"}`},
		{"untyped track URI", "", "spotify:track:" + id, `{"uris":["spotify:track:` + id + `"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := a.resolve(t.Context(), tc.query, tc.kind)
			if tc.want == "" {
				if err == nil || out != nil {
					t.Fatalf("mismatched link produced playback: %v, %v", out, err)
				}
				return
			}
			body, _ := json.Marshal(out)
			if err != nil || string(body) != tc.want {
				t.Fatalf("got %s, %v; want %s", body, err, tc.want)
			}
		})
	}
}

func TestDeviceSelectionNeverFallsBackToPhone(t *testing.T) {
	a := testApp(t)
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		return response(200, `{"devices":[{"name":"Phone","id":"phone"}]}`), nil
	})
	if _, err := a.localDevice(context.Background()); err == nil {
		t.Fatal("selected phone")
	}
}

func TestLocalCallbackWithoutExternalServer(t *testing.T) {
	a := testApp(t)
	a.pub.RedirectURI = ""
	a.pub.ConnectionMode = "manual"
	out, err := a.service(context.Background(), goyplugin.ServiceRequest{Action: "connect", Origin: "http://127.0.0.1:18080"})
	if err != nil {
		t.Fatal(err)
	}
	if !out.(goyplugin.ServiceStatus).Manual {
		t.Fatal("manual steps not advertised")
	}
	u, _ := url.Parse(out.(goyplugin.ServiceStatus).URL)
	if u.Query().Get("redirect_uri") != "http://127.0.0.1:18080/api/services/spotify/callback" {
		t.Fatal("external callback required")
	}
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if err := r.ParseForm(); err != nil {
			t.Fatal(err)
		}
		if r.Form.Get("redirect_uri") != u.Query().Get("redirect_uri") {
			t.Fatal("changed callback URI")
		}
		return response(200, `{"access_token":"local-access","refresh_token":"local-refresh","expires_in":3600}`), nil
	})
	callback := u.Query().Get("redirect_uri") + "?" + url.Values{"state": {u.Query().Get("state")}, "code": {"test-code"}}.Encode()
	if _, err = a.service(context.Background(), goyplugin.ServiceRequest{Action: "callback", CallbackURL: callback, Origin: "http://127.0.0.1:18080"}); err != nil {
		t.Fatal(err)
	}
}
func TestManualPhoneCallbackOriginAndAddress(t *testing.T) {
	a := testApp(t)
	a.pub.RedirectURI = ""
	_, err := a.service(context.Background(), goyplugin.ServiceRequest{Action: "connect", Origin: "http://192.168.1.3:8080"})
	if err != nil {
		t.Fatal(err)
	}
	if a.pending.redirect != "http://127.0.0.1:18080/api/services/spotify/callback" {
		t.Fatal("LAN HTTP callback sent to Spotify")
	}
	if _, err = a.service(context.Background(), goyplugin.ServiceRequest{Action: "callback", Origin: "http://192.168.1.3:8080", CallbackURL: "https://other.example/?code=not-ours&state=" + a.pending.state}); err == nil {
		t.Fatal("arbitrary callback accepted")
	}
	if a.pending.state == "" {
		t.Fatal("wrong pasted address consumed the login")
	}
}

func TestEmptyLibraryStartsDefaultGenre(t *testing.T) {
	a := testApp(t)
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/me/player" {
			return response(204, ""), nil
		}
		if r.URL.Path == "/v1/me/tracks" {
			return response(200, `{"items":[]}`), nil
		}
		if r.URL.Path == "/v1/search" && r.URL.Query().Get("q") == "genre:pop" {
			return response(200, `{"tracks":{"items":[{"uri":"spotify:track:6dOtVTDdiauQNBQEDOtlAB"}]}}`), nil
		}
		t.Fatalf("unexpected fallback %s", r.URL.Path)
		return nil, nil
	})
	result, err := a.resolve(context.Background(), "", "")
	if err != nil || result == nil {
		t.Fatal("default music missing", err)
	}
}

func TestSetupInstructionsUseConfiguredAppAndExactCallback(t *testing.T) {
	a := testApp(t)
	a.pub.ClientID = "own-app-id"
	a.pub.RedirectURI = "https://return.example/custom-path"
	status := a.status("http://192.168.1.3:8080")
	if len(status.Setup) != 4 || status.Setup[0].URL != "https://developer.spotify.com/dashboard/own-app-id" || status.Setup[1].Value != a.pub.RedirectURI {
		t.Fatal("instructions do not match plugin configuration", status.Setup)
	}
	out, err := a.service(context.Background(), goyplugin.ServiceRequest{Action: "connect", Origin: "http://192.168.1.3:8080"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(out.(goyplugin.ServiceStatus).URL)
	if status.Setup[1].Value != u.Query().Get("redirect_uri") {
		t.Fatal("displayed URI differs from authorization URI")
	}
	a.pub.RedirectURI = ""
	if got := a.status("http://127.0.0.1:19000").Setup[1].Value; got != "http://127.0.0.1:19000/api/services/spotify/callback" {
		t.Fatal("loopback port not updated", got)
	}
}

func TestOptionalSecretIsScopedToTokenExchangeAndClient(t *testing.T) {
	a := testApp(t)
	a.clientSecret = "private-client-secret"
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		id, secret, ok := r.BasicAuth()
		if r.URL.Host != "accounts.spotify.com" || !ok || id != a.pub.ClientID || secret != a.clientSecret {
			t.Fatal("secret not scoped to token endpoint")
		}
		return response(200, `{"access_token":"access","refresh_token":"refresh","expires_in":3600}`), nil
	})
	token, err := a.exchange(context.Background(), url.Values{"grant_type": {"authorization_code"}, "code_verifier": {"verifier"}})
	if err != nil || token.ClientID != a.pub.ClientID {
		t.Fatal("token client binding missing", err)
	}
	a.token = token
	a.pub.ClientID = "other-app"
	if a.status().Connected {
		t.Fatal("different application's token appears connected")
	}
	if _, err = a.access(context.Background()); err == nil {
		t.Fatal("different application's token used")
	}
	status, _ := json.Marshal(a.status())
	if strings.Contains(string(status), a.clientSecret) {
		t.Fatal("client secret leaked to panel")
	}
}
