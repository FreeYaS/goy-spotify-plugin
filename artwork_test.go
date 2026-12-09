package main

import (
	"context"
	"encoding/json"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"io"
	"net/http"
	"strings"
	"testing"
)

type coverRoundTrip func(*http.Request) (*http.Response, error)

func (f coverRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestCurrentArtworkUsesProviderTransportWithoutCredentials(t *testing.T) {
	a := newApp(goyplugin.New(), context.Background())
	defer a.cancel()
	source := "https://i.scdn.co/image/0123456789abcdef01234567"
	a.last.Track.Image = source
	calls := 0
	a.httpClient.Transport = coverRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != source || len(r.Header) != 0 {
			t.Fatal("wrong URL or credentials sent", r.Header)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("test-image"))}, nil
	})
	b, _ := json.Marshal(map[string]string{"player": "spotify", "source": source})
	if _, err := a.artwork(context.Background(), b); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
	for _, url := range []string{"https://127.0.0.1/image/0123456789abcdef01234567", source + "?key=x", source + "#x", source + "/x", "https://i.scdn.co:443/image/0123456789abcdef01234567", "https://i.scdn.co/image/abcdef0123456789abcdef01"} {
		b, _ = json.Marshal(map[string]string{"player": "spotify", "source": url})
		if _, err := a.artwork(context.Background(), b); err == nil {
			t.Fatal("accepted foreign source", url)
		}
	}
	if calls != 1 {
		t.Fatal("rejected source fetched")
	}
	a.httpClient.Transport = coverRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": {"http://127.0.0.1/"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	b, _ = json.Marshal(map[string]string{"player": "spotify", "source": source})
	if _, err := a.artwork(context.Background(), b); err == nil {
		t.Fatal("redirect accepted")
	}
	a.httpClient.Transport = coverRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Repeat("a", (512<<10)+1)))}, nil
	})
	if _, err := a.artwork(context.Background(), b); err == nil {
		t.Fatal("oversized response accepted")
	}
}
