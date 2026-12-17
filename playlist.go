package main

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

func (a *app) savedPlaylist(ctx context.Context, query string) (*playlistEntry, []playlistEntry, error) {
	var saved []playlistEntry
	for offset := 0; offset < 100; offset += 50 {
		var page struct {
			Items []playlistEntry `json:"items"`
			Next  string          `json:"next"`
		}
		if err := a.request(ctx, "GET", "/me/playlists?limit=50&offset="+strconv.Itoa(offset), nil, &page); err != nil {
			return nil, nil, err
		}
		saved = append(saved, page.Items...)
		for _, p := range page.Items {
			if strings.EqualFold(p.Name, query) && p.URI != "" {
				return &p, saved, nil
			}
		}
		if page.Next == "" {
			break
		}
	}
	return nil, saved, nil
}

// A nil result without an error leaves the caller's fallback in effect.
func (a *app) resolveSavedPlaylist(ctx context.Context, query string) (any, error) {
	p, saved, err := a.savedPlaylist(ctx, query)
	if err != nil {
		return nil, err
	}
	if p != nil {
		return p.play()
	}
	if personalPlaylistReference(query) {
		return nil, clarifyPersonalPlaylist(saved)
	}
	return nil, nil
}

type playlistCount struct {
	Total *int `json:"total"`
}

type playlistEntry struct {
	item
	PlaylistItems  *playlistCount `json:"items"`
	PlaylistTracks *playlistCount `json:"tracks"`
}

func (p playlistEntry) empty() bool {
	// Spotify uses items.total in newer responses and tracks.total in older
	// ones. Missing metadata is unknown, not an empty playlist.
	if p.PlaylistItems != nil && p.PlaylistItems.Total != nil {
		return *p.PlaylistItems.Total == 0
	}
	return p.PlaylistTracks != nil && p.PlaylistTracks.Total != nil && *p.PlaylistTracks.Total == 0
}

func (p playlistEntry) play() (any, error) {
	if p.empty() {
		return nil, fmt.Errorf("Плейлист «%s» пуст. Назовите другой плейлист.", p.Name)
	}
	return playURI(p.URI)
}

func personalPlaylistReference(query string) bool {
	switch strings.Join(strings.Fields(strings.ToLower(query)), " ") {
	case "мой", "мои", "мой плейлист", "мои плейлисты", "my", "my playlist", "my playlists":
		return true
	}
	return false
}

func clarifyPersonalPlaylist(saved []playlistEntry) error {
	names := []string{}
	seen := map[string]bool{}
	for _, p := range saved {
		name := strings.TrimSpace(p.Name)
		if name != "" && p.URI != "" && !p.empty() && !seen[name] {
			names = append(names, "«"+name+"»")
			seen[name] = true
			if len(names) == 5 {
				break
			}
		}
	}
	if len(names) == 0 {
		return errors.New("Уточните название личного плейлиста или укажите его ссылку Spotify.")
	}
	return fmt.Errorf("Уточните, какой личный плейлист включить: %s.", strings.Join(names, ", "))
}
