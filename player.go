package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

var capabilities = []string{"play", "pause", "resume", "next", "previous", "stop", "like", "unlike", "seek"}

type item struct {
	URI      string `json:"uri"`
	Name     string `json:"name"`
	Duration int    `json:"duration_ms"`
	Artists  []struct {
		Name string `json:"name"`
	} `json:"artists"`
	Album struct {
		Name   string `json:"name"`
		Images []struct {
			URL string `json:"url"`
		} `json:"images"`
	} `json:"album"`
	External struct {
		Spotify string `json:"spotify"`
	} `json:"external_urls"`
}
type playback struct {
	Context struct {
		URI string `json:"uri"`
	} `json:"context"`
	Playing  bool  `json:"is_playing"`
	Shuffle  *bool `json:"shuffle_state"`
	Progress int   `json:"progress_ms"`
	Device   struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	} `json:"device"`
	Item item `json:"item"`
}

// Keep HTTP throttling separate from restarting the Connect receiver.
func retryAfter(raw string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseInt(raw, 10, 64); err == nil && seconds >= 0 {
		const maxDuration = time.Duration(1<<63 - 1)
		if seconds > int64(maxDuration/time.Second) {
			return maxDuration
		}
		if seconds == 0 {
			return time.Second
		}
		return time.Duration(seconds) * time.Second
	}
	if date, err := http.ParseTime(raw); err == nil && date.After(now) {
		return date.Sub(now)
	}
	return 30 * time.Second
}
func (a *app) rateLimitError() error {
	seconds := int64(math.Ceil(time.Until(a.apiRetryAt).Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	return fmt.Errorf("Spotify ограничил частоту запросов. Повторная попытка через %d сек.", seconds)
}

type spotifyHTTPError struct {
	status    int
	operation string
}

func (e *spotifyHTTPError) Error() string {
	return fmt.Sprintf("Spotify вернул ошибку %d (%s)", e.status, e.operation)
}

func (a *app) request(ctx context.Context, method, path string, body, out any) error {
	if a.settingsError != "" {
		return errors.New(a.settingsError)
	}
	if time.Now().Before(a.apiRetryAt) {
		return a.rateLimitError()
	}
	for attempt := 0; attempt < 2; attempt++ {
		access, err := a.access(ctx)
		if err != nil {
			return err
		}
		var data []byte
		if body != nil {
			data, err = json.Marshal(body)
			if err != nil {
				return err
			}
		}
		req, err := http.NewRequestWithContext(ctx, method, a.apiURL+path, bytes.NewReader(data))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+access)
		if a.proxyEnabled {
			req.Header.Set("X-Spotify-Proxy-Key", a.proxyKey)
		}
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		res, err := a.httpClient.Do(req)
		if err != nil {
			return errors.New("Spotify недоступен; проверьте интернет на колонке")
		}
		if a.proxyEnabled && (res.StatusCode == 401 || res.StatusCode == 403) && !strings.Contains(res.Header.Get("Content-Type"), "application/json") {
			res.Body.Close()
			return errors.New("Spotify-прокси отклонил подключение: проверьте служебный ключ и разрешённый IP колонки.")
		}
		if res.StatusCode == 401 && attempt == 0 {
			res.Body.Close()
			a.token.Expires = time.Time{}
			continue
		}
		if res.StatusCode == 429 {
			a.apiRetryAt = time.Now().Add(retryAfter(res.Header.Get("Retry-After"), time.Now()))
		}
		if res.StatusCode < 200 || res.StatusCode >= 300 {
			res.Body.Close()
			switch res.StatusCode {
			case 403:
				return errors.New("Spotify запретил действие: проверьте Premium, разрешения приложения и список пользователей Dev Mode")
			case 404:
				return errors.New("Spotify Connect ещё не готов; повторите через несколько секунд")
			case 429:
				return a.rateLimitError()
			default:
				operation := "запрос к аккаунту"
				switch strings.Split(path, "?")[0] {
				case "/me/player":
					if method == "GET" {
						operation = "состояние устройства"
					} else {
						operation = "активация устройства"
					}
				case "/me/player/devices":
					operation = "поиск устройства"
				}
				if strings.HasPrefix(path, "/search?") {
					operation = "поиск музыки"
				}
				if strings.HasPrefix(path, "/me/player/play?") {
					operation = "загрузка очереди"
				}
				return &spotifyHTTPError{status: res.StatusCode, operation: operation}
			}
		}
		if out != nil && res.StatusCode != 204 {
			err = json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(out)
			if err == io.EOF {
				err = nil
			}
		}
		res.Body.Close()
		return err
	}
	return errors.New("подключите Spotify заново")
}

var errDeviceConnecting = errors.New("Колонка ещё подключается к Spotify Connect. Повторите через несколько секунд.")

func (a *app) localDevice(ctx context.Context) (string, error) {
	var d struct {
		Devices []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"devices"`
	}
	if err := a.request(ctx, "GET", "/me/player/devices", nil, &d); err != nil {
		return "", err
	}
	for _, dev := range d.Devices {
		if a.useSoloist && a.soloist != nil {
			a.soloist.events.mu.Lock()
			id := a.soloist.events.deviceID
			a.soloist.events.mu.Unlock()
			if id != "" && dev.ID != id {
				continue
			}
		}
		if dev.Name == a.deviceName() && dev.ID != "" {
			return dev.ID, nil
		}
	}
	return "", errDeviceConnecting
}
func (a *app) syncPlayback(ctx context.Context) error {
	var p playback
	if a.useSoloist {
		if a.soloist == nil {
			return nil
		}
		_, _, p = a.soloist.events.snapshot()
		p.Device.Name = a.deviceName()
	} else if err := a.request(ctx, "GET", "/me/player", nil, &p); err != nil {
		return err
	}
	state := goyplugin.MediaState{Player: "spotify", Name: "Spotify", State: goyplugin.MediaStopped, Can: a.mediaCapabilities(), Error: a.last.Error}
	if p.Device.Name == a.deviceName() && p.Item.URI != "" {
		state.Shuffle = p.Shuffle
		state.State = goyplugin.MediaPaused
		if p.Playing {
			state.State = goyplugin.MediaPlaying
		}
		artists := []string{}
		for _, ar := range p.Item.Artists {
			artists = append(artists, ar.Name)
		}
		state.Track = goyplugin.MediaTrack{URI: p.Item.URI, URL: p.Item.External.Spotify, Title: p.Item.Name, Artist: strings.Join(artists, ", "), Album: p.Item.Album.Name, Duration: float64(p.Item.Duration) / 1000, Position: float64(p.Progress) / 1000}
		if len(p.Item.Album.Images) > 0 {
			state.Track.Image = p.Item.Album.Images[len(p.Item.Album.Images)-1].URL
		}
		if a.last.Track.URI == state.Track.URI {
			state.Track.Liked = a.last.Track.Liked
		}
		if a.last.Track.URI != state.Track.URI || state.Track.Liked == nil {
			var liked []bool
			if err := a.request(ctx, "GET", "/me/library/contains?uris="+url.QueryEscape(state.Track.URI), nil, &liked); err == nil && len(liked) > 0 {
				state.Track.Liked = &liked[0]
			}
		}
	}
	if err := a.p.MediaUpdate(ctx, state); err != nil {
		return err
	}
	a.last = state
	return nil
}

// A new command cancels the previous search before waiting for session state.
// Network work is serialized, but accepting play never waits on the account lock.
func (a *app) cancelOperation() {
	a.operationMu.Lock()
	defer a.operationMu.Unlock()
	a.operationSeq++
	if a.operationCancel != nil {
		a.operationCancel()
		a.operationCancel = nil
	}
}
func (a *app) command(ctx context.Context, c goyplugin.MediaCommand) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	a.operationMu.Lock()
	a.operationSeq++
	seq := a.operationSeq
	if a.operationCancel != nil {
		a.operationCancel()
	}
	operation, cancel := context.WithTimeout(a.ctx, 20*time.Second)
	a.operationCancel = cancel
	a.operationMu.Unlock()
	execute := func() error {
		defer cancel()
		a.mu.Lock()
		defer a.mu.Unlock()
		if err := operation.Err(); err != nil {
			return err
		}
		if c.Action == "play" || c.Action == "resume" {
			a.reportOperation(operation, true, "")
		}
		err := a.commandLocked(operation, c)
		a.operationMu.Lock()
		current := seq == a.operationSeq
		a.operationMu.Unlock()
		if !current {
			return err
		}
		if operation.Err() != nil {
			reportCtx, stop := context.WithTimeout(a.ctx, time.Second)
			defer stop()
			a.lastError = "Spotify не завершил запрос вовремя. Повторите просьбу."
			a.reportOperation(reportCtx, false, a.lastError)
			return operation.Err()
		}
		if err != nil {
			a.lastError = err.Error()
			a.reportOperation(operation, false, err.Error())
		} else {
			a.lastError = ""
			a.reportOperation(operation, false, "")
		}
		return err
	}
	if c.Action == "play" || c.Action == "resume" {
		a.operationWG.Add(1)
		go func() { defer a.operationWG.Done(); _ = execute() }()
		return nil
	}
	// Short native controls keep their immediate error/result contract.
	return execute()
}
func (a *app) reportOperation(ctx context.Context, pending bool, message string) {
	state := a.last
	if state.Player == "" {
		state = goyplugin.MediaState{Player: "spotify", Name: "Spotify", State: goyplugin.MediaStopped, Can: a.mediaCapabilities()}
	}
	state.Pending = pending
	state.Error = message
	if a.p.MediaUpdate(ctx, state) == nil {
		a.last = state
	}
}
func (a *app) commandLocked(ctx context.Context, c goyplugin.MediaCommand) error {
	if c.Action == "resume" && a.last.Track.URI == "" {
		c.Action = "play"
		c.Kind = "favorites"
		c.Query = ""
	}
	var normalizeErr error
	c, normalizeErr = normalizeRequest(c, a.last.Track.Artist)
	if normalizeErr != nil {
		return normalizeErr
	}
	if c.Action == "play" && c.Kind == "artist" && c.Source != "" && !explicitTrackRequest(c.Source) && !groundedArtistEvidence(c.Source, c.Query, a.last.Track.Artist) {
		return errors.New("Исполнитель не подтверждён исходной фразой. Уточните имя группы или исполнителя; музыка не изменена.")
	}
	// Changing queue order must never start or activate a receiver.
	if c.Action == "shuffle" || c.Action == "unshuffle" {
		return a.setShuffle(ctx, c.Action == "shuffle")
	}
	if err := a.ensureReceiver(ctx); err != nil {
		return err
	}
	if c.Action == "like" || c.Action == "unlike" {
		device, err := a.localDevice(ctx)
		if err != nil {
			return err
		}
		var current playback
		if a.useSoloist && a.soloist != nil {
			if !a.soloist.events.ownerOK.Load() {
				return errors.New(pairingRequired)
			}
			_, _, current = a.soloist.events.snapshot()
		} else if err = a.request(ctx, "GET", "/me/player", nil, &current); err != nil {
			return err
		}
		if current.Device.ID != device || !strings.HasPrefix(current.Item.URI, "spotify:track:") {
			return errors.New("на колонке сейчас нет трека для лайка")
		}
		if strings.HasPrefix(c.Query, "spotify:track:") && c.Query != current.Item.URI {
			return errors.New("Трек изменился; лайк не отправлен другому треку")
		}
		method := "PUT"
		if c.Action == "unlike" {
			method = "DELETE"
		}
		if err = a.request(ctx, method, "/me/library?uris="+url.QueryEscape(current.Item.URI), nil, nil); err != nil {
			return err
		}
		if a.last.Track.URI == current.Item.URI {
			liked := c.Action == "like"
			a.last.Track.Liked = &liked
			if err = a.p.MediaUpdate(ctx, a.last); err != nil {
				return err
			}
		}
		a.signal()
		return nil
	}
	command := nativeCommand{Action: c.Action}
	switch c.Action {
	case "play":
		var body any
		var err error
		if (c.Kind == "track" || (c.Source != "" && explicitTrackRequest(c.Source))) && (c.Source != "" || (c.Query != "" && !strings.HasPrefix(c.Query, "spotify:") && !strings.HasPrefix(c.Query, "https://open.spotify.com/"))) {
			body, err = a.resolveTrack(ctx, c.Query, c.Source)
		} else {
			body, err = a.resolve(ctx, c.Query, c.Kind)
		}
		if err != nil {
			return err
		}
		if body == nil {
			command.Action = "resume"
		} else {
			b, err := json.Marshal(body)
			if err != nil {
				return err
			}
			if err = json.Unmarshal(b, &command); err != nil {
				return err
			}
		}
	case "resume", "pause", "stop", "next", "previous":
	case "seek":
		if c.Position < 0 || math.IsNaN(c.Position) || math.IsInf(c.Position, 0) || c.Position > 86400 {
			return errors.New("неверная позиция трека")
		}
		command.PositionMS = int64(c.Position * 1000)
	default:
		return errors.New("Spotify не поддерживает это действие")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if a.useSoloist {
		_, _, before := a.soloist.events.snapshot()
		if err := a.soloistCommand(ctx, command); err != nil {
			return err
		}
		if command.Action == "play" || command.Action == "resume" {
			if err := a.awaitSoloistPlayback(ctx, command, before.Item.URI); err != nil {
				return err
			}
		}
		a.signal()
		return nil
	}
	if a.receiver == nil || a.receiver.control == nil {
		return errors.New("в сборке отсутствует управление Connect-проигрывателем")
	}
	if err := a.receiver.control.command(ctx, a.receiver.done, command); err != nil {
		return err
	}
	a.signal()
	return nil
}

func playURI(uri string) (any, error) {
	parts := strings.Split(uri, ":")
	if len(parts) != 3 || parts[0] != "spotify" || len(parts[2]) != 22 {
		return nil, errors.New("неверная ссылка Spotify")
	}
	for _, c := range parts[2] {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9') {
			return nil, errors.New("неверная ссылка Spotify")
		}
	}
	switch parts[1] {
	case "track":
		return map[string]any{"uris": []string{uri}}, nil
	case "playlist", "album", "artist":
		return map[string]any{"context_uri": uri}, nil
	}
	return nil, errors.New("этот тип Spotify не поддерживается")
}
func (a *app) resolve(ctx context.Context, query, kind string) (any, error) {
	query = strings.TrimSpace(query)
	// The model can mistake a spoken personal playlist title for Favorites.
	// Preserve an exact saved title before choosing Spotify's liked library.
	if kind == "favorites" && query != "" && !favoritePlaylistQuery(query) {
		p, _, err := a.savedPlaylist(ctx, query)
		if err != nil {
			return nil, err
		}
		if p != nil {
			return p.play()
		}
	}
	if kind == "favorites" || (kind == "playlist" && favoritePlaylistQuery(query)) {
		return a.favoritesContext(ctx)
	}
	if query == "" {
		var current playback
		if err := a.request(ctx, "GET", "/me/player", nil, &current); err != nil {
			return nil, err
		}
		if current.Device.Name == a.deviceName() && current.Item.URI != "" {
			return nil, nil
		}
		var saved struct {
			Items []struct {
				Track item `json:"track"`
			} `json:"items"`
		}
		if err := a.request(ctx, "GET", "/me/tracks?limit=10", nil, &saved); err != nil {
			return nil, err
		}
		uris := []string{}
		for _, entry := range saved.Items {
			if entry.Track.URI != "" {
				uris = append(uris, entry.Track.URI)
			}
		}
		if len(uris) == 0 {
			return a.resolve(ctx, "поп", "genre")
		}
		return map[string]any{"uris": uris}, nil
	}
	if strings.HasPrefix(query, "spotify:") {
		return playURI(query)
	}
	if u, err := url.Parse(query); err == nil && u.Hostname() == "open.spotify.com" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) == 2 {
			return playURI("spotify:" + parts[0] + ":" + parts[1])
		}
		return nil, errors.New("неверная ссылка Spotify")
	}
	if len([]rune(query)) > 300 {
		return nil, errors.New("слишком длинный музыкальный запрос")
	}
	if kind == "" {
		kind = "track"
		lower := strings.ToLower(query)
		for _, prefix := range []string{"плейлист ", "playlist ", "альбом ", "album ", "исполнитель ", "artist ", "жанр ", "genre "} {
			if strings.HasPrefix(lower, prefix) {
				query = strings.TrimSpace(query[len(prefix):])
				kind = map[string]string{"плейлист ": "playlist", "playlist ": "playlist", "альбом ": "album", "album ": "album", "исполнитель ": "artist", "artist ": "artist", "жанр ": "genre", "genre ": "genre"}[prefix]
				break
			}
		}
	}
	if kind == "track" {
		return a.resolveTrack(ctx, query, "")
	}
	if kind == "artist" {
		return a.resolveCatalog(ctx, query, "", true)
	}
	if kind == "genre" {
		genres := map[string]string{"рок": "rock", "джаз": "jazz", "поп": "pop", "классика": "classical", "электроника": "electronic", "хип-хоп": "hip-hop", "рэп": "hip-hop", "блюз": "blues", "метал": "metal", "техно": "techno", "инди": "indie"}
		if g := genres[strings.ToLower(query)]; g != "" {
			query = g
		}
		q := url.Values{"q": {"genre:" + query}, "type": {"track"}, "limit": {"10"}}
		var results struct {
			Tracks struct {
				Items []item `json:"items"`
			} `json:"tracks"`
		}
		if err := a.request(ctx, "GET", "/search?"+q.Encode(), nil, &results); err != nil {
			return nil, err
		}
		uris := []string{}
		for _, t := range results.Tracks.Items {
			if t.URI != "" {
				uris = append(uris, t.URI)
			}
		}
		if len(uris) == 0 {
			return nil, errors.New("в этом жанре ничего не найдено; уточните жанр")
		}
		return map[string]any{"uris": uris}, nil
	}
	switch kind {
	case "track", "playlist", "album", "artist":
	default:
		return nil, errors.New("тип поиска: трек, плейлист, альбом, исполнитель или жанр")
	}
	// Exact saved playlist names win over unrelated catalog search results.
	if kind == "playlist" {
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
	}
	q := url.Values{"q": {query}, "type": {kind}, "limit": {"5"}}
	var results map[string]struct {
		Items []playlistEntry `json:"items"`
	}
	if err := a.request(ctx, "GET", "/search?"+q.Encode(), nil, &results); err != nil {
		return nil, err
	}
	items := results[kind+"s"].Items
	if kind == "artist" {
		items = results["artists"].Items
	}
	for _, i := range items {
		if i.URI != "" {
			if kind == "playlist" {
				return i.play()
			}
			return playURI(i.URI)
		}
	}
	return nil, errors.New("в Spotify ничего не найдено; уточните название")
}

func favoritePlaylistQuery(query string) bool {
	q := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	q = strings.TrimPrefix(q, "плейлист ")
	switch q {
	case "любимые треки", "моих любимых треков", "мои любимые треки", "понравившиеся треки", "мои лайки", "любимое", "liked songs", "favorites":
		return true
	}
	return false
}
func (a *app) favoritesContext(ctx context.Context) (any, error) {
	user := a.binding().User
	if user == "" {
		var profile struct {
			ID string `json:"id"`
		}
		if err := a.request(ctx, "GET", "/me", nil, &profile); err != nil {
			return nil, err
		}
		user = profile.ID
	}
	if user == "" || len(user) > 128 {
		return nil, errors.New("Spotify не подтвердил владельца избранного")
	}
	for _, r := range user {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '_' || r == '-' || r == '.') {
			return nil, errors.New("Неверный идентификатор Spotify")
		}
	}
	return map[string]any{"context_uri": "spotify:user:" + user + ":collection"}, nil
}
