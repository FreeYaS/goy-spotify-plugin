package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

func song(title, artist, id string) item {
	c := item{Name: title, URI: "spotify:track:" + strings.Repeat(id, 22)}
	c.Artists = append(c.Artists, credit{Name: artist})
	return c
}
func TestArtistOriginalSpellingNeedsExactCatalogName(t *testing.T) {
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"QUEEN", true}, {"Queen + Adam Lambert", false}, {"The Queen", false}, {"Queens", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := testApp(t)
			a.searchHints = func(context.Context, string) ([]string, error) {
				t.Fatal("original artist spelling triggered a second model lookup")
				return nil, nil
			}
			calls := 0
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				q := r.URL.Query()
				if q.Get("type") != "artist" || !strings.EqualFold(q.Get("q"), "Queen") {
					t.Fatalf("unexpected search %v", q)
				}
				return response(200, `{"artists":{"items":[{"name":"Queen Tribute","uri":"spotify:artist:aaaaaaaaaaaaaaaaaaaaaa"},{"name":"`+tc.name+`","uri":"spotify:artist:bbbbbbbbbbbbbbbbbbbbbb"}]},"tracks":{"items":[{"name":"Queen","uri":"spotify:track:cccccccccccccccccccccc"}]}}`), nil
			})
			out, err := a.resolve(t.Context(), "Queen", "artist")
			if calls != 1 {
				t.Fatalf("%d searches", calls)
			}
			if !tc.ok {
				if err != errTrackUnclear || out != nil {
					t.Fatal("non-exact artist accepted", out, err)
				}
				return
			}
			body, ok := out.(map[string]any)
			if err != nil || !ok || body["context_uri"] != "spotify:artist:bbbbbbbbbbbbbbbbbbbbbb" || body["expected_artist"] != tc.name {
				t.Fatal(out, err)
			}
		})
	}
}

func TestArtistSearchHonorsSpokenName(t *testing.T) {
	const matchedURI = "spotify:artist:aaaaaaaaaaaaaaaaaaaaaa"
	for _, tc := range []struct {
		q, result, hint string
		ok              bool
	}{
		{"The Beatles", "The Beatles", "", true},
		{"Битлз", "The Beatles", "", true},
		{"Битлз", "The Beatles", "The Beatles", true},
		{"Вудкит", "Woodkid", "Woodkid", true},
		{"Вудкит", "Woodkid Tribute", "Woodkid", false},
		{"Вудкит", "Woodstock", "Woodstock", false},
		{"Митлз", "MitiS", "MitiS", false},
		{"Битлз", "IOWA", "IOWA Бьёт бит", false},
		{"The Beatles", "The Beatles Revival", "The Beatles Revival", false},
	} {
		t.Run(tc.q+"/"+tc.result+"/"+tc.hint, func(t *testing.T) {
			a := testApp(t)
			a.searchHints = func(context.Context, string) ([]string, error) {
				if tc.hint == "" {
					t.Fatal("unnecessary web search")
				}
				return []string{tc.hint}, nil
			}
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Query().Get("type") != "artist" {
					t.Fatal("artist search broadened to tracks")
				}
				var rows []item
				if tc.hint == "" || r.URL.Query().Get("q") == tc.hint {
					uri := "spotify:artist:16yUpGkBRgc2eDMd3bB3Uw"
					if tc.ok {
						uri = matchedURI
					}
					rows = []item{{Name: tc.result, URI: uri}}
				}
				b, _ := json.Marshal(map[string]any{"artists": map[string]any{"items": rows}, "tracks": map[string]any{"items": []item{song("Битлз", "Мятный Февраль", "a"), song("Бьёт бит", "IOWA", "b")}}})
				return response(200, string(b)), nil
			})
			out, err := a.resolve(t.Context(), tc.q, "artist")
			if !tc.ok {
				if err != errTrackUnclear || out != nil {
					t.Fatalf("should ask, got %v, %v", out, err)
				}
				return
			}
			body, ok := out.(map[string]any)
			if err != nil || !ok || body["context_uri"] != matchedURI || body["expected_artist"] != tc.result {
				t.Fatal(out, err)
			}
		})
	}
}

