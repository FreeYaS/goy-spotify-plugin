package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestMusicScaffoldingAndQuotedTitles(t *testing.T) {
	if title, artist := trackRequest("Включи «Night Signal» группы Example Band"); title != "night signal" || artist != "example band" {
		t.Fatal(title, artist)
	}
	for _, tc := range []struct{ source, want string }{
		{"Песня, девочка в Энс, ты знаешь?", "девочка в энс"},
		{"Песня «Девочка Ленсды».", "девочка ленсды"},
		{"Хорошо знаешь песню «Сидо Джудопащита Бигфуд».", "сидо джудопащита бигфуд"},
		{"Big food, песня.", "big food"},
		{"Ты знаешь песню Strange Lights?", "strange lights"},
		{"Включи песню «Ты знаешь»", "ты знаешь"},
		{"Включи песню Грустная песня", "грустная песня"},
		{"Включи «Песня»", "песня"},
		{"Включ «Битлз»", "битлз"},
		{"Включи «Включай свет»", "включай свет"},
		{"Поставь этот трек", "этот трек"},
	} {
		got, _ := trackRequest(tc.source)
		if got != tc.want {
			t.Errorf("%q → %q, want %q", tc.source, got, tc.want)
		}
	}
}

func TestAllWebAlternativesAreRankedBeforeSelection(t *testing.T) {
	a := testApp(t)
	queries := []string{}
	a.searchHints = func(context.Context, string) ([]string, error) {
		return []string{"Paint It Black Wednesday Addams", "ДЕВОЧКА УЭНСДЕЙ LIZOGUB"}, nil
	}
	want := song("ДЕВОЧКА УЭНСДЕЙ", "LIZOGUB", "b")
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query().Get("q")
		queries = append(queries, q)
		rows := []item{song("Девочка", "Unrelated Artist", "c")}
		if q == "Paint It Black Wednesday Addams" {
			rows = []item{song("Paint It Black", "Wednesday Addams", "a")}
		}
		if q == "ДЕВОЧКА УЭНСДЕЙ LIZOGUB" {
			rows = []item{want}
		}
		b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": rows}})
		return response(200, string(b)), nil
	})
	chosen, err := a.findCatalog(context.Background(), "unheard model suggestion", "Включи девочку в Wednesday.", false)
	if err != nil || chosen.Item.URI != want.URI {
		t.Fatal(chosen, err, queries)
	}
	if len(queries) > 5 || !strings.Contains(strings.Join(queries, "|"), "Paint It Black") || !strings.Contains(strings.Join(queries, "|"), "LIZOGUB") {
		t.Fatal(queries)
	}
}

func TestRankingIsSoftAndCompleteTitlesBeatCommonWord(t *testing.T) {
	for _, tc := range []struct {
		query string
		rows  []catalogChoice
		want  string
	}{
		{"девочка ленсды", []catalogChoice{{Item: song("Девочка", "Other Artist", "a"), Kind: "track", Web: true}, {Item: song("ДЕВОЧКА УЭНСДЕЙ", "LIZOGUB", "b"), Kind: "track", Web: true}}, "b"},
		{"night signal", []catalogChoice{{Item: song("Night", "Artist One", "a"), Kind: "track", Web: true}, {Item: song("Night Signal", "Artist Two", "b"), Kind: "track", Web: true}}, "b"},
		{"completely damaged speech", []catalogChoice{{Item: song("Verified Web Title", "Verified Artist", "b"), Kind: "track", Query: "Verified Web Title Verified Artist", Web: true}}, "b"},
	} {
		got, _, ok := rankCatalog(tc.query, "", tc.rows, musicQueryMemory{})
		if !ok || got.Item.URI != "spotify:track:"+strings.Repeat(tc.want, 22) {
			t.Fatal(tc.query, got, ok)
		}
	}
}

func TestClarificationUsesRecentQueryAndDoesNotLeakIntoNewRequest(t *testing.T) {
	a := testApp(t)
	prior := catalogChoice{Item: song("BIGFOOT", "SIDODGI DUBOSHIT", "a"), Kind: "track", Query: "SIDODGI DUBOSHIT BIGFOOT", Web: true}
	a.queryMemory = musicQueryMemory{Query: "сидо джудопащита бигфуд", Choice: prior, At: time.Now()}
	p := a.clarification("big food")
	if p.Query == "" {
		t.Fatal("phonetic clarification lost")
	}
	native := catalogChoice{Item: song("Big Food", "Other Artist", "b"), Kind: "track"}
	got, _, ok := rankCatalog("big food", "", []catalogChoice{native, prior}, p)
	if !ok || got.Item.URI != prior.Item.URI {
		t.Fatal("clarification changed artist", got)
	}
	if a.clarification("another song").Query != "" {
		t.Fatal("artist leaked into independent song")
	}
	a.queryMemory.At = time.Now().Add(-3 * time.Minute)
	if a.clarification("big food").Query != "" {
		t.Fatal("expired context used")
	}
}

func TestMusicQuestionSearchDoesNotPlayOrInventArtist(t *testing.T) {
	a := testApp(t)
	a.registerMusicSearch()
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.Method != "GET" || !strings.HasSuffix(r.URL.Path, "/search") {
			t.Fatal("read-only search touched playback", r.Method, r.URL.Path)
		}
		if strings.Contains(r.URL.Query().Get("q"), "Invented Artist") {
			t.Fatal("model artist reached search")
		}
		b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []item{song("Night Signal", "Real Artist", "a")}}})
		return response(200, string(b)), nil
	})
	a.heardText = "Ты знаешь песню Night Signal?"
	a.heardAt = time.Now()
	before := a.last
	out, err := a.findMusicTool(context.Background(), json.RawMessage(`{"query":"Invented Artist other song"}`))
	if err != nil || !strings.Contains(out, "Night Signal") || !strings.Contains(out, "Real Artist") {
		t.Fatal(out, err)
	}
	if a.last.Track.URI != before.Track.URI || a.last.State != before.State {
		t.Fatal("question changed playback")
	}
}

