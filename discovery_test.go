package main

import (
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

func TestDiscoveryUsesSearchEvidenceWithoutHistory(t *testing.T) {
	a := testApp(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	c, p := net.Pipe()
	defer c.Close()
	defer p.Close()
	calls := []string{}
	core := goyplugin.NewConn(c, c, func(_ context.Context, method string, raw json.RawMessage) (any, error) {
		var in struct {
			Point string          `json:"point"`
			Input json.RawMessage `json:"input"`
		}
		if method != "point.call" {
			t.Errorf("unexpected method %s", method)
		}
		_ = json.Unmarshal(raw, &in)
		calls = append(calls, in.Point)
		switch in.Point {
		case "web.search":
			var req map[string]string
			_ = json.Unmarshal(in.Input, &req)
			if strings.Contains(req["query"], "Включи") || !strings.Contains(req["query"], "«кристал кваер»") {
				t.Error("command scaffolding leaked into entity search")
			}
			return map[string]string{"text": "Найдено: Crystal Choir — музыкальная группа."}, nil
		case "llm.chat":
			var req struct {
				Messages []struct{ Role, Content string }
			}
			_ = json.Unmarshal(in.Input, &req)
			if len(req.Messages) != 2 || !strings.Contains(req.Messages[1].Content, "Crystal Choir") {
				t.Error("search evidence missing or history included")
			}
			return map[string]string{"content": "```json\n{\"queries\":[\"Crystal Choir\"]}\n```"}, nil
		}
		t.Errorf("unexpected point %s", in.Point)
		return nil, nil
	})
	go core.Run(ctx)
	go a.p.Serve(ctx, p, p)
	if err := core.Call(ctx, "initialize", goyplugin.InitParams{ID: "spotify", Dir: a.p.Dir, DataDir: a.p.DataDir}, nil); err != nil {
		t.Fatal(err)
	}
	hints, err := a.modelSearchHints(ctx, "Включи кристал кваер")
	if err != nil || len(hints) != 1 || hints[0] != "Crystal Choir" || strings.Join(calls, ",") != "web.search,llm.chat" {
		t.Fatal(hints, err, calls)
	}
}

func TestArtistPhoneticsKeepAllNameParts(t *testing.T) {
	for _, raw := range []string{"велил склад", "валил склад", "велил скват"} {
		if _, ok := chooseArtist(raw, []item{{Name: "VELIAL SQUAD", URI: "spotify:artist:aaaaaaaaaaaaaaaaaaaaaa"}}); !ok {
			t.Errorf("%q score %.2f", raw, nameScore(raw, "VELIAL SQUAD"))
		}
	}
	if _, ok := chooseArtist("велил склад", []item{{Name: "SIDODGI DUBOSHIT", URI: "spotify:artist:aaaaaaaaaaaaaaaaaaaaaa"}}); ok {
		t.Fatal("unrelated artist accepted")
	}
}
