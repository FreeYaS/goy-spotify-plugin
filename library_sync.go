package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const libraryInterval = 12 * time.Hour

type libraryJob struct {
	user   string
	next   time.Time // zero while running
	cancel context.CancelFunc
}
type libraryFile struct {
	User    string
	Updated time.Time
	Songs   []savedSong
}

func (a *app) libraryPath() string { return filepath.Join(a.p.DataDir, "liked-v1.json") }

// Called under mu by the existing player loop. No extra idle timer or daemon.
func (a *app) pollLibrary(user string) {
	a.loadRecall(user)
	a.pollTaste(user)
	if j := a.libraryJob; j != nil {
		if j.user != user {
			a.dropLibrary(true)
		} else if j.next.IsZero() || time.Now().Before(j.next) {
			return
		}
	}
	if user == "" || a.settingsError != "" || time.Now().Before(a.apiRetryAt) {
		return
	}
	ctx, cancel := context.WithCancel(a.ctx)
	j := &libraryJob{user: user, cancel: cancel}
	a.libraryJob = j
	go func() { defer cancel(); a.syncLibrary(ctx, j) }()
}
func (a *app) dropLibrary(erase bool) {
	if j := a.libraryJob; j != nil && j.cancel != nil {
		j.cancel()
	}
	a.libraryJob = nil
	a.library = nil
	a.selection = agentSelection{}
	if erase {
		_ = os.Remove(a.libraryPath())
	}
}

// Never publish a partial page set or a download from a previous login.
func (a *app) syncLibrary(ctx context.Context, j *libraryJob) {
	path := a.libraryPath()
	a.mu.Lock()
	cold := a.library == nil
	a.mu.Unlock()
	if cold {
		var saved libraryFile
		if f, err := os.Open(path); err == nil {
			err = json.NewDecoder(io.LimitReader(f, 32<<20)).Decode(&saved)
			f.Close()
			if err == nil && saved.User == j.user && time.Since(saved.Updated) >= 0 && time.Since(saved.Updated) < libraryInterval {
				l := indexLibrary(saved.Songs)
				a.mu.Lock()
				defer a.mu.Unlock()
				if a.libraryJob == j && ctx.Err() == nil {
					a.library = l
					j.next = saved.Updated.Add(libraryInterval)
					a.p.Log.Printf("spotify library: cache tracks=%d artists=%d", len(l.songs), len(l.artists))
				}
				return
			}
		}
	}
	songs, err := a.downloadLibrary(ctx, j)
	if err != nil {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.libraryJob == j && ctx.Err() == nil {
			j.next = time.Now().Add(30 * time.Minute)
			a.p.Log.Printf("spotify library: sync deferred: %v", err)
		}
		return
	}
	l := indexLibrary(songs)
	now := time.Now()
	f, err := os.CreateTemp(a.p.DataDir, ".liked-*")
	if err == nil {
		defer os.Remove(f.Name())
		err = json.NewEncoder(f).Encode(libraryFile{j.user, now, songs})
		if closeErr := f.Close(); err == nil {
			err = closeErr
		}
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.libraryJob != j || ctx.Err() != nil {
		return
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	a.library = l
	j.next = now.Add(libraryInterval)
	a.p.Log.Printf("spotify library: synced tracks=%d artists=%d persisted=%t", len(l.songs), len(l.artists), err == nil)
}

type libraryPage struct {
	Total *int `json:"total"`
	Items []struct {
		Track savedSong `json:"track"`
	} `json:"items"`
}

func (a *app) downloadLibrary(ctx context.Context, j *libraryJob) ([]savedSong, error) {
	var songs []savedSong
	total := -1
	for offset := 0; ; {
		if offset > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(time.Second):
			}
		}
		var page libraryPage
		if err := a.fetchProfilePage(ctx, j, fmt.Sprintf("/me/tracks?limit=50&offset=%d", offset), &page); err != nil {
			return nil, err
		}
		if page.Total == nil || *page.Total < 0 || *page.Total > 100000 ||
			total >= 0 && total != *page.Total || len(page.Items) == 0 && offset < *page.Total ||
			offset+len(page.Items) > *page.Total {
			return nil, errors.New("inconsistent saved tracks page")
		}
		total = *page.Total
		for _, row := range page.Items {
			t := row.Track
			if strings.HasPrefix(t.URI, "spotify:track:") && t.Name != "" && len(t.Artists) > 0 {
				songs = append(songs, t)
			}
		}
		offset += len(page.Items)
		if offset == total {
			if total > 0 && len(songs) == 0 {
				return nil, errors.New("no readable saved tracks")
			}
			return songs, nil
		}
	}
}