func TestClarificationCanReturnToRecentTopicAndPartialGuessIsNotCached(t *testing.T) {
	a := testApp(t)
	old := musicQueryMemory{Query: "crystal signal", Choice: catalogChoice{Item: song("Crystal Signal", "First Artist", "a"), Kind: "track"}, At: time.Now()}
	recent := musicQueryMemory{Query: "another name", Choice: catalogChoice{Item: song("Another Name", "Second Artist", "b"), Kind: "track"}, At: time.Now()}
	a.queryHistory = []musicQueryMemory{old, recent}
	a.queryMemory = recent
	if a.clarification("cristal signal").Choice.Item.URI != old.Choice.Item.URI {
		t.Fatal("topic switch lost recent matching request")
	}
	if cacheableCatalog("crystal signal", song("Crystal", "Other Artist", "c")) {
		t.Fatal("partial title poisons cache")
	}
}

func TestRequestedRecording(t *testing.T) {
	const title = "With a Little Help From My Friends"
	cover := song(title, "Sérgio Mendes", "a")
	for _, tc := range []struct {
		request, edition string
		missing          bool
	}{
		{"Beatles " + title, " - 2017 Mix", false}, {title + " The Beatles", " - Remastered 2009", false}, {"Битлз " + title, " - Deluxe Edition", false},
		{title + " от Beatles", " - 2017 Mix", false}, {"Beatles " + title, "", true}, {title + " группы Битлз", "", true},
	} {
		t.Run(tc.request+tc.edition, func(t *testing.T) {
			a := testApp(t)
			want := song(title+tc.edition, "The Beatles", "b")
			a.searchHints = func(context.Context, string) ([]string, error) { return []string{"The Beatles " + title}, nil }
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				rows := []item{cover, song(title+" - 2017 Mix", "Joe Cocker", "c"), song("Yesterday", "The Beatles", "d")}
				if !tc.missing {
					rows = append(rows, want)
				}
				b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": rows}})
				return response(200, string(b)), nil
			})
			c, err := a.findCatalog(t.Context(), "Beatles "+title, "Включи "+tc.request+".", false)
			if tc.missing {
				if err != errTrackUnclear {
					t.Fatalf("missing recording got %s: %v", trackDescription(c.Item), err)
				}
				return
			}
			if err != nil || c.Item.URI != want.URI {
				t.Fatalf("wrong recording: %s (%v)", trackDescription(c.Item), err)
			}
		})
	}
}

func TestDiscoveryIsNotAuthorization(t *testing.T) {
	a := testApp(t)
	a.searchHints = func(context.Context, string) ([]string, error) {
		return []string{"Mr. Blue Sky Electric Light Orchestra"}, nil
	}
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []item{song("Blue Sky & The Painter", "Bastille", "x")}}})
		return response(200, string(b)), nil
	})
	if c, err := a.findCatalog(t.Context(), "", "Включи трек Зелёная река.", false); err != errTrackUnclear {
		t.Fatal("unrelated web result accepted", c, err)
	}
}

func TestTrackRequestStopsAtFollowUp(t *testing.T) {
	const title = "With a Little Help From My Friends"
	for _, suffix := range []string{" скажи название альбома", ", расскажи об исполнителе", " и назови альбом"} {
		name, artist := trackRequest("Включи трек " + title + suffix)
		if name != libraryKey(title) || artist != "" {
			t.Error(name, artist)
		}
	}
	for _, s := range []string{"Включи трек Скажи мне", "Включи «Скажи мне»"} {
		if name, _ := trackRequest(s); name != "скажи мне" {
			t.Error(s, name)
		}
	}
}
func TestNamedRecordingBeatsPreviousCover(t *testing.T) {
	for _, tc := range []struct{ query, title, artist, cover string }{
		{"Queen Yesterday", "Yesterday", "Queen", "The Beatles"},
		{"Кино Кукушка", "Кукушка", "Кино", "Полина Гагарина"},
	} {
		cover := catalogChoice{Kind: "track", Item: song(tc.title, tc.cover, "a"), familiar: 100}
		for _, prev := range []musicQueryMemory{{}, {Query: tc.title, Choice: cover, At: time.Now()}} {
			pool := []catalogChoice{cover}
			if c, _, ok := rankCatalog(tc.query, "", pool, prev); ok {
				t.Errorf("%q: selected %s instead of asking (previous %q)", tc.query, trackDescription(c.Item), prev.Query)
			}
			wanted := catalogChoice{Kind: "track", Item: song(tc.title, tc.artist, "b")}
			if c, _, ok := rankCatalog(tc.query, "", append(pool, wanted), prev); !ok || c.Item.URI != wanted.Item.URI {
				t.Errorf("%q: lost exact artist to %s (previous %q)", tc.query, trackDescription(c.Item), prev.Query)
			}
		}
	}
}

func TestSearchSharesAlbumWithDialog(t *testing.T) {
	a := testApp(t)
	hit := song("Don't Stop Me Now", "Queen", "a")
	hit.Album.Name = "Jazz"
	a.httpClient.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []item{hit}}})
		return response(200, string(b)), nil
	})
	out, err := a.findMusicTool(t.Context(), json.RawMessage(`{"query":"Don't Stop Me Now"}`))
	if err != nil || !strings.Contains(out, `"Album":"Jazz"`) {
		t.Fatal(out, err)
	}
}
