package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Secondary signals are bounded samples, not an archive of listening history.
// Store each track once, without play timestamps or playlist names.
const personalPlaylists = 5

type tasteFile struct {
	Account string
	Updated time.Time
	Songs   []savedSong
	Artists []credit
	Weight  map[string]int
}

func (a *app) tastePath() string { return filepath.Join(a.p.DataDir, "taste-v1.json") }
func (a *app) dropTaste(erase bool) {
	if j := a.tasteJob; j != nil && j.cancel != nil {
		j.cancel()
	}
	a.tasteJob = nil
	a.taste = nil
	if erase {
		_ = os.Remove(a.tastePath())
	}
}
func (a *app) pollTaste(user string) {
	if j := a.tasteJob; j != nil && j.user != user {
		a.dropTaste(true)
	}
	if user == "" || !a.token.personalized() {
		if a.tasteJob != nil {
			a.dropTaste(true)
		}
		return
	}
	if j := a.tasteJob; j != nil && (j.next.IsZero() || time.Now().Before(j.next)) {
		return
	}
	// Let the primary saved-track import finish first.
	if a.libraryJob == nil || a.libraryJob.next.IsZero() || !time.Now().Before(a.libraryJob.next) || a.libraryJob.user != user || a.settingsError != "" || time.Now().Before(a.apiRetryAt) {
		return
	}
	ctx, cancel := context.WithCancel(a.ctx)
	j := &libraryJob{user: user, cancel: cancel}
	a.tasteJob = j
	go func() { defer cancel(); a.syncTaste(ctx, j, time.Second) }()
}
func (a *app) syncTaste(ctx context.Context, j *libraryJob, delay time.Duration) {
	var file tasteFile
	path := a.tastePath()
	account := voiceHash(j.user)
	cached := false
	if f, err := os.Open(path); err == nil {
		err = json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(&file)
		f.Close()
		age := time.Since(file.Updated)
		cached = err == nil && file.Account == account && age >= 0 && age < libraryInterval && file.Weight != nil && len(file.Songs) <= 150+50*personalPlaylists && len(file.Artists) <= 150
	}
	var tmp string
	if !cached {
		file = tasteFile{Account: account, Weight: make(map[string]int)}
		if err := a.downloadTaste(ctx, j, delay, &file); err != nil {
			a.mu.Lock()
			defer a.mu.Unlock()
			if a.tasteJob == j && ctx.Err() == nil {
				j.next = time.Now().Add(time.Hour)
				a.p.Log.Printf("spotify taste: deferred: %v", err)
			}
			return
		}
		file.Updated = time.Now()
		if f, err := os.CreateTemp(a.p.DataDir, ".taste-*"); err == nil {
			defer os.Remove(f.Name())
			err = json.NewEncoder(f).Encode(file)
			if f.Close() == nil && err == nil {
				tmp = f.Name()
			}
		}
	}
	l := indexLibrary(file.Songs)
	l.weights = file.Weight
	for _, ar := range file.Artists {
		l.addArtist(ar)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if ctx.Err() != nil || a.tasteJob != j || !a.token.personalized() {
		return
	}
	if tmp != "" {
		if err := os.Rename(tmp, path); err != nil {
			a.p.Log.Print("spotify taste: cache write failed")
		}
	}
	a.taste = l
	j.next = file.Updated.Add(libraryInterval)
	a.p.Log.Printf("spotify taste: tracks=%d artists=%d cached=%t", len(l.songs), len(l.artists), cached)
}

func (a *app) downloadTaste(ctx context.Context, j *libraryJob, delay time.Duration, f *tasteFile) error {
	// A forbidden optional endpoint must not disable the other signals. Network
	// failures and rate limits abort the batch; never replace a good cache then.
	calls, ok := 0, 0
	get := func(path string, out any) error {
		if calls > 0 && delay > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		calls++
		err := a.fetchProfilePage(ctx, j, path, out)
		if errors.Is(err, errOptionalSource) {
			return nil
		}
		if err == nil {
			ok++
		}
		return err
	}
	addSong := func(s savedSong, w int) {
		if _, err := playURI(s.URI); err != nil || !strings.HasPrefix(s.URI, "spotify:track:") || len(s.Artists) == 0 || s.Name == "" {
			return
		}
		if f.Weight[s.URI] == 0 {
			f.Songs = append(f.Songs, s)
		}
		f.Weight[s.URI] = max(f.Weight[s.URI], w)
	}
	addArtists := func(artists []credit, w int) {
		for _, ar := range artists {
			if _, err := playURI(ar.URI); err != nil || !strings.HasPrefix(ar.URI, "spotify:artist:") || ar.Name == "" {
				continue
			}
			if f.Weight[ar.URI] == 0 {
				f.Artists = append(f.Artists, ar)
			}
			f.Weight[ar.URI] = max(f.Weight[ar.URI], w)
		}
	}
	for _, period := range []string{"short_term", "long_term"} {
		var artists struct{ Items []credit }
		var tracks struct{ Items []savedSong }
		params := "?limit=50&time_range=" + period
		if err := get("/me/top/artists"+params, &artists); err != nil {
			return err
		}
		addArtists(artists.Items, 3)
		if err := get("/me/top/tracks"+params, &tracks); err != nil {
			return err
		}
		for _, t := range tracks.Items {
			addSong(t, 4)
		}
	}
	var recent struct{ Items []struct{ Track savedSong } }
	if err := get("/me/player/recently-played?limit=50", &recent); err != nil {
		return err
	}
	for _, row := range recent.Items {
		addSong(row.Track, 1)
	}
	var following struct{ Artists struct{ Items []credit } }
	if err := get("/me/following?type=artist&limit=50", &following); err != nil {
		return err
	}
	addArtists(following.Artists.Items, 2)
	var playlists struct {
		Items []struct {
			ID    string
			Owner struct{ ID string }
		}
	}
	if err := get("/me/playlists?limit=50", &playlists); err != nil {
		return err
	}
	n := 0
	for _, pl := range playlists.Items {
		if _, err := playURI("spotify:playlist:" + pl.ID); err != nil || pl.Owner.ID != j.user {
			continue
		}
		var list struct {
			Items []struct{ Item, Track savedSong }
		}
		if err := get("/playlists/"+pl.ID+"/items?limit=50", &list); err != nil {
			return err
		}
		for _, row := range list.Items {
			t := row.Item
			if t.URI == "" {
				t = row.Track
			}
			addSong(t, 1)
		}
		n++
		if n == personalPlaylists {
			break
		}
	}
	if ok == 0 {
		return errors.New("no readable taste sources")
	}
	return nil
}
