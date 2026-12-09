package main

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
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

func TestOptionalArtworkOnOldAndNewHosts(t *testing.T) {
	for _, supported := range []bool{false, true} {
		t.Run(fmt.Sprint(supported), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			c, p := net.Pipe()
			defer c.Close()
			defer p.Close()
			a := newApp(goyplugin.New(), ctx)
			defer a.cancel()
			a.p.OnInit = func(_ *goyplugin.Plugin) error { a.registerOptionalArtwork(ctx); return nil }
			core := goyplugin.NewConn(c, c, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				if method != goyplugin.MList {
					return nil, fmt.Errorf("unexpected %s", method)
				}
				points := []goyplugin.PointInfo{{Name: "media.player"}}
				if supported {
					points = append(points, goyplugin.PointInfo{Name: "media.artwork"})
				}
				return points, nil
			})
			go core.Run(ctx)
			go a.p.Serve(ctx, p, p)
			var result goyplugin.InitResult
			if err := core.Call(ctx, "initialize", goyplugin.InitParams{ID: "spotify"}, &result); err != nil {
				t.Fatal(err)
			}
			found := false
			for _, h := range result.Hooks {
				if h.Point == "media.artwork" {
					found = true
					if h.When["player"] != "spotify" {
						t.Fatal("unfiltered hook")
					}
				}
			}
			if found != supported {
				t.Fatal("optional hook mismatch", result.Hooks)
			}
		})
	}
}
