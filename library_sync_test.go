package main

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"
	"time"
)

func TestLibraryBeforeSoloistReady(t *testing.T) {
	a := testApp(t)
	a.useSoloist = true
	if err := os.MkdirAll(a.soloistData(), 0700); err != nil {
		t.Fatal(err)
	}
	testPlaybackBinding(t, a, "owner")
	a.receiverRetryAt = time.Now().Add(time.Hour)
	raw, _ := json.Marshal(libraryFile{User: "owner", Updated: time.Now(), Songs: []savedSong{likedTest("Invisible", "Duran Duran", "a")}})
	if err := os.WriteFile(a.libraryPath(), raw, 0600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { defer close(done); a.run() }()
	defer func() { a.cancel(); <-done }()
	a.signal()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		a.mu.Lock()
		ready := a.library != nil && len(a.library.songs) == 1 && a.soloist == nil
		a.mu.Unlock()
		if ready {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("cached library unavailable with player offline")
}

func TestLibrarySync(t *testing.T) {
	a := testApp(t)
	hit := likedTest("Invisible", "Duran Duran", "a")
	calls := 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if !a.mu.TryLock() {
			t.Fatal("download blocks controls")
		}
		a.mu.Unlock()
		calls++
		if r.URL.Path != "/v1/me/tracks" || r.Method != "GET" || r.URL.Query().Get("offset") != "0" {
			t.Fatal(r.URL)
		}
		raw, _ := json.Marshal(map[string]any{"total": 1, "items": []any{map[string]any{"track": hit}}})
		return response(200, string(raw)), nil
	})
	sync := func(user string) {
		job := &libraryJob{user: user}
		a.libraryJob = job
		a.syncLibrary(t.Context(), job)
	}
	sync("user1")
	if a.library == nil || len(a.library.songs) != 1 || calls != 1 {
		t.Fatal(a.library, calls)
	}
	f, err := os.Stat(a.libraryPath())
	if err != nil || f.Mode().Perm() != 0600 {
		t.Fatal(f, err)
	}
	a.library = nil
	sync("user1")
	if a.library == nil || calls != 1 {
		t.Fatal("cold start did not use private cache")
	}
	a.httpClient.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return response(200, `{"total":100,"items":[]}`), nil })
	sync("user1")
	if len(a.library.songs) != 1 {
		t.Fatal("partial sync replaced complete index")
	}
	a.library = nil
	sync("user2")
	if a.library != nil {
		t.Fatal("another account's library loaded")
	}
	a.httpClient.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		r := response(429, "")
		r.Header.Set("Retry-After", "60")
		return r, nil
	})
	sync("user2")
	if time.Until(a.apiRetryAt) < 50*time.Second {
		t.Fatal("missing backoff")
	}
	if err := a.clearBinding(); err != nil || a.library != nil || a.libraryJob != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(a.libraryPath()); !os.IsNotExist(err) {
		t.Fatal("cache not removed", err)
	}
}
func TestLibraryLike(t *testing.T) {
	a := testApp(t)
	a.library = indexLibrary(nil)
	hit := song("Invisible", "Duran Duran", "a")
	a.libraryLike(hit, true)
	a.libraryLike(hit, true)
	if len(a.library.titles["invisible"]) != 1 || a.library.artists["duran duran"].count != 1 {
		t.Fatal("not added exactly once")
	}
	a.libraryLike(hit, false)
	if len(a.library.titles) != 0 || len(a.library.artists) != 0 {
		t.Fatal("stale after unlike")
	}
}

func TestLibraryPagesAndIsolation(t *testing.T) {
	a := testApp(t)
	j := &libraryJob{user: "old"}
	a.libraryJob = j
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		var hit savedSong
		switch r.URL.Query().Get("offset") {
		case "0":
			hit = likedTest("First", "One", "a")
		case "1":
			hit = likedTest("Second", "Two", "b")
		default:
			t.Fatal("wrong offset")
		}
		raw, _ := json.Marshal(map[string]any{"total": 2, "items": []any{map[string]any{"track": hit}}})
		return response(200, string(raw)), nil
	})
	a.syncLibrary(t.Context(), j)
	if a.library == nil || len(a.library.songs) != 2 || len(a.library.titles["second"]) != 1 {
		t.Fatal("missed later page")
	}
	a.httpClient.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		a.dropLibrary(true)
		a.libraryJob = &libraryJob{user: "new"}
		return response(200, `{"total":0,"items":[]}`), nil
	})
	a.syncLibrary(t.Context(), j)
	if a.library != nil {
		t.Fatal("stale download published")
	}
	if _, err := os.Stat(a.libraryPath()); !os.IsNotExist(err) {
		t.Fatal("stale cache", err)
	}
}
func TestLibraryDoesNotReplaceGoodCacheWithMissingData(t *testing.T) {
	a := testApp(t)
	a.library = indexLibrary([]savedSong{likedTest("Old", "Singer", "a")})
	j := &libraryJob{user: "me"}
	a.libraryJob = j
	a.httpClient.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return response(200, `{"total":1,"items":[{"missing":null}]}`), nil
	})
	a.syncLibrary(t.Context(), j)
	if len(a.library.songs) != 1 {
		t.Fatal("unknown API response wiped valid cache")
	}
}
