package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

func TestSpokenPersonalPlaylistRequestStaysPersonalAfterNormalization(t *testing.T) {
	c, err := normalizeRequest(goyplugin.MediaCommand{Action: "play", Kind: "playlist", Query: "мой плейлист", Source: "Включи мой плейлист."}, "")
	if err != nil || c.Kind != "playlist" || c.Query != "мой плейлист" || !personalPlaylistReference(c.Query) {
		t.Fatalf("lost personal reference: %+v %v", c, err)
	}
}

func TestPersonalPlaylistReferenceDoesNotSearchGlobalCatalog(t *testing.T) {
	for _, query := range []string{"мой плейлист", "мой", "мои плейлисты", "My Playlist"} {
		t.Run(query, func(t *testing.T) {
			a := testApp(t)
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method != "GET" || r.URL.Path != "/v1/me/playlists" {
					t.Fatalf("personal reference escaped to catalog/control: %s %s", r.Method, r.URL)
				}
				return response(200, `{"items":[{"name":"Пустой","uri":"spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa","items":{"total":0}},{"name":"Мои треки","uri":"spotify:playlist:bbbbbbbbbbbbbbbbbbbbbb","items":{"total":40}}]}`), nil
			})
			result, err := a.resolve(context.Background(), query, "playlist")
			if result != nil || err == nil || !strings.Contains(err.Error(), "Уточните") || !strings.Contains(err.Error(), "Мои треки") || strings.Contains(err.Error(), "Пустой") {
				t.Fatalf("missing useful clarification: %v %v", result, err)
			}
		})
	}
}

func TestLiteralSavedPersonalPlaylistNameStillWorks(t *testing.T) {
	a := testApp(t)
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/me/playlists" {
			t.Fatal("unexpected catalog search")
		}
		return response(200, `{"items":[{"name":"Мой плейлист","uri":"spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa","items":{"total":10}}]}`), nil
	})
	result, err := a.resolve(context.Background(), "мой плейлист", "playlist")
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(result)
	if string(data) != `{"context_uri":"spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa"}` {
		t.Fatal(string(data))
	}
}

func TestSavedTitleWinsOverModelFavoritesKind(t *testing.T) {
	a := testApp(t)
	c, err := normalizeRequest(goyplugin.MediaCommand{Action: "play", Kind: "favorites", Source: "Моя подборка.", Query: ""}, "")
	if err != nil {
		t.Fatal(err)
	}
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/me/playlists" {
			t.Fatalf("named playlist replaced by library: %s", r.URL)
		}
		return response(200, `{"items":[{"name":"Моя подборка","uri":"spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa","items":{"total":10}}]}`), nil
	})
	result, err := a.resolve(context.Background(), c.Query, c.Kind)
	if err != nil {
		t.Fatal(err)
	}
	data, _ := json.Marshal(result)
	if string(data) != `{"context_uri":"spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa"}` {
		t.Fatal(string(data))
	}
}

func TestEmptyPlaylistIsRejectedForBothCountFormats(t *testing.T) {
	for _, fromCatalog := range []bool{false, true} {
		for _, field := range []string{"items", "tracks"} {
			t.Run(fmt.Sprintf("catalog=%t/%s", fromCatalog, field), func(t *testing.T) {
				a := testApp(t)
				entry := fmt.Sprintf(`{"name":"Пустой","uri":"spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa","%s":{"total":0}}`, field)
				a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
					if r.Method != "GET" {
						t.Fatal("unexpected playback mutation")
					}
					if r.URL.Path == "/v1/me/playlists" {
						if fromCatalog {
							return response(200, `{"items":[]}`), nil
						}
						return response(200, `{"items":[`+entry+`]}`), nil
					}
					if fromCatalog && r.URL.Path == "/v1/search" {
						return response(200, `{"playlists":{"items":[`+entry+`]}}`), nil
					}
					t.Fatal("unexpected request", r.URL)
					return nil, nil
				})
				result, err := a.resolve(context.Background(), "Пустой", "playlist")
				if result != nil || err == nil || !strings.Contains(err.Error(), "пуст") {
					t.Fatalf("empty queue accepted: %v %v", result, err)
				}
			})
		}
	}
}

func TestSavedPlaylistOnNextPageAndUnknownSizeRemainPlayable(t *testing.T) {
	a := testApp(t)
	count := 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/v1/me/playlists" {
			t.Fatal("unexpected catalog search")
		}
		count++
		if r.URL.Query().Get("offset") == "0" {
			return response(200, `{"items":[],"next":"next-page"}`), nil
		}
		return response(200, `{"items":[{"name":"Мои треки","uri":"spotify:playlist:bbbbbbbbbbbbbbbbbbbbbb"}]}`), nil
	})
	result, err := a.resolve(context.Background(), "Мои треки", "playlist")
	if err != nil || result == nil || count != 2 {
		t.Fatalf("valid saved playlist rejected: %v %v (%d requests)", result, err, count)
	}
}
func TestAmbiguousFavoritesAndEmptyCatalogHit(t *testing.T) {
	a := testApp(t)
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/v1/me/playlists":
			return response(200, `{"items":[{"name":"Дорога","uri":"spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa"}]}`), nil
		case "/v1/search":
			return response(200, `{"playlists":{"items":[{"name":"A","uri":"spotify:playlist:aaaaaaaaaaaaaaaaaaaaaa","items":{"total":0}},{"name":"B","uri":"spotify:playlist:bbbbbbbbbbbbbbbbbbbbbb","tracks":{"total":8}}]}}`), nil
		default:
			return response(500, ""), nil
		}
	})
	if _, err := a.resolve(t.Context(), "мой плейлист", "favorites"); err == nil || !strings.Contains(err.Error(), "Дорога") {
		t.Error("missing clarification", err)
	}
	result, err := a.resolve(t.Context(), "rock", "playlist")
	if err != nil || !strings.Contains(fmt.Sprint(result), "spotify:playlist:bbbbbbbbbbbbbbbbbbbbbb") {
		t.Error(result, err)
	}
}