func TestArtistSearchCannotReplayRejectedArtist(t *testing.T) {
	a := testApp(t)
	a.queryMemory = musicQueryMemory{Query: "митлз", At: time.Now(), Choice: catalogChoice{Kind: "artist", Item: item{Name: "MitiS", URI: "spotify:artist:16yUpGkBRgc2eDMd3bB3Uw"}}}
	a.httpClient.Transport = roundTrip(func(*http.Request) (*http.Response, error) { return response(200, `{"artists":{"items":[]}}`), nil })
	if out, err := a.resolve(t.Context(), "битлз", "artist"); err != errTrackUnclear || out != nil {
		t.Fatal("replayed stale match", out, err)
	}
}

func TestSingleNameDiscoveryRejectsWeakArtist(t *testing.T) {
	a := testApp(t)
	a.searchHints = func(context.Context, string) ([]string, error) { return []string{"MitiS"}, nil }
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("q") == "MitiS" {
			return response(200, `{"artists":{"items":[{"name":"MitiS","uri":"spotify:artist:16yUpGkBRgc2eDMd3bB3Uw"}]}}`), nil
		}
		return response(200, `{}`), nil
	})
	if out, err := a.findMusicTool(t.Context(), json.RawMessage(`{"query":"Включи Митлз."}`)); err != errTrackUnclear {
		t.Fatal(out, err)
	}
}

func TestArtistExactNameBeatsArticleVariant(t *testing.T) {
	a := testApp(t)
	a.httpClient.Transport = roundTrip(func(*http.Request) (*http.Response, error) {
		return response(200, `{"artists":{"items":[{"name":"Beatles","uri":"spotify:artist:aaaaaaaaaaaaaaaaaaaaaa"},{"name":"The Beatles","uri":"spotify:artist:3WrFJ7ztbogyGnTHbHJFl2"}]}}`), nil
	})
	got, err := a.findCatalog(t.Context(), "The Beatles", "", true)
	if err != nil || got.Item.Name != "The Beatles" {
		t.Fatal(got, err)
	}
	if _, err = a.findCatalog(t.Context(), "Битлз", "", true); err != errTrackUnclear {
		t.Fatal("ambiguous spelling accepted", err)
	}
}

func rankTracks(title, artist string, candidates []item) (item, bool) {
	pool := make([]catalogChoice, len(candidates))
	for i, candidate := range candidates {
		pool[i] = catalogChoice{Item: candidate, Kind: "track"}
	}
	choice, _, ok := rankCatalog(title, artist, pool, musicQueryMemory{})
	return choice.Item, ok
}

