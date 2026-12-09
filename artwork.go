package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"time"
)

var artworkPath = regexp.MustCompile(`^/image/[a-f0-9]{20,128}$`)

func validArtwork(raw string) bool {
	u, e := url.Parse(raw)
	return e == nil && u.Scheme == "https" && u.Host == "i.scdn.co" && u.User == nil && u.RawQuery == "" && u.Fragment == "" && u.RawPath == "" && artworkPath.MatchString(u.Path)
}

// artwork uses Spotify's already configured transport. Account credentials stay
// in this plugin and are never attached to the public CDN request.
func (a *app) artwork(ctx context.Context, in json.RawMessage) (any, error) {
	var q struct {
		Player string `json:"player"`
		Source string `json:"source"`
	}
	if len(in) > 1024 || json.Unmarshal(in, &q) != nil || q.Player != "spotify" || !validArtwork(q.Source) {
		return nil, errors.New("unsupported artwork")
	}
	a.mu.Lock()
	if a.last.Track.Image != q.Source {
		a.mu.Unlock()
		return nil, errors.New("track artwork changed")
	}
	client := *a.httpClient
	a.mu.Unlock()
	client.Timeout = 4 * time.Second
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, e := http.NewRequestWithContext(ctx, "GET", q.Source, nil)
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
	data, e := io.ReadAll(io.LimitReader(res.Body, (512<<10)+1))
	if e != nil || len(data) > 512<<10 {
		return nil, errors.New("artwork exceeds limit")
	}
	return struct {
		Data []byte `json:"data"`
	}{data}, nil
}

// Older API-1 cores have no artwork point. Keep playback available there.
func (a *app) registerOptionalArtwork(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	points, err := a.p.Points(ctx)
	if err != nil {
		a.p.Log.Printf("optional artwork capability unavailable")
		return
	}
	for _, point := range points {
		if point.Name == "media.artwork" {
			a.p.ReplaceWhen("media.artwork", map[string]string{"player": "spotify"}, a.artwork)
			return
		}
	}
}
