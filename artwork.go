package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sync"
	"time"
)

var artworkPath = regexp.MustCompile(`^/image/[a-f0-9]{20,128}$`)

func validArtwork(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && u.Scheme == "https" && u.Host == "i.scdn.co" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && u.RawPath == "" && artworkPath.MatchString(u.Path)
}

// Do not queue image requests behind playback commands. Retain at most one
// small cover, and share a single HTTP read among concurrent callers.
const maxCachedCover = 64 << 10

type artworkSlot struct {
	sync.Mutex
	source    string
	transport http.RoundTripper
	fetch     *coverFetch
}
type coverFetch struct {
	done chan struct{}
	data []byte
	err  error
}

func (a *app) setArtwork(source string) {
	slot := &a.cover
	slot.Lock()
	defer slot.Unlock()
	if slot.source != source {
		slot.source, slot.transport, slot.fetch = source, a.httpClient.Transport, nil
	}
}

func (a *app) artwork(ctx context.Context, in json.RawMessage) (any, error) {
	var q struct {
		Player string `json:"player"`
		Source string `json:"source"`
	}
	if len(in) > 1024 || json.Unmarshal(in, &q) != nil || q.Player != "spotify" || !validArtwork(q.Source) {
		return nil, errors.New("unsupported artwork")
	}
	slot := &a.cover
	slot.Lock()
	if slot.source != q.Source {
		slot.Unlock()
		return nil, errors.New("track artwork changed")
	}
	f := slot.fetch
	if f == nil {
		f = &coverFetch{done: make(chan struct{})}
		slot.fetch = f
		transport := slot.transport
		slot.Unlock()
		f.data, f.err = fetchCover(ctx, transport, q.Source)
		slot.Lock()
		if slot.fetch != f {
			f.err = errors.New("track artwork changed")
		} else if f.err != nil || len(f.data) > maxCachedCover {
			slot.fetch = nil
		} else if cap(f.data) > maxCachedCover {
			// ReadAll can overallocate; a known length also has a trailing probe byte.
			data := make([]byte, len(f.data))
			copy(data, f.data)
			f.data = data
		}
		close(f.done)
		slot.Unlock()
	} else {
		slot.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-f.done:
		}
	}
	if f.err != nil {
		return nil, f.err
	}
	slot.Lock()
	current := slot.source == q.Source
	slot.Unlock()
	if !current {
		return nil, errors.New("track artwork changed")
	}
	return struct {
		Data []byte `json:"data"`
	}{f.data}, nil
}

func fetchCover(ctx context.Context, transport http.RoundTripper, source string) ([]byte, error) {
	client := http.Client{Transport: transport, Timeout: 4 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	req, e := http.NewRequestWithContext(ctx, "GET", source, nil)
	if e != nil {
		return nil, e
	}
	res, e := client.Do(req)
	if e != nil {
		return nil, errors.New("artwork unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.ContentLength > 512<<10 {
		return nil, errors.New("artwork unavailable")
	}
	var data []byte
	if res.ContentLength > 0 {
		data = make([]byte, res.ContentLength+1)
		n, err := io.ReadFull(res.Body, data)
		if n != int(res.ContentLength) || !errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, errors.New("artwork size mismatch")
		}
		return data[:n], nil
	}
	data, e = io.ReadAll(io.LimitReader(res.Body, (512<<10)+1))
	if e != nil || len(data) > 512<<10 {
		return nil, errors.New("artwork exceeds limit")
	}
	return data, nil
}

// Discover optional media points once. Older cores can still play music.
func (a *app) registerOptionalMedia(ctx context.Context) {
	// Older cores cannot pass validated result IDs. Agent hosts only listen
	// for explicit playback rejection.
	defer func() {
		if a.agentEnabled {
			a.registerAgent()
			a.p.On("dialog.heard", a.agentRejectionEvent)
		} else {
			a.registerMusicSearch()
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	points, err := a.p.Points(ctx)
	if err != nil {
		a.p.Log.Printf("optional media capabilities unavailable")
		return
	}
	for _, point := range points {
		switch point.Name {
		case "history.clear_choices":
			a.agentEnabled = true
		case "media.artwork":
			a.p.ReplaceWhen(point.Name, map[string]string{"player": "spotify"}, a.artwork)
		case "media.artist_match":
			a.p.ReplaceWhen(point.Name, map[string]string{"player": "spotify"}, a.artistMatch)
		}
	}
}