func TestGroundedTrackMatching(t *testing.T) {
	cases := []struct {
		source     string
		candidates []item
		want       string
	}{
		{"Плечи дробовик вывалил склад", []item{song("SILK ROAD FREESTYLE", "SIDODGI DUBOSHIT", "a"), song("Дробовик", "VELIAL SQUAD", "b")}, "b"},
		{"Включи песню Песня", []item{song("Песня", "Автор", "b")}, "b"},
		{"Включи песню Грустная песня", []item{song("Грустная песня", "Автор", "b"), song("Грустная", "Другой", "a")}, "b"},
		{"«Грустная песня»", []item{song("Грустная песня", "Автор", "b"), song("Грустная", "Другой", "a")}, "b"},
		// Without quotes, a trailing «песня» is a request marker, not part of the title.
		{"Грустная песня", []item{song("Грустная песня", "Автор", "b"), song("Грустная", "Другой", "a")}, "a"},
		{"Дробовик песня", []item{song("Дробовик", "VELIAL SQUAD", "b")}, "b"},
		{"Enjoy the Silence трек", []item{song("Enjoy the Silence", "Depeche Mode", "b")}, "b"},
		{"Плечи группы Кто-то", []item{song("Плечи", "Кто-то", "b")}, "b"},
		{"Включи песню дробовик руб вывалил склад", []item{song("SILK ROAD FREESTYLE", "SIDODGI DUBOSHIT", "a"), song("Дробовик", "VELIAL SQUAD", "b")}, "b"},
		{"Включи песни дробовик грубо валял склад", []item{song("Дробовик", "Другой артист", "a"), song("Дробовик", "VELIAL SQUAD", "b")}, ""},
		{"Дробовик группы велил скват", []item{song("Дробовик", "VELIAL SQUAD", "b")}, ""},
		{"Включи песню Кукушка группы Кино", []item{song("Кукушка", "Полина Гагарина", "a"), song("Кукушка", "Кино", "b")}, "b"},
		{"Get Lucky Daft Punk", []item{song("Get Lucky (feat. Pharrell Williams)", "Daft Punk", "b")}, "b"},
		{"Daft Punk Get Lucky", []item{song("Get Lucky", "Daft Punk", "b")}, "b"},
		{"Включи гитлаки группы дафт панк", []item{song("Get Lucky", "Daft Punk", "b")}, "b"},
		{"Enjoy the Silence группы Depeche Mode", []item{song("Enjoy the Silence", "Depeche Mode", "b")}, "b"},
		{"Get Lacky", []item{song("Get Lucky", "One", "a"), song("Get Licky", "Two", "b")}, "a"},
		{"Hurt", []item{song("Hurt", "Nine Inch Nails", "a"), song("Hurt", "Johnny Cash", "b")}, "a"},
		{"дробовик руб вывалил склад", []item{song("SILK ROAD FREESTYLE", "SIDODGI DUBOSHIT", "a")}, ""},
		{"Дробовик группы Сидорам", []item{song("Дробовик", "VELIAL SQUAD", "b")}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.source, func(t *testing.T) {
			title, artist := trackRequest(tc.source)
			got, ok := rankTracks(title, artist, tc.candidates)
			if tc.want == "" {
				if ok {
					t.Fatal("unrelated or ambiguous result accepted", got.Name)
				}
				return
			}
			if !ok || got.URI != "spotify:track:"+strings.Repeat(tc.want, 22) {
				t.Fatalf("matching failed: title=%q artist=%q got=%s", title, artist, got.URI)
			}
		})
	}
}
func TestSearchCannotUseInventedModelArtist(t *testing.T) {
	a := testApp(t)
	queries := []string{}
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query().Get("q")
		queries = append(queries, q)
		if strings.Contains(strings.ToLower(q), "sidodgi") {
			t.Fatal("model artist reached search")
		}
		results := []item{song("SILK ROAD FREESTYLE", "SIDODGI DUBOSHIT", "a")}
		if q == "дробовик" {
			results = append(results, song("Дробовик", "VELIAL SQUAD", "b"))
		}
		b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": results}})
		return response(200, string(b)), nil
	})
	got, err := a.resolveTrack(context.Background(), "SIDODGI DUBOSHIT - Грубо валял склад", "Включи песни дробовик грубо валял склад")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(got)
	if !strings.Contains(string(b), strings.Repeat("b", 22)) || len(queries) > 3 {
		t.Fatal("wrong selection", string(b), queries)
	}
}

func TestArtistCannotBeImportedFromOldContext(t *testing.T) {
	if groundedArtist("Включи Дробовик вывалил склад", "SIDODGI DUBOSHIT") {
		t.Fatal("unheard artist accepted")
	}
	if !groundedArtist("Включи группу вывалил склад", "VELIAL SQUAD") {
		t.Fatal("phonetic artist rejected")
	}
}

func TestExplicitArtistReferenceUsesActualPlayerOnly(t *testing.T) {
	if !groundedArtistEvidence("Включи ещё этого исполнителя", "VELIAL SQUAD", "VELIAL SQUAD") {
		t.Fatal("explicit reference lost")
	}
	if groundedArtistEvidence("Включи ещё этого исполнителя", "SIDODGI DUBOSHIT", "VELIAL SQUAD") {
		t.Fatal("reference used invented artist")
	}
}

