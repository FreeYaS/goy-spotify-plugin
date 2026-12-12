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
	calls := 0
	a.httpClient.Transport = coverRoundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.String() != source || len(r.Header) != 0 {
			t.Fatal("wrong URL or credentials sent", r.Header)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader("test-image"))}, nil
	})
	a.setArtwork(source)
	b, _ := json.Marshal(map[string]string{"player": "spotify", "source": source})
	if _, err := a.artwork(context.Background(), b); err != nil || calls != 1 {
		t.Fatal(err, calls)
	}
	if _, err := a.artwork(t.Context(), b); err != nil || calls != 1 {
		t.Fatal("cache miss", err, calls)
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
	a.setArtwork("")
	a.setArtwork(source)
	if _, err := a.artwork(context.Background(), b); err == nil {
		t.Fatal("redirect accepted")
	}
	a.httpClient.Transport = coverRoundTrip(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(strings.Repeat("a", (512<<10)+1)))}, nil
	})
	a.setArtwork("")
	a.setArtwork(source)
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
			a.p.OnInit = func(_ *goyplugin.Plugin) error { a.registerOptionalMedia(ctx); return nil }
			core := goyplugin.NewConn(c, c, func(_ context.Context, method string, _ json.RawMessage) (any, error) {
				if method != goyplugin.MList {
					return nil, fmt.Errorf("unexpected %s", method)
				}
				points := []goyplugin.PointInfo{{Name: "media.player"}}
				if supported {
					points = append(points, goyplugin.PointInfo{Name: "media.artwork"}, goyplugin.PointInfo{Name: "media.artist_match"})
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
			match := false
			for _, h := range result.Hooks {
				if h.Point == "media.artist_match" && h.When["player"] == "spotify" {
					match = true
				}
			}
			if match != supported {
				t.Fatal("optional artist hook mismatch", result.Hooks)
			}
			if !supported {
				return
			}
			a.mu.Lock()
			a.library = indexLibrary([]savedSong{likedTest("back to friends", "sombr", "s"), likedTest("A", "Woodkid", "w"), likedTest("B", "Wildways", "b")})
			a.mu.Unlock()
			check := func(q string, want bool) {
				t.Helper()
				var out struct{ Matched bool }
				in := map[string]any{"point": "media.artist_match", "input": map[string]string{"player": "spotify", "query": q}}
				if err := core.Call(ctx, goyplugin.MProvide, in, &out); err != nil || out.Matched != want {
					t.Fatal(q, out, err)
				}
			}
			check("сомбр", true)
			check("вудкит", true)
			check("wild ways", true)
			check("сом", false)
			check("back to friends", false)
			check("сомбр через час", false)
			a.mu.Lock()
			a.taste = indexLibrary([]savedSong{likedTest("C", "sombr", "t")})
			a.mu.Unlock()
			check("сомбр", false)
		})
	}
}
func TestArtworkChangedDuringFetch(t *testing.T) {
	a := testApp(t)
	const source = "https://i.scdn.co/image/0123456789abcdef01234567"
	a.httpClient.Transport = coverRoundTrip(func(r *http.Request) (*http.Response, error) {
		a.setArtwork(source + "1")
		return response(200, "old"), nil
	})
	a.setArtwork(source)
	raw, _ := json.Marshal(map[string]string{"player": "spotify", "source": source})
	if _, err := a.artwork(t.Context(), raw); err == nil {
		t.Fatal("stale artwork returned")
	}
}

func TestArtworkCacheLimit(t *testing.T) {
	const limit = 64 << 10
	const src = "https://i.scdn.co/image/0123456789abcdef01234567"
	for _, n := range []int{limit - 1, limit, limit + 1} {
		for _, size := range []int64{-1, int64(n)} {
			t.Run(fmt.Sprintf("bytes=%d/length=%d", n, size), func(t *testing.T) {
				a := testApp(t)
				calls := 0
				data := strings.Repeat("a", n)
				a.httpClient.Transport = coverRoundTrip(func(*http.Request) (*http.Response, error) {
					calls++
					res := response(200, data)
					res.ContentLength = size
					return res, nil
				})
				a.setArtwork(src)
				q := json.RawMessage(`{"player":"spotify","source":"` + src + `"}`)
				for range 2 {
					if _, err := a.artwork(t.Context(), q); err != nil {
						t.Fatal(err)
					}
				}
				if n > limit {
					if calls != 2 || a.cover.fetch != nil {
						t.Fatal("kept oversized cover")
					}
				} else if calls != 1 || a.cover.fetch == nil || cap(a.cover.fetch.data) > limit || string(a.cover.fetch.data) != data {
					t.Fatalf("cover not cached intact within limit: %d requests", calls)
				}
			})
		}
	}
}
