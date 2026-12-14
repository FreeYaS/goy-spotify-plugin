package main

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

// A lookup never activates Connect. The model chooses among real objects;
// neither a transcript nor a model-supplied Spotify URI is a selection.
func (a *app) registerAgent() {
	a.p.Prompt = "искать и выбирать треки и исполнителей Spotify, любимые песни и личные плейлисты"
	a.p.Tool(goyplugin.Tool{Name: "spotify_search", Description: "Поиск без воспроизведения. Если дано только название, передай только query. Для песни из моей музыки добавь scope=liked. Для запуска: music(action=play,player=spotify,result_id=id).", Parameters: json.RawMessage(`{
 "type":"object","additionalProperties":false,"properties":{
 "query":{"type":"string","description":"Название или имя без слов команды. В liked можно не указывать для отбора по исполнителю или просмотра примеров."},
 "artist":{"type":"string","description":"Фильтр треков, только если исполнитель указан отдельно. Не дублируй query."},
 "type":{"type":"string","enum":["auto","track","artist","playlist"],"default":"auto","description":"auto — если тип не уточнили; track — песня; artist — только если явно просят исполнителя; playlist — личный плейлист, без query для списка"},
 "scope":{"type":"string","enum":["auto","liked","catalog"],"default":"auto","description":"auto — сначала личная библиотека; liked — только песни из моей музыки (избранное); catalog — весь Spotify"},
 "limit":{"type":"integer","minimum":1,"maximum":5},
 "sort":{"type":"string","enum":["relevance","shortest","longest"],"description":"Для треков из liked по длительности"}
 }}`)}, a.searchTool)
}

type agentQuery struct {
	Query, Artist, Type, Scope, Sort string
	Limit                            int
	votes                            map[string]int
}
type agentHit struct {
	ID                 string `json:"id"`
	Type               string `json:"type"`
	Name               string `json:"name"`
	Artist             string `json:"artist,omitempty"`
	Album              string `json:"album,omitempty"`
	Duration           int    `json:"duration_ms,omitempty"`
	Liked              bool   `json:"liked,omitempty"`
	Preference         string `json:"preference,omitempty"`
	PreviouslySelected bool   `json:"previously_selected,omitempty"`
	PreviouslyRejected bool   `json:"previously_rejected,omitempty"`
}
type agentSelection struct {
	at  time.Time
	ids map[string]catalogChoice
}