func TestArticleVariationAndUnrelatedTitles(t *testing.T) {
	for title, alternative := range map[string]string{
		"Flower in the hurricane": "Flower In A Hurricane",
		"A Light in the Storm":    "Light in a Storm",
		"The River of a Dream":    "River of the Dream",
	} {
		c := song(alternative, "Catalog Artist", "b")
		if _, ok := rankTracks(title, "", []item{c}); !ok {
			t.Errorf("article variation rejected: %s", title)
		}
	}
	if titleKey("Light in the Storm") == titleKey("Light on the Storm") {
		t.Fatal("meaningful preposition discarded")
	}
}

func TestDiscoveryIsGroundedAndCanFindArtist(t *testing.T) {
	a := testApp(t)
	hints := 0
	a.searchHints = func(context.Context, string) ([]string, error) {
		hints++
		return []string{"VELIAL SQUAD", "SIDODGI DUBOSHIT"}, nil
	}
	queries := []string{}
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query().Get("q")
		queries = append(queries, q)
		artist := item{Name: "Unrelated Artist", URI: "spotify:artist:" + strings.Repeat("a", 22)}
		if q == "VELIAL SQUAD" {
			artist.Name = "VELIAL SQUAD"
		}
		b, _ := json.Marshal(map[string]any{"artists": map[string]any{"items": []item{artist}}})
		return response(200, string(b)), nil
	})
	out, err := a.resolveTrack(context.Background(), "Invented Artist", "Включи велил склад")
	if err != nil {
		t.Fatalf("phonetic catalog discovery failed: %v", err)
	}
	b, _ := json.Marshal(out)
	if !strings.Contains(string(b), "spotify:artist:") || hints != 1 || len(queries) > 5 {
		t.Fatal(string(b), hints, queries)
	}
}

func TestExplicitSongCannotBecomeArtist(t *testing.T) {
	a := testApp(t)
	a.searchHints = func(context.Context, string) ([]string, error) { return []string{"Dream Theatre"}, nil }
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("type") != "track" {
			t.Fatal("explicit track broadened to artist")
		}
		return response(200, `{"tracks":{"items":[]}}`), nil
	})
	if _, err := a.resolveTrack(context.Background(), "Dream Theatre", "Включи песню Dream Theatre"); err == nil {
		t.Fatal("missing track accepted")
	}
}

func TestSpotifySearchAcceptsSpokenSpellingWithoutWeb(t *testing.T) {
	a := testApp(t)
	a.searchHints = func(context.Context, string) ([]string, error) {
		t.Fatal("web fallback called despite relevant Spotify result")
		return nil, nil
	}
	calls := 0
	first := song("Flower In A Hurricane (feat. collaborators)", "Justice", "a")
	first.Artists = append(first.Artists, credit{Name: "Grand Theft Auto VI"})
	edition := song("Flower In A Hurricane (feat. other collaborators)", "Justice", "b")
	cover := song("Flower In A Hurricane", "Another Artist", "c")
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		if q := r.URL.Query().Get("q"); q != "flour in the hurricane" {
			t.Fatalf("unnecessary rewritten query %q", q)
		}
		b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []item{first, edition, cover}}})
		return response(200, string(b)), nil
	})
	out, err := a.resolveTrack(context.Background(), "Unheard Artist - Other Song", "Включив flour in the hurricane.")
	b, _ := json.Marshal(out)
	if err != nil || calls != 1 || !strings.Contains(string(b), first.URI) {
		t.Fatal(string(b), err, calls)
	}
}

func TestRankingRespectsExplicitArtistAndRejectsUnrelatedTracks(t *testing.T) {
	first := song("Dreaming Lites", "First Artist", "a")
	second := song("Dreaming Lights", "Second Artist", "b")
	chosen, ok := rankTracks("Dreaming Lghts", "", []item{first, second})
	if !ok || chosen.URI != second.URI {
		t.Fatal("closer title did not outrank the first result", chosen, ok)
	}
	first.Name = second.Name
	chosen, ok = rankTracks("Dreaming Lights", "Second Artist", []item{first, second})
	if !ok || chosen.URI != second.URI {
		t.Fatal("explicit artist ignored", chosen, ok)
	}
	if _, ok = rankTracks("QZXVNVLKRT", "QZXVNVLKRT", []item{first, second}); ok {
		t.Fatal("wholly unrelated result accepted")
	}
}

