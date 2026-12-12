package main

import (
	"context"
	"encoding/json"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"strings"
	"time"
)

// Do not queue a voice turn behind a running Spotify network request.
// This optional point never starts a search or updates playback state.
func (a *app) artistMatch(ctx context.Context, raw json.RawMessage) (any, error) {
	var in struct{ Player, Query string }
	var out struct {
		Matched bool `json:"matched"`
	}
	if json.Unmarshal(raw, &in) != nil || in.Player != "spotify" || len(in.Query) > 120 || ctx.Err() != nil || !a.mu.TryLock() {
		return out, nil
	}
	defer a.mu.Unlock()
	if genericMusicRequest(in.Query) || conversationalTrackReference(in.Query) || favoritePlaylistQuery(in.Query) {
		return out, nil
	}
	c, err := a.personalArtist(in.Query)
	out.Matched = err == nil && c.Kind == "artist"
	return out, nil
}

func (a *app) registerMusicSearch() {
	a.p.Prompt = "искать и распознавать песни в Spotify. На вопросы «знаешь песню», «что за трек» используй spotify_find_music, а не догадки или обычный веб-поиск. Этот поиск не включает музыку; включай только по просьбе. На «включи [название]» сразу вызывай music play, не spotify_find_music. Найденное название и исполнитель доступны для следующего «включи её» через music play"
	a.p.On("dialog.heard", a.dialogMusicEvent)
	a.p.On("dialog.answer", a.dialogMusicEvent)
	a.p.Tool(goyplugin.Tool{Name: "spotify_find_music", Description: "Поиск и распознавание песни без воспроизведения. Обязательно вызывай на «знаешь песню [имя]», «что за песня» и уточнения названия; даже когда не узнаёшь искажённое имя. Передай текущую просьбу как услышана целиком, не добавляй исполнителя от себя. После результата ответь названием и исполнителем. Не включай до просьбы включить.", Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)}, a.findMusicTool)
}

// Keep only the offered credit, never the dialog. A short confirmation is
// meaningful only in the turn immediately following a specific offer.
func (a *app) dialogMusicEvent(event string, raw json.RawMessage) {
	var in struct{ Text string }
	if json.Unmarshal(raw, &in) != nil {
		return
	}
	a.heardMu.Lock()
	defer a.heardMu.Unlock()
	if event == "dialog.heard" {
		a.heardText, a.heardAt = in.Text, time.Now()
		a.heardTurn++
		return
	}
	a.offerArtist = ""
	if len(in.Text) > 4096 {
		return
	}
	text := strings.ToLower(in.Text)
	for _, cue := range []string{"включу версию ", "включить версию ", "поставлю версию ", "поставить версию "} {
		if _, tail, ok := strings.Cut(text, cue); ok {
			name, _, _ := strings.Cut(strings.TrimLeft(tail, "«„“\""), "»")
			if i := strings.IndexAny(name, "”“,.!?;\"\n"); i >= 0 {
				name = name[:i]
			}
			if len(name) <= 120 && !strings.Contains(name, " или ") {
				a.offerArtist = libraryKey(strings.TrimPrefix(name, "от "))
				a.offerAt, a.offerTurn = time.Now(), a.heardTurn+1
			}
			return
		}
	}
}
func (a *app) findMusicTool(ctx context.Context, raw json.RawMessage) (string, error) {
	var in struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(raw, &in); err != nil {
		return "", err
	}
	source := in.Query
	a.heardMu.Lock()
	var turn uint64
	if time.Since(a.heardAt) < 30*time.Second && strings.TrimSpace(a.heardText) != "" {
		source = a.heardText
		turn = a.heardTurn
	}
	a.heardMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 16*time.Second)
	defer cancel()
	a.mu.Lock()
	defer a.mu.Unlock()
	a.searchAt = time.Time{}
	source, _, err := a.correction(source, in.Query, time.Now())
	if err != nil {
		return "", err
	}
	chosen, err := a.findCatalog(ctx, in.Query, source, false)
	if err != nil {
		return "", err
	}
	out := struct {
		Found, Playing     bool
		Title, Artist, URI string
		Album              string `json:",omitempty"`
	}{Found: true, Title: chosen.Item.Name, URI: chosen.Item.URI, Album: chosen.Item.Album.Name}
	for i, ar := range chosen.Item.Artists {
		if i > 0 {
			out.Artist += ", "
		}
		out.Artist += ar.Name
	}
	if chosen.Kind == "artist" {
		out.Artist = chosen.Item.Name
	}
	a.searchAt, a.searchTurn = a.queryMemory.At, turn
	data, _ := json.Marshal(out)
	return "Найдено в каталоге Spotify. Воспроизведение не запускалось. Если уже попросили включить — сразу вызови music play, не спрашивай повторно. Если только искали — назови результат без запуска: " + string(data), nil
}