func (a *app) searchTool(ctx context.Context, raw json.RawMessage) (string, error) {
	q := agentQuery{Limit: 5, Type: "auto", Scope: "auto", Sort: "relevance"}
	if err := json.Unmarshal(raw, &q); err != nil {
		return "", err
	}
	q.Query, q.Artist = strings.TrimSpace(q.Query), strings.TrimSpace(q.Artist)
	if q.Limit < 1 || q.Limit > 5 || len(q.Query) > 300 || len(q.Artist) > 200 || (q.Scope != "auto" && q.Scope != "liked" && q.Scope != "catalog") || (q.Type != "auto" && q.Type != "track" && q.Type != "artist" && q.Type != "playlist") {
		return "", errors.New("неверные параметры поиска")
	}
	if q.Type == "artist" && (q.Artist != "" || q.Scope == "liked") {
		return "", errors.New("для песен исполнителя передай type=track и artist")
	}
	if q.Type == "playlist" && (q.Scope != "auto" || q.Artist != "") {
		return "", errors.New("для личного плейлиста передай только type=playlist и при необходимости query")
	}
	if q.Query == "" && q.Scope != "liked" && q.Type != "playlist" || q.Query != "" && libraryKey(q.Query) == "" || q.Artist != "" && libraryKey(q.Artist) == "" {
		return "", errors.New("укажи название для поиска")
	}
	if q.Sort != "relevance" && (q.Scope != "liked" || (q.Sort != "shortest" && q.Sort != "longest")) {
		return "", errors.New("сортировка по длительности доступна для избранного")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return "", err
	}
	a.selection = agentSelection{}
	var choices []catalogChoice
	if q.Type == "playlist" {
		_, saved, err := a.savedPlaylist(ctx, q.Query)
		if err != nil {
			return "", err
		}
		key := libraryKey(q.Query)
		search := searchTitle(key)
		for _, p := range saved {
			if p.empty() || p.Name == "" {
				continue
			}
			name := libraryKey(p.Name)
			score := search.score(name)
			if score == 0 {
				// Preserve literal substring search and unfiltered browsing.
				if !strings.Contains(name, key) || len(search.digits) > 0 && !slices.Equal(search.digits, numericParts(name)) {
					continue
				}
				score = .5
			}
			choices = append(choices, catalogChoice{Kind: "playlist", Item: p.item, Route: "saved", Score: score})
		}
		slices.SortStableFunc(choices, compareAgentHits)
		return a.publishChoices(q, choices)
	}
	a.checkRejection()
	q.votes = a.agentVotes(q.Query)
	if q.Scope != "catalog" {
		if q.Scope == "liked" && a.library == nil {
			return "", errors.New("индекс избранного пока недоступен; не заменяй поиск каталогом")
		}
		if q.Type != "artist" {
			var err error
			choices, err = a.agentTracks(q, a.library)
			if err != nil {
				return "", err
			}
		}
		if q.Scope == "auto" && (len(choices) == 0 || choices[0].Score < 1) {
			if q.Type != "track" && q.Artist == "" {
				c, err := a.personalArtist(q.Query)
				if err == nil && c.Kind != "" {
					c.familiar = a.agentScore(q, c.Item)
					choices = append(choices, c)
				}
			}
			if q.Type != "artist" {
				more, err := a.agentTracks(q, a.taste)
				if err != nil {
					return "", err
				}
				choices = append(choices, more...)
			}
			// A partial local title must not hide an exact artist or track.
			slices.SortStableFunc(choices, compareAgentHits)
		}
	}
	if q.Scope != "liked" && (len(choices) == 0 || choices[0].Score < 1) {
		catalog, err := a.agentCatalog(ctx, q)
		if len(choices) == 0 {
			if err != nil {
				return "", err
			}
			choices = catalog
		} else if len(catalog) > 0 {
			choices = append(choices, catalog...)
			slices.SortStableFunc(choices, compareAgentHits)
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return a.publishChoices(q, choices)
}

// One bounded pass over this account's feedback. Legacy choices can be
// tied to a spoken alias; agent choices are keyed by the actual title.
func (a *app) agentVotes(query string) map[string]int {
	if len(a.voice.Entries) == 0 {
		return nil
	}
	key := voiceHash(libraryKey(query))
	now := time.Now()
	var votes map[string]int
	for _, v := range a.voice.Entries {
		score := v.weight(now)
		if score == 0 || (v.Key != key && v.Key != voiceHash(libraryKey(v.Name))) {
			continue
		}
		if votes == nil {
			votes = make(map[string]int)
		}
		votes[v.URI] = score
	}
	return votes
}

// Use the primary artist, as in lookupWeighted. Browsing a whole library
// only needs URI lookups; avoid normalizing every artist in the collection.
func (a *app) agentScore(q agentQuery, t item) int {
	vote := q.votes[t.URI]
	// Use the same threshold as recalled. Only break ties between matches;
	// never synthesize a candidate from an old URI.
	if vote >= 2 {
		return math.MaxInt
	}
	if vote < 0 {
		return vote
	}
	var weights map[string]int
	if a.taste != nil {
		weights = a.taste.weights
	}
	score := weights[t.URI] + vote
	if len(t.Artists) > 0 {
		score += weights[t.Artists[0].URI]
		if a.library != nil && q.Query != "" {
			score += a.library.familiarity(t.Artists[:1])
		}
	} else if a.library != nil && strings.HasPrefix(t.URI, "spotify:artist:") {
		score += a.library.familiarity([]credit{{Name: t.Name, URI: t.URI}})
	}
	return score
}

func compareAgentHits(x, y catalogChoice) int {
	if x.exactTitle != y.exactTitle {
		if x.exactTitle {
			return -1
		}
		return 1
	}
	return cmp.Or(cmp.Compare(y.Score, x.Score), cmp.Compare(y.familiar, x.familiar))
}

// Exact hits use the title index. Scan existing keys only on a miss and
// keep at most q.Limit candidates, even when comparing the entire library.
func (a *app) agentTracks(q agentQuery, l *songLibrary) ([]catalogChoice, error) {
	if l == nil {
		return nil, nil
	}
	var out []catalogChoice
	missingDuration := false
	fallback := false
	add := func(i int, score float64) {
		s := l.songs[i]
		if len(s.Artists) == 0 || q.Artist != "" && !matchesCredit(q.Artist, s.Artists) {
			return
		}
		c := catalogChoice{Kind: "track", Item: item{Name: s.Name, URI: s.URI, Artists: s.Artists, Duration: s.Duration}, Query: q.Query, Route: "taste", Score: score}
		if l == a.library {
			c.Route = "library"
		}
		if q.Sort != "relevance" && s.Duration <= 0 {
			missingDuration = true
			return
		}
		if q.Sort == "relevance" {
			c.familiar = a.agentScore(q, c.Item)
		}
		pos := len(out)
		for j, old := range out {
			if old.Item.URI == s.URI {
				return
			}
			order := compareAgentHits(c, old)
			if order == 0 && fallback {
				order = cmp.Compare(c.Item.URI, old.Item.URI)
			}
			if q.Sort == "relevance" && order < 0 || q.Sort == "shortest" && s.Duration < old.Item.Duration || q.Sort == "longest" && s.Duration > old.Item.Duration {
				pos = j
				break
			}
		}
		if pos >= q.Limit {
			return
		}
		if len(out) < q.Limit {
			out = append(out, c)
		}
		copy(out[pos+1:], out[pos:])
		out[pos] = c
	}
	if q.Query != "" {
		found := func() bool { return len(out) != 0 || missingDuration }
		scan := func(key string, exactOnly bool) {
			fallback = true
			search := searchTitle(key)
			for key, ids := range l.titles {
				if exactOnly && len(key)-strings.Count(key, " ") != len(search.joined) {
					continue
				}
				if score := search.score(key); score > 0 && (!exactOnly || score == 1) {
					for _, i := range ids {
						add(i, score)
					}
				}
			}
			fallback = false
		}
		const spokenScore = .9
		addTitle := func(key string, score float64) {
			for _, i := range l.titles[key] {
				add(i, score)
			}
		}
		find := func(title string) {
			key := libraryKey(title)
			addTitle(l.titleKey(key), 1)
			if !found() {
				if alt := l.key(title); alt != key {
					if alt = l.titleKey(alt); len(l.titles[alt]) > 0 {
						scan(key, true)
						if !found() && slices.Equal(numericParts(key), numericParts(alt)) {
							addTitle(alt, spokenScore)
						}
					}
				}
			}
			if !found() {
				scan(key, false)
			}
		}
		key := libraryKey(q.Query)
		var title, by, creditURI string
		literalSplit := false
		if q.Artist != "" || len(l.titles[l.titleKey(key)]) == 0 {
			if q.Artist == "" {
				title, by, creditURI = l.literalRecording(key)
				literalSplit = title != ""
			}
			if !literalSplit {
				title, by = l.spokenRecording(key, q.Artist)
			}
		}
		if title != "" && q.Artist == "" {
			// A whole title with misplaced spaces still wins over a split or a sound match.
			scan(key, true)
			if !found() {
				q.Artist = by
				score := 1.0
				if by == "" {
					score = spokenScore
				}
				for _, i := range l.titles[title] {
					if !literalSplit || hasLiteralCredit(by, creditURI, l.songs[i].Artists) {
						add(i, score)
					}
				}
			}
		} else {
			find(q.Query)
			if !found() && title != "" {
				q.Artist = by
				addTitle(title, 1)
			}
		}
		if !found() && q.Artist == "" {
			if by, title := l.splitArtist(key); by != "" {
				q.Artist = by
				find(title)
			}
		}
	} else {
		key := strings.TrimPrefix(libraryKey(q.Artist), "the ")
		if ar, ok := l.artists[l.key(q.Artist)]; ok && !ar.ambiguous {
			key = strings.TrimPrefix(libraryKey(ar.Name), "the ")
		}
		for i, s := range l.songs {
			if q.Artist == "" {
				add(i, 1)
			} else {
				for _, ar := range s.Artists {
					if strings.TrimPrefix(libraryKey(ar.Name), "the ") == key {
						add(i, 1)
						break
					}
				}
			}
			if q.Sort == "relevance" && len(out) == q.Limit && a.taste == nil && len(q.votes) == 0 {
				break
			}
		}
	}
	if missingDuration {
		return nil, errors.New("длительности ещё не загружены для всех треков, нельзя определить самый короткий или длинный")
	}
	return out, nil
}

// A strong text similarity must not silently change a requested number.
func numericParts(name string) []string {
	return strings.FieldsFunc(name, func(r rune) bool { return !unicode.IsDigit(r) })
}

func (a *app) agentCatalog(ctx context.Context, q agentQuery) ([]catalogChoice, error) {
	kind := q.Type
	if q.Artist != "" {
		kind = "track"
	} else if kind == "auto" {
		kind = "track,artist"
	}
	args := url.Values{"q": {strings.TrimSpace(q.Query + " " + q.Artist)}, "type": {kind}, "limit": {"10"}}
	var res struct{ Tracks, Artists struct{ Items []item } }
	if err := a.request(ctx, "GET", "/search?"+args.Encode(), nil, &res); err != nil {
		return nil, err
	}
	var pool []catalogChoice
	numbers := numericParts(q.Query)
	if kind != "artist" {
		query := libraryKey(q.Query)
		for _, t := range res.Tracks.Items {
			if len(numbers) > 0 && !slices.Equal(numbers, numericParts(baseTitle(t.Name))) {
				// With an exact title at one edge, extra digits can belong to a verified credit.
				by := adjacentCredit(query, t.Name)
				if q.Artist != "" || by == "" || !matchesCredit(by, t.Artists) {
					continue
				}
			}
			if strings.HasPrefix(t.URI, "spotify:track:") && len(t.Artists) > 0 {
				pool = append(pool, catalogChoice{Item: t, Kind: "track", Query: q.Query})
			}
		}
	}
	if kind != "track" {
		for _, ar := range res.Artists.Items {
			if len(numbers) > 0 && !slices.Equal(numbers, numericParts(ar.Name)) {
				continue
			}
			if strings.HasPrefix(ar.URI, "spotify:artist:") && artistScore(q.Query, ar.Name) >= .85 {
				pool = append(pool, catalogChoice{Item: ar, Kind: "artist", Query: q.Query})
			}
		}
	}
	for i := range pool {
		pool[i].familiar = a.agentScore(q, pool[i].Item)
	}
	return catalogResults(q.Query, q.Artist, pool, musicQueryMemory{}, true), nil
}

func (a *app) publishChoices(q agentQuery, choices []catalogChoice) (string, error) {
	var nonce [4]byte
	rand.Read(nonce[:])
	prefix := hex.EncodeToString(nonce[:])
	var data struct {
		Status  string     `json:"status"`
		Scope   string     `json:"scope"`
		Results []agentHit `json:"results"`
	}
	data.Scope = q.Scope
	data.Status = "not_found"
	data.Results = []agentHit{}
	selected := agentSelection{at: time.Now(), ids: make(map[string]catalogChoice)}
	seen := map[string]bool{}
	for _, c := range choices {
		t := c.Item
		if _, err := playURI(t.URI); err != nil || seen[t.URI] || !strings.HasPrefix(t.URI, "spotify:"+c.Kind+":") {
			continue
		}
		seen[t.URI] = true
		h := agentHit{ID: fmt.Sprintf("%s-%d", prefix, len(data.Results)+1), Type: c.Kind, Name: t.Name, Album: t.Album.Name, Duration: t.Duration, Liked: c.Kind == "track" && (c.Route == "library" || a.inLiked(t))}
		h.PreviouslySelected = q.votes[t.URI] >= 2
		h.PreviouslyRejected = q.votes[t.URI] <= -3
		switch score := a.agentScore(q, t); {
		case score < 0:
			h.Preference = "low"
		case score >= 3:
			h.Preference = "high"
		case score > 0:
			h.Preference = "medium"
		}
		for _, ar := range t.Artists {
			if h.Artist != "" {
				h.Artist += ", "
			}
			h.Artist += ar.Name
		}
		data.Results = append(data.Results, h)
		selected.ids[h.ID] = c
		if len(data.Results) == q.Limit {
			break
		}
	}
	if len(data.Results) > 0 {
		data.Status = "found"
	}
	b, err := json.Marshal(data)
	if err != nil {
		return "", err
	}
	if len(b) > 4096 {
		return "", errors.New("слишком много данных, уменьши limit или уточни запрос")
	}
	a.selection = selected
	return `{"goy_context":` + string(b) + `}`, nil
}

func (a *app) inLiked(t item) bool {
	if a.library != nil {
		for _, i := range a.library.titles[libraryKey(t.Name)] {
			if a.library.songs[i].URI == t.URI {
				return true
			}
		}
	}
	return false
}

func (a *app) selectedChoice(id string) (catalogChoice, error) {
	c, ok := a.selection.ids[id]
	if !ok || time.Since(a.selection.at) > 5*time.Minute {
		return catalogChoice{}, errors.New("результат поиска устарел, повтори поиск")
	}
	if c.Route == "library" && c.Kind == "track" && !a.inLiked(c.Item) {
		return catalogChoice{}, errors.New("запись больше не в избранном")
	}
	return c, nil
}

func hasLiteralCredit(key, uri string, artists []credit) bool {
	return slices.ContainsFunc(artists, func(ar credit) bool {
		return (uri == "" || ar.URI == uri) && libraryKey(ar.Name) == key
	})
}

// Prefer exact credits, then the longest artist among verified splits.
func (l *songLibrary) literalRecording(key string) (title, by, creditURI string) {
	artistLen := 0
	check := func(name, artist string) {
		ar := l.artists[artist]
		exact := by != "" && creditURI == ""
		if ar.count == 0 || ar.ambiguous || exact && len(artist) <= artistLen {
			return
		}
		allowArticle := !exact && len(artist) > artistLen
		matched, uri := l.literalRecordingCredit(name, artist, ar, allowArticle)
		if matched == "" {
			if name = l.alternateNumberTitle(name); name != "" {
				matched, uri = l.literalRecordingCredit(name, artist, ar, allowArticle)
			}
		}
		if matched != "" {
			title, by, creditURI = name, matched, uri
			artistLen = len(artist)
		}
	}
	for i, r := range key {
		if r == ' ' {
			check(key[i+1:], key[:i])
			check(key[:i], key[i+1:])
		}
	}
	return title, by, creditURI
}

func (l *songLibrary) literalRecordingCredit(title, artist string, ar knownArtist, allowArticle bool) (string, string) {
	ids := l.titles[title]
	for _, i := range ids {
		if hasLiteralCredit(artist, "", l.songs[i].Artists) {
			return artist, ""
		}
	}
	if !allowArticle || len(ids) == 0 || ar.URI == "" {
		return "", ""
	}
	// An article variant must be an unambiguous credit for the same artist.
	var alias knownArtist
	if short, ok := strings.CutPrefix(artist, "the "); ok {
		if !strings.HasPrefix(short, "the ") {
			alias = l.artists[short]
		}
	} else {
		alias = l.artists["the "+artist]
	}
	if alias.ambiguous || alias.URI != ar.URI {
		return "", ""
	}
	aliasKey := libraryKey(alias.Name)
	for _, i := range ids {
		if hasLiteralCredit(aliasKey, ar.URI, l.songs[i].Artists) {
			return aliasKey, ar.URI
		}
	}
	return "", ""
}

// Verify the credits of a complete saved title before trying a phonetic title.
func (l *songLibrary) spokenRecording(key, artist string) (string, string) {
	var title, by string
	conflict := false
	check := func(name, heard string) {
		if len(l.titles[name]) == 0 {
			name = strings.ReplaceAll(name, "ё", "е")
		}
		if len(l.titles[name]) == 0 || len(numericParts(heard)) != 0 {
			return
		}
		sound := normalizeName(heard)
		if len(sound) < 5 || len(sound) > 64 {
			return
		}
		for _, idx := range l.titles[name] {
			for _, ar := range l.songs[idx].Artists {
				original := libraryKey(ar.Name)
				if l.artists[original].ambiguous || (l.artists[heard].count > 0 && heard != original) {
					continue
				}
				match := matchesCredit(heard, []credit{ar})
				for _, alias := range artistPronunciations(original) {
					if len(alias) > 64 {
						continue
					}
					if sound == alias || oneEdit([]rune(sound), alias) || len(consonants(sound)) >= 3 && consonants(sound) == consonants(alias) && similarity(sound, alias) >= .5 {
						match = true
					}
				}
				if match {
					if title != "" && (title != name || by != original) {
						conflict = true
					}
					title, by = name, original
				}
			}
		}
	}
	if artist != "" {
		check(key, libraryKey(artist))
	} else {
		for i, r := range key {
			if r == ' ' {
				check(key[:i], key[i+1:])
				check(key[i+1:], key[:i])
			}
		}
	}
	if conflict {
		return "", ""
	}
	if title != "" {
		return title, by
	}
	// The sound index is empty on collisions. Preserve all numbers and
	// require a close spelling as well as identical full consonants.
	if artist == "" && len(l.titles[key]) == 0 {
		sound := normalizeName(key)
		if alt := l.sounds[consonants(sound)]; alt != "" && len(l.titles[alt]) > 0 && slices.Equal(numericParts(key), numericParts(alt)) && similarity(sound, normalizeName(alt)) >= .7 {
			return alt, ""
		}
	}
	return "", ""
}