func TestNativeSearchTransliteratesBeforeWeb(t *testing.T) {
	a := testApp(t)
	a.searchHints = func(context.Context, string) ([]string, error) {
		t.Fatal("web used before Spotify transliteration")
		return nil, nil
	}
	queries := []string{}
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		q := r.URL.Query().Get("q")
		queries = append(queries, q)
		rows := []item{}
		if q == "slipnot" {
			rows = []item{{URI: "spotify:artist:" + strings.Repeat("a", 22), Name: "Slipknot"}}
		}
		b, _ := json.Marshal(map[string]any{"artists": map[string]any{"items": rows}})
		return response(200, string(b)), nil
	})
	if _, err := a.resolveTrack(context.Background(), "unheard", "Включи Слипнот"); err != nil {
		t.Fatal(err)
	}
	if len(queries) != 2 || queries[0] != "слипнот" || queries[1] != "slipnot" {
		t.Fatal(queries)
	}
}

func TestDamagedArtistDoesNotRejectIntactSongTitle(t *testing.T) {
	a := testApp(t)
	a.searchHints = func(context.Context, string) ([]string, error) {
		// A partial title now goes to web, but unavailable evidence must not
		// reject the intact Spotify song as previous strict matching did.
		return nil, nil
	}
	want := song("Дробовик", "VELIAL SQUAD", "a")
	calls := 0
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []item{want, song("Дробовик", "Another Artist", "b")}}})
		return response(200, string(b)), nil
	})
	out, err := a.resolveTrack(context.Background(), "Unheard Artist", "Включи выловской дробовик.")
	b, _ := json.Marshal(out)
	if err != nil || calls > 3 || !strings.Contains(string(b), want.URI) {
		t.Fatal(string(b), err, calls)
	}
}

func TestWebHintsRecoverDamagedSpeechButCannotOverrideNamedArtist(t *testing.T) {
	for _, source := range []string{"Включи выловской дробовик.", "Включи песню искажённое название группы невнятное имя"} {
		t.Run(source, func(t *testing.T) {
			a := testApp(t)
			hints := 0
			a.searchHints = func(context.Context, string) ([]string, error) {
				hints++
				return []string{"Velial Squad Дробовик"}, nil
			}
			want := song("Дробовик", "VELIAL SQUAD", "a")
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				tracks := []item{song("Unrelated catalog item", "Other Artist", "b")}
				if r.URL.Query().Get("q") == "Velial Squad Дробовик" {
					tracks = []item{want}
				}
				b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": tracks}})
				return response(200, string(b)), nil
			})
			out, err := a.resolveTrack(context.Background(), "Invented historical artist", source)
			if strings.Contains(source, " группы ") {
				if err != errTrackUnclear || out != nil || hints != 1 {
					t.Fatal("web replaced the requested group", out, err, hints)
				}
				return
			}
			b, _ := json.Marshal(out)
			if err != nil || hints != 1 || !strings.Contains(string(b), want.URI) {
				t.Fatal(string(b), err, hints)
			}
		})
	}
}

func TestResolvedSpellingMayRepeatAnEmptyNativeQuery(t *testing.T) {
	a := testApp(t)
	calls := 0
	a.searchHints = func(context.Context, string) ([]string, error) { return []string{"AuroraSignal"}, nil }
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		calls++
		tracks := []item{}
		if calls == 2 {
			tracks = []item{song("AuroraSignal", "Catalog Artist", "a")}
		}
		b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": tracks}})
		return response(200, string(b)), nil
	})
	if _, err := a.resolveTrack(context.Background(), "ignored", "Включи AuroraSignal"); err != nil || calls != 2 {
		t.Fatal(err, calls)
	}
}

func TestWebResultStillNeedsPlayableSpotifyEntity(t *testing.T) {
	a := testApp(t)
	a.searchHints = func(context.Context, string) ([]string, error) { return []string{"Corrected catalog spelling"}, nil }
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		return response(200, `{"tracks":{"items":[{"name":"bad uri","uri":"spotify:track:invalid"}]}}`), nil
	})
	if _, err := a.resolveTrack(context.Background(), "ignored", "Включи QZXVNVLKRT"); err == nil {
		t.Fatal("web text without valid Spotify item became playback")
	}
}

