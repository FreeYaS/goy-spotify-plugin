package main

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func song(title, artist, id string) item {
	c := item{Name: title, URI: "spotify:track:" + strings.Repeat(id, 22)}
	c.Artists = append(c.Artists, struct {
		Name string `json:"name"`
	}{artist})
	return c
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
		{"Грустная песня", []item{song("Грустная песня", "Автор", "b"), song("Грустная", "Другой", "a")}, "b"},
		{"Дробовик песня", []item{song("Дробовик", "VELIAL SQUAD", "b")}, "b"},
		{"Enjoy the Silence трек", []item{song("Enjoy the Silence", "Depeche Mode", "b")}, "b"},
		{"Плечи группы Кто-то", []item{song("Плечи", "Кто-то", "b")}, "b"},
		{"Включи песню дробовик руб вывалил склад", []item{song("SILK ROAD FREESTYLE", "SIDODGI DUBOSHIT", "a"), song("Дробовик", "VELIAL SQUAD", "b")}, "b"},
		{"Включи песни дробовик грубо валял склад", []item{song("Дробовик", "Другой артист", "a"), song("Дробовик", "VELIAL SQUAD", "b")}, "b"},
		{"Дробовик группы велил скват", []item{song("Дробовик", "VELIAL SQUAD", "b")}, "b"},
		{"Включи песню Кукушка группы Кино", []item{song("Кукушка", "Полина Гагарина", "a"), song("Кукушка", "Кино", "b")}, "b"},
		{"Get Lucky Daft Punk", []item{song("Get Lucky (feat. Pharrell Williams)", "Daft Punk", "b")}, "b"},
		{"Daft Punk Get Lucky", []item{song("Get Lucky", "Daft Punk", "b")}, "b"},
		{"Включи гитлаки группы дафт панк", []item{song("Get Lucky", "Daft Punk", "b")}, "b"},
		{"Enjoy the Silence группы Depeche Mode", []item{song("Enjoy the Silence", "Depeche Mode", "b")}, "b"},
		{"Get Lacky", []item{song("Get Lucky", "One", "a"), song("Get Licky", "Two", "b")}, ""},
		{"Hurt", []item{song("Hurt", "Nine Inch Nails", "a"), song("Hurt", "Johnny Cash", "b")}, "a"},
		{"дробовик руб вывалил склад", []item{song("SILK ROAD FREESTYLE", "SIDODGI DUBOSHIT", "a")}, ""},
		{"Дробовик группы Сидорам", []item{song("Дробовик", "VELIAL SQUAD", "b")}, ""},
	}
	for _, tc := range cases {
		t.Run(tc.source, func(t *testing.T) {
			title, artist := trackRequest(tc.source)
			got, ok := chooseTrack(title, artist, tc.candidates)
			if tc.want == "" {
				if ok {
					t.Fatal("unrelated or ambiguous result accepted", got.Name)
				}
				return
			}
			if !ok || got.URI != "spotify:track:"+strings.Repeat(tc.want, 22) {
				for _, c := range tc.candidates {
					t.Log(c.Name, trackScore(title, artist, c))
				}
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
