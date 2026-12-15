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
	URI      string   `json:"uri"`
	Name     string   `json:"name"`
	Duration int      `json:"duration_ms"`
	Artists  []credit `json:"artists"`
	Album    struct {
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
	startSeq uint64 // local transitions into playing, not Web API state
	Context  struct {
		URI         string `json:"uri"`
		Decorations struct {
			Identity struct {
				Name string `json:"name"`
			} `json:"identity"`
		} `json:"decorations"`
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

func (a *app) apiRequest(ctx context.Context, method, path string, data []byte, access string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, a.apiURL+path, bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+access)
	if a.proxyEnabled {
		req.Header.Set("X-Spotify-Proxy-Key", a.proxyKey)
	}
	return req, nil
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
		req, err := a.apiRequest(ctx, method, path, data, access)
		if err != nil {
			return err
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

type connectDevice struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	Active     bool   `json:"is_active"`
	Restricted bool   `json:"is_restricted"`
}

func (a *app) devices(ctx context.Context) ([]connectDevice, error) {
	var d struct {
		Devices []connectDevice `json:"devices"`
	}
	err := a.request(ctx, "GET", "/me/player/devices", nil, &d)
	return d.Devices, err
}

func (a *app) localDevice(ctx context.Context) (string, error) {
	devices, err := a.devices(ctx)
	if err != nil {
		return "", err
	}
	var id string
	if a.useSoloist && a.soloist != nil {
		s := &a.soloist.events
		s.mu.Lock()
		id = s.deviceID
		s.mu.Unlock()
	}
	name := a.deviceName()
	for _, dev := range devices {
		if dev.ID != "" && (id == "" || dev.ID == id) && dev.Name == name {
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
	} else if err := a.request(ctx, "GET", "/me/player", nil, &p); err != nil {
		return err
	}
	state := goyplugin.MediaState{Player: "spotify", Name: "Spotify", State: goyplugin.MediaStopped, Can: a.mediaCapabilities(), Error: a.last.Error}
	// Soloist reports the local receiver; only Web API snapshots need a name check.
	if p.Item.URI != "" && (a.useSoloist || p.Device.Name == a.deviceName()) {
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
	if state.Track.URI != "" {
		a.voiceProgress(p, time.Now())
	} else {
		a.voice.play = nil
	}
	a.setArtwork(state.Track.Image)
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

// Consume a search result once, only on the immediately following voice turn.
// A bare verb is not a title. Do not query the catalogue or learn the verb.
func (a *app) prepareCommand(c goyplugin.MediaCommand) (goyplugin.MediaCommand, catalogChoice, error) {
	at := a.searchAt
	a.searchAt = time.Time{}
	if c.Action == "play" && c.Source != "" {
		switch libraryKey(c.Source) {
		case "включи", "поставь", "включай", "да включи", "включи пожалуйста":
			a.heardMu.Lock()
			turn := a.heardTurn
			a.heardMu.Unlock()
			last := a.queryMemory
			choice := last.Choice
			q := strings.TrimSpace(c.Query)
			fresh := !at.IsZero() && at.Equal(last.At) && time.Since(at) <= 45*time.Second
			nextTurn := a.searchTurn != 0 && turn == a.searchTurn+1
			matches := q == "" || q == choice.Item.URI || libraryKey(q) == libraryKey(choice.Item.Name) || libraryKey(q) == libraryKey(last.Query)
			if !fresh || !nextTurn || !matches || strings.Contains(c.Source, "?") || choice.Item.URI == "" || (c.Kind != "" && c.Kind != choice.Kind) {
				return c, catalogChoice{}, errTrackUnclear
			}
			c.Source, c.Kind, c.Query = "", choice.Kind, choice.Item.Name
			return c, choice, nil
		}
	}
	c, err := a.musicRequest(c)
	var chosen catalogChoice
	if err == nil && c.Action == "play" && (c.Kind == "" || c.Kind == "artist" || c.Kind == "track") {
		chosen, _ = a.recalled(c.Source, false)
	}
	return c, chosen, err
}

func (a *app) commandLocked(ctx context.Context, c goyplugin.MediaCommand) error {
	if a.agentEnabled {
		a.checkRejection()
	}
	if c.Action == "stop" && a.useSoloist {
		// A cancelled login wait needs no receiver startup or recovery.
		if a.soloist == nil || !a.soloist.events.needsPause() {
			return nil
		}
	}
	if c.Action == "resume" && a.last.Track.URI == "" {
		c.Action = "play"
		c.Kind = "favorites"
		c.Query = ""
	}
	var learned catalogChoice
	var correctedKey string
	if c.Kind == "result" {
		if c.Action != "play" {
			return errors.New("результат поиска только для play")
		}
		var err error
		learned, err = a.selectedChoice(c.Query)
		if err != nil {
			return err
		}
		c.Source = ""
	} else if c.Source != "" {
		// Legacy hosts pass the utterance. Agent requests have typed arguments.
		a.checkRejection()
		if c.Source != "" && rejection(c.Source) {
			a.rejectPlay(time.Now())
			if c.Action == "play" {
				return errTrackUnclear
			}
		}
		if c.Action == "play" {
			var err error
			c.Source, correctedKey, err = a.correction(c.Source, c.Query, time.Now())
			if err != nil {
				return err
			}
			if correctedKey != "" {
				a.rejectPlay(time.Now())
			}
		}
		var normalizeErr error
		c, learned, normalizeErr = a.prepareCommand(c)
		if normalizeErr != nil {
			return normalizeErr
		}
		if learned.Kind == "" && c.Action == "play" && c.Kind == "artist" && c.Source != "" && !explicitTrackRequest(c.Source) && !groundedArtistEvidence(c.Source, c.Query, a.last.Track.Artist) {
			// Only the saved URI can back a damaged pronunciation, not a new
			// catalog search for a spelling suggested by the model.
			title, _ := trackRequest(c.Source)
			if name, ok := namedArtist(title); ok {
				learned, normalizeErr = a.matchPersonalArtist(name, c.Query, true)
				if normalizeErr != nil {
					return normalizeErr
				}
			}
			if learned.Kind == "" {
				return errors.New("Исполнитель не подтверждён исходной фразой. Уточните имя группы или исполнителя; музыка не изменена.")
			}
		}
	}
	// Changing queue order must never start or activate a receiver.
	if c.Action == "shuffle" || c.Action == "unshuffle" {
		return a.setShuffle(ctx, c.Action == "shuffle")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := a.ensureReceiver(ctx); err != nil {
		// A saved session may be in the startup window or first restart.
		// Never bypass backoff or retry a mutation, queue load or transfer.
		delay := time.Until(a.receiverRetryAt)
		if !a.useSoloist || err != errDeviceConnecting || (c.Action != "play" && c.Action != "resume") || delay <= 0 || delay > 5*time.Second {
			return err
		}
		if !waitSoloist(ctx, delay) {
			return ctx.Err()
		}
		if err := a.ensureReceiver(ctx); err != nil {
			return err
		}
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
		a.voiceLike(current.Item.URI, c.Action == "like", time.Now())
		a.libraryLike(current.Item, c.Action == "like")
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
		if learned.Kind != "" {
			body, err = catalogPlayback(learned)
		} else if (c.Kind == "track" || (c.Source != "" && explicitTrackRequest(c.Source))) && (c.Source != "" || (c.Query != "" && !strings.HasPrefix(c.Query, "spotify:") && !strings.HasPrefix(c.Query, "https://open.spotify.com/"))) {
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
			uri := command.ContextURI
			if len(command.URIs) == 1 {
				uri = command.URIs[0]
			}
			if (correctedKey != "" && a.voice.play != nil && a.voice.play.track == uri) || a.rejectedChoice(c.Source, uri) {
				return errTrackUnclear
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
		var before playback
		if err := a.soloistCommand(ctx, command, &before); err != nil {
			return err
		}
		if command.Action == "play" || command.Action == "resume" {
			if err := a.awaitSoloistPlayback(ctx, command, before); err != nil {
				return err
			}
			a.soloist.events.clearPlayPending()
		}
	} else {
		if a.receiver == nil || a.receiver.control == nil {
			return errors.New("в сборке отсутствует управление Connect-проигрывателем")
		}
		if err := a.receiver.control.command(ctx, a.receiver.done, command); err != nil {
			return err
		}
	}
	if c.Kind == "result" && learned.Kind != "playlist" && a.voice.user != "" {
		// Retain listening feedback for the actual selection, not the utterance.
		v := voiceEntry{URI: learned.Item.URI, Key: voiceHash(libraryKey(learned.Item.Name)), Name: learned.Item.Name}
		a.voice.play = &voicePlay{choice: v, requestedTitle: learned.Item.Name, explicitTitle: learned.Kind == "track", started: time.Now()}
	} else {
		a.voiceControl(c.Source, command, correctedKey, time.Now())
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
	var uri string
	if strings.HasPrefix(query, "spotify:") {
		uri = query
	} else if u, err := url.Parse(query); err == nil && u.Hostname() == "open.spotify.com" {
		parts := strings.Split(strings.Trim(u.Path, "/"), "/")
		if len(parts) != 2 {
			return nil, errors.New("неверная ссылка Spotify")
		}
		uri = "spotify:" + parts[0] + ":" + parts[1]
	}
	if uri != "" {
		if kind != "" && !strings.HasPrefix(uri, "spotify:"+kind+":") {
			return nil, errors.New("тип ссылки Spotify не совпадает с типом запроса")
		}
		return playURI(uri)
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
	var empty *playlistEntry
	for _, i := range items {
		if i.URI != "" {
			if kind == "playlist" {
				if i.empty() {
					if empty == nil {
						empty = &i
					}
					continue
				}
				return i.play()
			}
			return playURI(i.URI)
		}
	}
	if empty != nil {
		return empty.play()
	}
	return nil, errors.New("в Spotify ничего не найдено; уточните название")
}

func favoritePlaylistQuery(query string) bool {
	q := strings.Join(strings.Fields(strings.ToLower(query)), " ")
	q = strings.TrimPrefix(q, "плейлист ")
	switch q {
	case "треки из избранного", "любимые треки", "моих любимых треков", "мои любимые треки", "понравившиеся треки", "мои лайки", "любимое", "liked songs", "favorites":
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