// Partial/fuzzy native matches are routing signals, not hard rejections.
func TestWeakSpotifyResultUsesWebBeforeBroadQueriesAndCachesSuccess(t *testing.T) {
	for _, tc := range []struct{ source, wrong, hint, right, artist string }{
		{"Включи песню девочка Вензды", "Девочка", "Девочка Уэнсдей Actual Artist", "Девочка Уэнсдей", "Actual Artist"},
		{"Включись и тут жду по щит Бигфуд", "Бигуди", "SIDODGI DUBOSHIT Bigfoot", "Bigfoot", "SIDODGI DUBOSHIT"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			a := testApp(t)
			calls, hints := 0, 0
			expectedCalls := 2
			if len(strings.Fields(tc.source)) > 4 {
				expectedCalls++
			}
			a.searchHints = func(ctx context.Context, source string) ([]string, error) {
				hints++
				if source != tc.source {
					t.Fatal(source)
				}
				if len(ctx.Value(catalogEvidenceKey{}).([]string)) == 0 {
					t.Fatal("catalog evidence missing")
				}
				return []string{tc.hint}, nil
			}
			want := song(tc.right, tc.artist, "b")
			a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
				calls++
				q := r.URL.Query().Get("q")
				rows := []item{song(tc.wrong, "Wrong Artist", "a")}
				if q == tc.hint {
					rows = []item{want}
				} else if q == "бигфуд" {
					rows = append(rows, want)
				} else if calls > 1 {
					t.Fatalf("broad query before web: %s", q)
				}
				b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": rows}})
				return response(200, string(b)), nil
			})
			out, err := a.resolveTrack(context.Background(), "unheard model guess", tc.source)
			b, _ := json.Marshal(out)
			if err != nil || calls != expectedCalls || hints != 1 || !strings.Contains(string(b), want.URI) {
				t.Fatal(string(b), err, calls, hints)
			}
			out, err = a.resolveTrack(context.Background(), "unheard model guess", tc.source)
			b, _ = json.Marshal(out)
			if err != nil || calls != expectedCalls+1 || hints != 1 || !strings.Contains(string(b), want.URI) {
				t.Fatal("cache miss", string(b), err, calls, hints)
			}
		})
	}
}

func TestWebFailureKeepsSpotifyCandidateButCancellationNeverPlays(t *testing.T) {
	for _, cancelled := range []bool{false, true} {
		a := testApp(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		a.searchHints = func(context.Context, string) ([]string, error) {
			if cancelled {
				cancel()
			}
			return nil, context.DeadlineExceeded
		}
		want := song("Девочка", "Catalog Artist", "a")
		a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
			b, _ := json.Marshal(map[string]any{"tracks": map[string]any{"items": []item{want}}})
			return response(200, string(b)), nil
		})
		out, err := a.resolveTrack(ctx, "ignored", "Включи песню девочка Вензды")
		if cancelled {
			if err == nil {
				t.Fatal("cancelled search accepted", out)
			}
			continue
		}
		b, _ := json.Marshal(out)
		if err != nil || !strings.Contains(string(b), want.URI) {
			t.Fatal("web failure rejected fallback", err, string(b))
		}
	}
}
func TestExplicitArtistSearchCannotReturnTrack(t *testing.T) {
	a := testApp(t)
	a.searchHints = func(context.Context, string) ([]string, error) { return []string{"Wild Bass"}, nil }
	a.httpClient.Transport = roundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Query().Get("type") != "artist" {
			t.Error("not artist-only", r.URL.Query())
		}
		return response(200, `{"artists":{"items":[]},"tracks":{"items":[{"name":"Wild Bass","uri":"spotify:track:aaaaaaaaaaaaaaaaaaaaaa"}]}}`), nil
	})
	if c, err := a.findCatalog(t.Context(), "Wild Bass", "Исполнитель Вайлду Бейс.", false); err != errTrackUnclear || c.Kind != "" {
		t.Fatal(c, err)
	}
}
