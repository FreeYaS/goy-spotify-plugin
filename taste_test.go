package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

func TestTasteBackgroundAndSelection(t *testing.T) {
	a := testApp(t)
	j := &libraryJob{user: "owner", next: time.Now().Add(time.Hour)}
	a.libraryJob = j
	one := likedTest("Genesis", "Other", "a")
	two := likedTest("Genesis", "Justice", "b")
	top := likedTest("Unliked", "Artist", "c")
	recent := likedTest("Yesterday", "Band", "d")
	own := likedTest("Playlist Song", "Group", "e")
	follow := likedTest("unused", "Followed", "f").Artists[0]
	a.library = indexLibrary([]savedSong{one, two})
	a.pollLibrary(j.user)
	if a.tasteJob != nil {
		t.Fatal("started before consent")
	}
	a.token.Scope = newReads
	job := &libraryJob{user: j.user}
	a.tasteJob = job
	var calls int
	id := strings.Repeat("x", 22)
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if !a.mu.TryLock() {
			t.Fatal("API download held player lock")
		}
		a.mu.Unlock()
		calls++
		var out any
		switch r.URL.Path {
		case "/v1/me/top/artists":
			out = map[string]any{"items": []credit{two.Artists[0]}}
		case "/v1/me/top/tracks":
			out = map[string]any{"items": []savedSong{top}}
		case "/v1/me/player/recently-played":
			out = map[string]any{"items": []any{map[string]any{"track": recent}}}
		case "/v1/me/following":
			out = map[string]any{"artists": map[string]any{"items": []credit{follow}}}
		case "/v1/me/playlists":
			out = map[string]any{"items": []any{map[string]any{"id": id, "owner": map[string]any{"id": "owner"}}, map[string]any{"id": strings.Repeat("z", 22), "owner": map[string]any{"id": "other"}}}}
		case "/v1/playlists/" + id + "/items":
			out = map[string]any{"items": []any{map[string]any{"item": own}}}
		default:
			t.Fatal("unexpected endpoint", r.URL.Path)
		}
		b, _ := json.Marshal(out)
		return response(200, string(b)), nil
	})
	a.syncTaste(t.Context(), job, 0)
	if calls != 8 || a.taste == nil {
		t.Fatal(calls)
	}
	for _, s := range []savedSong{two, top, recent, own} {
		c, err := a.findCatalog(t.Context(), s.Name, "Включи трек "+s.Name, false)
		if err != nil || c.Item.URI != s.URI {
			t.Fatal(s.Name, err, c.Item.URI)
		}
	}
	if c, err := a.findCatalog(t.Context(), "Followed", "Followed", true); err != nil || c.Item.URI != follow.URI {
		t.Fatal("subscription", err)
	}
	if c, err := a.findCatalog(t.Context(), "Genesis", "Включи трек Genesis от Other", false); err != nil || c.Item.URI != one.URI {
		t.Fatal("named artist overridden")
	}
	if c, err := a.musicRequest(goyplugin.MediaCommand{Action: "play", Kind: "artist", Source: "Включи Unliked"}); err != nil || c.Kind != "track" {
		t.Fatal("inferred artist stole song")
	}
	a.taste = nil
	a.syncTaste(t.Context(), job, 0)
	if calls != 8 || a.taste == nil {
		t.Fatal("cache not reused")
	}
	if err := a.clearBinding(); err != nil || a.taste != nil || a.tasteJob != nil {
		t.Fatal("profile survived logout")
	}
	if _, err := os.Stat(a.tastePath()); !os.IsNotExist(err) {
		t.Fatal("disk profile survived")
	}
}
func TestTasteCancellationAndRetry(t *testing.T) {
	a := testApp(t)
	a.token.Scope = newReads
	job := &libraryJob{user: "old"}
	a.tasteJob = job
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		t.Fatal("canceled operation requested API")
		return nil, nil
	})
	ctx, stop := context.WithCancel(t.Context())
	stop()
	a.syncTaste(ctx, job, 0)
	if a.taste != nil {
		t.Fatal("published canceled download")
	}
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) { return response(429, "{}"), nil })
	a.syncTaste(t.Context(), job, 0)
	if a.taste != nil || a.apiRetryAt.Before(time.Now()) || job.next.IsZero() {
		t.Fatal("rate limit not respected")
	}
}
func TestTasteOptionalEndpointAndAccountSwitch(t *testing.T) {
	a := testApp(t)
	a.token.Scope = newReads
	job := &libraryJob{user: "owner"}
	a.tasteJob = job
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/v1/me/top/tracks" {
			b, _ := json.Marshal(map[string]any{"items": []savedSong{likedTest("Track", "Artist", "a")}})
			return response(200, string(b)), nil
		}
		return response(403, "{}"), nil
	})
	a.syncTaste(t.Context(), job, 0)
	if a.taste == nil || len(a.taste.songs) != 1 {
		t.Fatal("lost independent sources")
	}
	a.dropTaste(false)
	job = &libraryJob{user: "other"}
	a.tasteJob = job
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		a.dropTaste(true)
		return response(200, `{"items":[]}`), nil
	})
	a.syncTaste(t.Context(), job, 0)
	if a.taste != nil {
		t.Fatal("foreign cache reused")
	}
	if _, err := os.Stat(a.tastePath()); !os.IsNotExist(err) {
		t.Fatal("stale job published")
	}
}
