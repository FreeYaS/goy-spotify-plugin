package main

import (
	"context"
	"encoding/json"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"strings"
	"time"
)

func (a *app) registerMusicSearch() {
	a.p.Prompt = "искать и распознавать песни в Spotify. На вопросы «знаешь песню», «что за трек» используй spotify_find_music, а не догадки или обычный веб-поиск. Этот поиск не включает музыку; включай только по просьбе. При уточнении повтори поиск. Найденное название и исполнитель доступны для следующего «включи её» через music play"
	a.p.On("dialog.heard", func(_ string, raw json.RawMessage) {
		var in struct {
			Text string `json:"text"`
		}
		if json.Unmarshal(raw, &in) != nil {
			return
		}
		a.heardMu.Lock()
		a.heardText = in.Text
		a.heardAt = time.Now()
		a.heardMu.Unlock()
	})
	a.p.Tool(goyplugin.Tool{Name: "spotify_find_music", Description: "Поиск и распознавание песни без воспроизведения. Обязательно вызывай на «знаешь песню [имя]», «что за песня» и уточнения названия; даже когда не узнаёшь искажённое имя. Передай текущую просьбу как услышана целиком, не добавляй исполнителя от себя. После результата ответь названием и исполнителем. Не включай до просьбы включить.", Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"]}`)}, a.findMusicTool)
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
	if time.Since(a.heardAt) < 30*time.Second && strings.TrimSpace(a.heardText) != "" {
		source = a.heardText
	}
	a.heardMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 16*time.Second)
	defer cancel()
	a.mu.Lock()
	defer a.mu.Unlock()
	chosen, err := a.findCatalog(ctx, in.Query, source, false)
	if err != nil {
		return "", err
	}
	out := struct {
		Found, Playing     bool
		Title, Artist, URI string
	}{Found: true, Title: chosen.Item.Name, URI: chosen.Item.URI}
	for i, ar := range chosen.Item.Artists {
		if i > 0 {
			out.Artist += ", "
		}
		out.Artist += ar.Name
	}
	if chosen.Kind == "artist" {
		out.Artist = chosen.Item.Name
	}
	data, _ := json.Marshal(out)
	return "Найдено в каталоге Spotify. Воспроизведение не запускалось. Ответь найденными названием и исполнителем; по следующей просьбе включить используй music play с этим URI: " + string(data), nil
}