// Refresh through the regular account path, but never hold the player lock
// while downloading a page or decoding the full Spotify response.
var errOptionalSource = errors.New("profile source unavailable")

func (a *app) fetchProfilePage(ctx context.Context, j *libraryJob, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	a.mu.Lock()
	if (a.libraryJob != j && a.tasteJob != j) || time.Now().Before(a.apiRetryAt) || ctx.Err() != nil {
		a.mu.Unlock()
		return errors.New("sync interrupted")
	}
	access, err := a.access(ctx)
	client := a.httpClient

	var req *http.Request
	if err == nil {
		req, err = a.apiRequest(ctx, "GET", path, nil, access)
	}
	a.mu.Unlock()
	if err != nil {
		return errors.New("account not ready")
	}
	res, err := client.Do(req)
	if err != nil {
		return errors.New("library unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode == 429 {
		retry := time.Now().Add(retryAfter(res.Header.Get("Retry-After"), time.Now()))
		a.mu.Lock()
		if (a.libraryJob == j || a.tasteJob == j) && retry.After(a.apiRetryAt) {
			a.apiRetryAt = retry
		}
		a.mu.Unlock()
	}
	if res.StatusCode == 403 || res.StatusCode == 404 {
		return errOptionalSource
	}
	if res.StatusCode != 200 {
		return fmt.Errorf("profile HTTP %d", res.StatusCode)
	}
	if err = json.NewDecoder(io.LimitReader(res.Body, 2<<20)).Decode(out); err != nil {
		return errors.New("invalid profile page")
	}
	return nil
}

// A confirmed like wins over an older in-flight download. Invalidate the
// disk file instead of rewriting the full library on every button press.
func (a *app) libraryLike(t item, liked bool) {
	if a.library == nil && a.libraryJob == nil {
		return
	}
	l, j := a.library, a.libraryJob
	selection := a.selection
	a.dropLibrary(true)
	// Playlist results are independent of changes to saved tracks.
	maps.DeleteFunc(selection.ids, func(_ string, c catalogChoice) bool { return c.Kind != "playlist" })
	if len(selection.ids) > 0 {
		a.selection = selection
	}
	if j != nil && !j.next.IsZero() {
		a.libraryJob = &libraryJob{user: j.user, next: j.next}
	}
	if l == nil {
		l = indexLibrary(nil)
	}
	a.library = l
	// Update just the affected title and artist counters, not the full index.
	for i, s := range l.songs {
		if s.URI != t.URI {
			continue
		}
		if liked {
			return
		}
		key := libraryKey(s.Name)
		ids := l.titles[key]
		for n, id := range ids {
			if id == i {
				ids = append(ids[:n], ids[n+1:]...)
				break
			}
		}
		if len(ids) == 0 {
			delete(l.titles, key)
			l.removeSound(key)
		} else {
			l.titles[key] = ids
		}
		for _, ar := range s.Artists {
			name := libraryKey(ar.Name)
			a := l.artists[name]
			a.count--
			if a.count <= 0 {
				l.removeArtist(name)
			} else {
				l.artists[name] = a
			}
		}
		last := len(l.songs) - 1
		if last != i {
			l.songs[i] = l.songs[last]
			moved := l.titles[libraryKey(l.songs[i].Name)]
			for n, id := range moved {
				if id == last {
					moved[n] = i
					break
				}
			}
		}
		l.songs[last] = savedSong{}
		l.songs = l.songs[:last]
		return
	}
	if liked && t.Name != "" && len(t.Artists) > 0 {
		l.songs = append(l.songs, savedSong{Name: t.Name, URI: t.URI, Artists: t.Artists, Duration: t.Duration})
		l.add(len(l.songs) - 1)
	}
}
