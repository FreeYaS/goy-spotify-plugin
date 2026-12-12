package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"
	"unicode"
)

var errTrackUnclear = errors.New("Не удалось уверенно найти музыку. Уточните название песни или исполнителя; музыка не изменена.")

// Track searches start from speech. An explicit artist request may also use
// a spelling grounded in that speech by normalizeRequest.
func (a *app) resolveTrack(ctx context.Context, proposal, source string) (any, error) {
	return a.resolveCatalog(ctx, proposal, source, false)
}

func (a *app) resolveCatalog(ctx context.Context, proposal, source string, artistOnly bool) (any, error) {
	chosen, err := a.findCatalog(ctx, proposal, source, artistOnly)
	if err != nil {
		return nil, err
	}
	return catalogPlayback(chosen)
}

func catalogPlayback(chosen catalogChoice) (any, error) {
	body, err := playURI(chosen.Item.URI)
	if err == nil && chosen.Kind == "artist" {
		body.(map[string]any)["expected_artist"] = chosen.Item.Name
	}
	return body, err
}

type catalogChoice struct {
	Item               item
	Kind, Query, Route string
	Score              float64
	familiar           int
	exactTitle         bool
	Web                bool
}
type catalogSpelling struct {
	Query string
	At    time.Time
}
type musicQueryMemory struct {
	Query  string
	Choice catalogChoice
	At     time.Time
}

// findCatalog is shared by read-only discovery and playback. Artist requests
// never reuse previous results or broaden the search to tracks.
func (a *app) findCatalog(ctx context.Context, proposal, source string, artistOnly bool) (catalogChoice, error) {
	a.checkRejection()
	raw := strings.TrimSpace(source)
	if raw == "" {
		raw = proposal
	} else {
		raw = correctionTarget(raw, artistOnly)
		if raw == "" {
			return catalogChoice{}, errTrackUnclear
		}
		source = raw
	}
	if len([]rune(raw)) > 400 {
		return catalogChoice{}, errors.New("слишком длинный музыкальный запрос")
	}
	// Keep punctuation in catalog names (AC/DC, P!nk). Do not reinterpret
	// a rejected spelling as another artist via discovery or transliteration.
	exactArtist := artistOnly && latinArtistName(raw)
	title, artist := raw, ""
	explicitArtist := false
	if !exactArtist {
		title, artist = trackRequest(raw)
		if name, ok := namedArtist(title); ok && artist == "" && !explicitTrackRequest(raw) {
			title, artistOnly, explicitArtist = name, true, true
		}
	}
	if title == "" {
		return catalogChoice{}, errTrackUnclear
	}
	full := strings.TrimSpace(title + " " + artist)
	allowArtist := artistOnly || (artist == "" && !explicitTrackRequest(raw))
	var previous musicQueryMemory
	if !artistOnly && artist == "" {
		previous = a.clarification(full)
		if !allowArtist && previous.Choice.Kind == "artist" {
			previous = musicQueryMemory{}
		}
	}
	cacheKey := fmt.Sprintf("%t:%t:%s:%s", artistOnly, allowArtist, full, previous.Query)
	pool := []catalogChoice{}
	seen := map[string]int{}
	count := 0
	evidence := []string{}
	search := func(query, route string, web bool) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if count >= 5 || query == "" {
			return nil
		}
		count++
		searchType := "track"
		if allowArtist {
			searchType = "track,artist"
		}
		if artistOnly {
			searchType = "artist"
		}
		q := url.Values{"q": {query}, "type": {searchType}, "limit": {"10"}}
		var results struct {
			Artists struct {
				Items []item `json:"items"`
			} `json:"artists"`
			Tracks struct {
				Items []item `json:"items"`
			} `json:"tracks"`
		}
		if err := a.request(ctx, "GET", "/search?"+q.Encode(), nil, &results); err != nil {
			return err
		}
		add := func(c item, kind string) {
			if !strings.HasPrefix(c.URI, "spotify:"+kind+":") {
				return
			}
			if _, err := playURI(c.URI); err != nil {
				return
			}
			if exactArtist {
				if !strings.EqualFold(title, strings.TrimSpace(c.Name)) {
					return
				}
			} else if artistOnly || kind == "artist" && !strings.Contains(full, " ") {
				// Web suggestions are not proof, especially for a single spoken name.
				if artistScore(title, c.Name) < .85 {
					return
				}
			} else if kind == "artist" {
				match := title
				if web {
					match = query
				}
				if _, ok := chooseArtist(match, []item{c}); !ok {
					return
				}
			}
			entry := catalogChoice{Item: c, Kind: kind, Query: query, Route: route, Web: web && !artistOnly}
			if a.library != nil && kind == "track" && libraryKey(title) == libraryKey(c.Name) {
				entry.familiar = a.library.familiarity(c.Artists)
			}
			if old, ok := seen[c.URI]; ok {
				if entry.Web && !pool[old].Web {
					pool[old] = entry
				}
				return
			}
			seen[c.URI] = len(pool)
			pool = append(pool, entry)
		}
		if allowArtist {
			for _, c := range results.Artists.Items {
				add(c, "artist")
			}
		}
		if !artistOnly {
			for _, c := range results.Tracks.Items {
				add(c, "track")
			}
		}
		return nil
	}
	finish := func(chosen catalogChoice, margin float64) (catalogChoice, error) {
		if ctx.Err() != nil {
			return catalogChoice{}, ctx.Err()
		}
		if a.rejectedChoice(source, chosen.Item.URI) {
			return catalogChoice{}, errTrackUnclear
		}
		if artistOnly && margin < .05 && normalizeName(chosen.Item.Name) != normalizeName(title) {
			return catalogChoice{}, errTrackUnclear
		}
		a.p.Log.Printf("spotify search selected %s: %s; uri=%s; search=%s; queries=%d; score=%.3f; margin=%.3f", chosen.Kind, trackDescription(chosen.Item), chosen.Item.URI, chosen.Route, count, chosen.Score, margin)
		// Do not turn an ambiguous first guess into a self-reinforcing cache hit.
		if chosen.Route != "library" && chosen.Route != "taste" && chosen.Route != "recall" && !exactArtist && (margin >= .10 && cacheableCatalog(full, chosen.Item) || completeTrackMatch(title, artist, chosen.Item)) {
			if a.catalogCache == nil || len(a.catalogCache) >= 32 {
				a.catalogCache = map[string]catalogSpelling{}
			}
			a.catalogCache[cacheKey] = catalogSpelling{Query: chosen.Query, At: time.Now()}
		}
		a.queryMemory = musicQueryMemory{Query: full, Choice: chosen, At: time.Now()}
		recent := []musicQueryMemory{}
		for _, p := range a.queryHistory {
			if p.Choice.Item.URI != chosen.Item.URI && time.Since(p.At) < 2*time.Minute {
				recent = append(recent, p)
			}
		}
		recent = append(recent, a.queryMemory)
		if len(recent) > 4 {
			recent = recent[len(recent)-4:]
		}
		a.queryHistory = recent
		return chosen, nil
	}
	if learned, ok := a.recalled(source, artistOnly); ok {
		return finish(learned, 1)
	}
	if allowArtist && !exactArtist && artist == "" && (a.library != nil || a.taste != nil) {
		chosen, err := a.matchPersonalArtist(title, proposal, explicitArtist)
		if err != nil {
			return catalogChoice{}, err
		}
		if chosen.Kind != "" {
			return finish(chosen, 1)
		}
	}
	if a.library != nil {
		var weights map[string]int
		if a.taste != nil {
			weights = a.taste.weights
		}
		chosen, err := a.library.lookupWeighted(title, artist, artistOnly, allowArtist, weights)
		if err != nil {
			return catalogChoice{}, err
		}
		if chosen.Item.URI != "" {
			return finish(chosen, 1)
		}
	}
	if a.taste != nil {
		chosen, err := a.taste.lookup(title, artist, artistOnly, allowArtist)
		if err != nil {
			return catalogChoice{}, err
		}
		if chosen.Item.URI != "" {
			chosen.Route = "taste"
			return finish(chosen, 1)
		}
	}
	if cached, ok := a.catalogCache[cacheKey]; !exactArtist && ok && time.Since(cached.At) < 15*time.Minute {
		if err := search(cached.Query, "cache", true); err != nil {
			return catalogChoice{}, err
		}
		if chosen, margin, ok := rankCatalog(title, artist, pool, previous); ok {
			return finish(chosen, margin)
		}
	}
	if err := search(full, "spotify", false); err != nil {
		return catalogChoice{}, err
	}
	if exactArtist {
		if len(pool) == 0 {
			return catalogChoice{}, errTrackUnclear
		}
		// All remaining names match exactly. Preserve Spotify's ordering.
		pool[0].Score = 1
		margin := 1.0
		if len(pool) > 1 {
			margin = 0
		}
		return finish(pool[0], margin)
	}
	if chosen, margin, ok := rankCatalog(title, artist, pool, previous); ok && previous.Query == "" {
		if chosen.Kind == "track" && completeTrackMatch(title, artist, chosen.Item) || chosen.Kind == "artist" && chosen.Score >= .85 {
			return finish(chosen, margin)
		}
	}
	// A short clarification can reuse the previous real catalog entity without
	// carrying artists across independent requests. It is a bonus, not a filter.
	if previous.Query != "" {
		if _, ok := seen[previous.Choice.Item.URI]; !ok {
			seen[previous.Choice.Item.URI] = len(pool)
			pool = append(pool, previous.Choice)
		}
	}
	words := strings.Fields(title)
	focus := ""
	if artist != "" {
		focus = title
	} else if len(words) >= 3 {
		focus = words[len(words)-1]
	} else if containsCyrillic(full) {
		if _, _, ok := rankCatalog(title, artist, pool, previous); !ok {
			focus = romanizeQuery(full)
		}
	}
	if focus != "" && focus != full {
		if err := search(focus, "spotify", false); err != nil {
			return catalogChoice{}, err
		}
	}
	if chosen, margin, ok := rankCatalog(title, artist, pool, previous); ok && previous.Query == "" {
		if chosen.Kind == "track" && completeTrackMatch(title, artist, chosen.Item) || chosen.Kind == "artist" && chosen.Score >= .85 {
			return finish(chosen, margin)
		}
	}
	// Keep the shortlist relevant but diverse; include more than the first hit.
	ranked := rankedCatalog(title, artist, pool, previous)
	for i, c := range ranked {
		if i >= 6 {
			break
		}
		evidence = append(evidence, trackDescription(c.Item))
	}
	if a.searchHints != nil {
		hintCtx := context.WithValue(ctx, catalogEvidenceKey{}, evidence)
		if previous.Query != "" {
			hintCtx = context.WithValue(hintCtx, musicClarificationKey{}, previous.Query+" → "+trackDescription(previous.Choice.Item))
		}
		start := time.Now()
		hints, err := a.searchHints(hintCtx, raw)
		a.p.Log.Printf("spotify discovery: seconds=%.2f; hints=%d; candidates=%d; failed=%t", time.Since(start).Seconds(), len(hints), len(pool), err != nil)
		if err == nil {
			for i, hint := range hints {
				if i >= 2 {
					break
				}
				hint = strings.TrimSpace(hint)
				if hint == "" || len([]rune(hint)) > 100 {
					continue
				}
				a.p.Log.Printf("spotify discovery query: %q", hint)
				if err := search(hint, "web-ranked", true); err != nil {
					if ctx.Err() != nil {
						return catalogChoice{}, ctx.Err()
					}
					break
				}
			}
		}
	}
	if ctx.Err() != nil {
		return catalogChoice{}, ctx.Err()
	}
	if chosen, margin, ok := rankCatalog(title, artist, pool, previous); ok {
		return finish(chosen, margin)
	}
	// The cheap final native variant remains available if web had no answer.
	if len(words) > 1 && count < 5 {
		if err := search(words[0], "spotify-fallback", false); err != nil {
			return catalogChoice{}, err
		}
		if chosen, margin, ok := rankCatalog(title, artist, pool, previous); ok {
			return finish(chosen, margin)
		}
	}
	a.queryMemory = musicQueryMemory{Query: full, At: time.Now()}
	a.p.Log.Printf("spotify search unresolved: request=%q; candidates=%d", raw, len(pool))
	return catalogChoice{}, errTrackUnclear
}

// Exact title and credit can resolve a recording without a discovery round.
func completeTrackMatch(title, artist string, c item) bool {
	title = withoutTypeWords(title)
	if artist != "" {
		return matchesCredit(artist, c.Artists) && recordingMatches(title, c)
	}
	if by := adjacentCredit(libraryKey(title), c.Name); by != "" {
		return matchesCredit(by, c.Artists)
	}
	if titleScore(title, baseTitle(c.Name)) >= .88 {
		return true
	}
	for _, ar := range c.Artists {
		if titleScore(title, baseTitle(c.Name)+" "+ar.Name) >= .88 || titleScore(title, ar.Name+" "+baseTitle(c.Name)) >= .88 {
			return true
		}
	}
	return false
}

func explicitTrackRequest(raw string) bool {
	words := strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool { return !unicode.IsLetter(r) })
	for _, w := range words {
		switch w {
		case "песню", "песни", "песня", "трек":
			return true
		case "плейлист", "альбом", "исполнителя", "жанр":
			return false
		}
	}
	return false
}

// Some ASR transcripts end the imperative at «включ». Match whole
// words only, so a similarly spelled name keeps its first word.
func playbackVerb(word string) bool {
	switch word {
	case "включ", "включи", "включай", "включить", "включу", "включите", "поставь", "поставить":
		return true
	}
	return false
}

// Strip grammatical scaffolding at phrase boundaries. Quoted musical names
// are data and retain words such as "Песня" or "Ты знаешь" verbatim.
func trackRequest(raw string) (string, string) {
	quoted := false
	suffixWords := 0
	split := func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\'' }
	for _, pair := range [][2]string{{"«", "»"}, {"\"", "\""}, {"“", "”"}} {
		if i := strings.Index(raw, pair[0]); i >= 0 {
			if j := strings.Index(raw[i+len(pair[0]):], pair[1]); j >= 0 {
				prefix, _ := trackRequest(raw[:i])
				if typeWord(prefix) || prefix == "алиса" || prefix == "пожалуйста" || playbackVerb(prefix) {
					prefix = ""
				}
				end := i + len(pair[0]) + j
				suffix := strings.Trim(strings.TrimSpace(raw[end+len(pair[1]):]), ".,!?")

				if suffix == "пожалуйста" {
					suffix = ""
				}
				suffixWords = len(strings.FieldsFunc(suffix, split))
				raw = strings.TrimSpace(prefix + " " + raw[i+len(pair[0]):end] + " " + suffix)
				quoted = true
				break
			}
		}
	}
	words := strings.FieldsFunc(strings.ToLower(raw), split)
	if !quoted {
		polite := func(w string) bool {
			return w == "алиса" || w == "пожалуйста" || w == "хорошо" || w == "скажи" || w == "слушай"
		}
		for len(words) > 1 && polite(words[0]) {
			words = words[1:]
		}
		if len(words) > 2 && words[0] == "ты" && words[1] == "знаешь" && typeWord(words[2]) {
			words = words[2:]
		}
		if len(words) > 1 && words[0] == "знаешь" && typeWord(words[1]) {
			words = words[1:]
		}
		command := len(words) > 1 && playbackVerb(words[0])
		if len(words) >= 3 && !command && words[1] != "группы" && words[1] != "исполнителя" && nameScore(words[0], "включи") >= .5 {
			command = true
		}
		if command {
			words = words[1:]
		}
		for len(words) > 1 && polite(words[0]) {
			words = words[1:]
		}
		consumedType := len(words) > 1 && typeWord(words[0])
		if consumedType {
			words = words[1:]
		}
		for len(words) > 1 && words[len(words)-1] == "пожалуйста" {
			words = words[:len(words)-1]
		}
		if len(words) > 2 && strings.Contains(raw, "?") && words[len(words)-2] == "ты" && words[len(words)-1] == "знаешь" {
			words = words[:len(words)-2]
		}
		if len(words) > 1 && !consumedType && typeWord(words[len(words)-1]) && words[len(words)-2] != "этот" && words[len(words)-2] != "эту" {
			words = words[:len(words)-1]
		}
	}
	// A follow-up question is for the dialog, not part of the recording.
	for i, w := range words {
		if i == 0 || i+1 == len(words) || quoted && i < len(words)-suffixWords {
			continue
		}
		switch w {
		case "скажи", "расскажи", "назови", "покажи", "объясни", "уточни":
			if i > 1 && words[i-1] == "и" {
				i--
			}
			if quoted {
				suffixWords -= len(words) - i
			}
			words = words[:i]
		default:
			continue
		}
		break
	}
	for i, w := range words {
		if quoted && i < len(words)-suffixWords {
			continue
		}
		by := w == "от" && i+1 < len(words)
		if by {
			switch words[0] {
			case "альбом", "плейлист", "группу", "исполнителя":
				by = false
			}
		}
		if i > 0 && (by || w == "группы" || w == "исполнителя" || w == "исполнительницы") {
			return strings.Join(words[:i], " "), strings.Join(words[i+1:], " ")
		}
	}
	return strings.Join(words, " "), ""
}

// Spotify owns the ranking. This is only a discovery check for an unresolved
// utterance, not a title/artist confidence gate. An intact song title can be
// anywhere in speech even when the adjacent artist name is badly recognized.
func chooseTrack(title, artist string, candidates []item) (item, bool) {
	if artist != "" {
		for _, c := range candidates {
			for _, ar := range c.Artists {
				if normalizeName(ar.Name) == normalizeName(artist) && relatedTitle(title, c.Name) && strings.HasPrefix(c.URI, "spotify:track:") {
					return c, true
				}
			}
		}
	}
	for _, c := range candidates {
		if strings.HasPrefix(c.URI, "spotify:track:") && relatedTitle(title, c.Name) {
			return c, true
		}
	}
	return item{}, false
}

func firstCatalogItem(candidates []item, kind string) (item, bool) {
	for _, c := range candidates {
		if strings.HasPrefix(c.URI, "spotify:"+kind+":") {
			if _, err := playURI(c.URI); err == nil {
				return c, true
			}
		}
	}
	return item{}, false
}

func relatedTitle(query, candidate string) bool {
	candidate = baseTitle(candidate)
	words := strings.Fields(withoutTypeWords(query))
	size := len(strings.Fields(candidate))
	if titleScore(query, candidate) >= .60 {
		return true
	}
	// Compare title-sized phrases, without requiring the remaining words to
	// resemble a catalog artist. No artist/song aliases or per-name rules.
	if size > 0 && size <= len(words) {
		for i := 0; i+size <= len(words); i++ {
			if titleScore(strings.Join(words[i:i+size], " "), candidate) >= .70 {
				return true
			}
		}
	}
	return false
}

// Only strip edition metadata, never a generic dash or a requested remix.
func editionTitle(s string) string {
	i := strings.LastIndex(s, " - ")
	if i <= 0 {
		return s
	}
	label := libraryKey(s[i+3:])
	words := strings.Fields(label)
	if len(words) == 2 || len(words) == 3 {
		year := func(w string) bool { return len(w) == 4 && strings.Trim(w, "0123456789") == "" }
		if year(words[0]) {
			words = words[1:]
		} else if year(words[len(words)-1]) {
			words = words[:len(words)-1]
		}
	}
	switch strings.Join(words, " ") {
	case "remaster", "remastered", "deluxe edition":
		return s[:i]
	case "mix":
		if strings.HasSuffix(label, " mix") {
			return s[:i]
		}
	}
	return s
}
func baseTitle(s string) string {
	s = editionTitle(s)
	if i := strings.IndexAny(s, "(["); i > 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// Script-independent name comparison, without a dictionary of artists/songs.
// Romanization and a conservative consonant comparison handle spoken foreign
// names during initial discovery; resolved queries use Spotify ranking directly.
func normalizeName(s string) string {
	const ru = "абвгдеёжзийклмнопрстуфхцчшщъыьэюя"
	roman := []string{"a", "b", "v", "g", "d", "e", "e", "zh", "z", "i", "y", "k", "l", "m", "n", "o", "p", "r", "s", "t", "u", "f", "h", "ts", "ch", "sh", "shch", "", "y", "", "e", "yu", "ya"}
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		if i := strings.IndexRune(ru, r); i >= 0 {
			idx := len([]rune(ru[:i]))
			b.WriteString(roman[idx])
		} else if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

var soundPairs = strings.NewReplacer("ph", "f", "sh", "s", "ch", "s", "zh", "s", "th", "t", "ck", "k")

func consonants(s string) string {
	s = soundPairs.Replace(s)
	var b strings.Builder
	var previous rune
	for _, r := range s {
		if strings.ContainsRune("aeiouyhw", r) {
			continue
		}
		switch r {
		case 'b':
			r = 'p'
		case 'v':
			r = 'f'
		case 'g', 'q', 'c':
			r = 'k'
		case 'd':
			r = 't'
		case 'z':
			r = 's'
		}
		if r != previous {
			b.WriteRune(r)
		}
		previous = r
	}
	return b.String()
}
func nameScore(a, b string) float64 {
	a, b = normalizeName(a), normalizeName(b)
	if a == "" || b == "" {
		return 0
	}
	if a == b {
		return 1
	}
	plain := similarity(a, b)
	x, y := consonants(a), consonants(b)
	if len(x) >= 3 && len(y) >= 3 && plain >= .45 {
		return math.Max(plain, similarity(x, y)*.97)
	}
	return plain
}
func similarity(a, b string) float64 {
	x, y := []rune(a), []rune(b)
	if len(x) == 0 || len(y) == 0 {
		return 0
	}
	row := make([]int, len(y)+1)
	for j := range row {
		row[j] = j
	}
	for i, c := range x {
		prev := row[0]
		row[0] = i + 1
		for j, d := range y {
			old := row[j+1]
			cost := 0
			if c != d {
				cost = 1
			}
			row[j+1] = min(row[j+1]+1, row[j]+1, prev+cost)
			prev = old
		}
	}
	return 1 - float64(row[len(y)])/float64(max(len(x), len(y)))
}

// Bounded diagnostics for future mismatches, without account/session details.
func trackDescription(c item) string {
	names := []string{}
	for _, a := range c.Artists {
		names = append(names, a.Name)
	}
	return fmt.Sprintf("%s — %s", c.Name, strings.Join(names, ", "))
}

// Keep song titles literal. For artists a leading English article is often
// unspoken, and the same consonants can have different vowel spellings.
func artistScore(a, b string) float64 {
	a, b = strings.ToLower(strings.TrimSpace(a)), strings.ToLower(strings.TrimSpace(b))
	if a == b {
		return nameScore(a, b)
	}
	a, b = strings.TrimPrefix(a, "the "), strings.TrimPrefix(b, "the ")
	// Prefer the exact catalog spelling over a variant without the article.
	score := math.Min(.97, nameScore(a, b))
	if score >= .97 || containsCyrillic(a) == containsCyrillic(b) {
		return score
	}
	// Apply the same full-name check to Spotify results as to saved artists.
	// A web hint alone still cannot lower the acceptance threshold.
	spoken, original := a, b
	if containsCyrillic(b) {
		spoken, original = b, a
	}
	heard := normalizeName(spoken)
	for _, key := range artistPronunciations(libraryKey(original)) {
		if heard == key {
			return .97
		}
	}
	x, y := normalizeName(a), normalizeName(b)
	if key := consonants(x); len(key) >= 4 && key == consonants(y) && similarity(x, y) >= .4 {
		return .97
	}
	return score
}

// An original spelling is a name, not a model-provided URI or a search filter.
func latinArtistName(s string) bool {
	return !strings.Contains(s, ":") && !containsCyrillic(s) && strings.ContainsFunc(s, func(r rune) bool { return unicode.Is(unicode.Latin, r) })
}

// Across scripts, vowels, digraphs and glides are poor spelling evidence.
// Compare liquids, nasals and bilabial stops to catch unrelated proposals.
// This only admits a lookup; Spotify must return the exact original name.
func artistAnchors(sounds string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case 'l', 'r', 'm', 'n', 'p': // consonants folds b into p
			return r
		}
		return -1
	}, sounds)
}

func closeArtistSpeech(spoken, proposal string) bool {
	heard := normalizeName(spoken)
	if len(heard) < 8 || len(heard) > 64 {
		return false
	}
	for _, key := range artistPronunciations(libraryKey(proposal)) {
		if len(key) >= 8 && len(key) <= 64 && key[:4] == heard[:4] && strings.HasSuffix(heard, key[len(key)-3:]) && similarity(heard, key) >= .8 {
			return true
		}
	}
	return false
}

func groundedArtist(source, proposal string) bool {
	raw, _ := trackRequest(source)
	if name, ok := namedArtist(raw); ok {
		raw = name
	}
	words := strings.Fields(raw)
	nouns := map[string]bool{"исполнителя": true, "исполнитель": true, "группу": true, "группа": true, "артиста": true, "музыку": true, "музыка": true, "песни": true}
	for len(words) > 0 && nouns[words[0]] {
		words = words[1:]
	}
	for len(words) > 0 && nouns[words[len(words)-1]] {
		words = words[:len(words)-1]
	}
	spoken := strings.Join(words, " ")
	if containsCyrillic(spoken) && latinArtistName(proposal) {
		name := normalizeName(proposal)
		heard, spelled := consonants(normalizeName(spoken)), consonants(name)
		key := artistAnchors(heard)
		// With no anchors on either side, use the full consonant pattern.
		// This is evidence for an exact catalog lookup, never for a fuzzy hit.
		if key == artistAnchors(spelled) && (key != "" || similarity(heard, spelled) >= .5) {
			return true
		}
		if key == "" && len(words) > 1 && len(words) == len([]rune(name)) && proposal == strings.ToUpper(proposal) {
			return true
		}
	}
	return artistScore(spoken, proposal) >= .73
}

func groundedArtistEvidence(source, proposal, current string) bool {
	for _, ref := range []string{"этого исполнителя", "этой группы", "его песни", "её песни", "ее песни"} {
		if strings.Contains(strings.ToLower(source), ref) {
			for _, artist := range append([]string{current}, strings.Split(current, ",")...) {
				if nameScore(artist, proposal) >= .86 {
					return true
				}
			}
			return false
		}
	}
	return groundedArtist(source, proposal)
}

func typeWord(w string) bool {
	switch w {
	case "песню", "песня", "песни", "трек", "музыку":
		return true
	}
	return false
}
func withoutTypeWords(title string) string {
	words := strings.Fields(title)
	if len(words) > 1 && typeWord(words[0]) {
		words = words[1:]
	}
	if len(words) > 1 && typeWord(words[len(words)-1]) {
		words = words[:len(words)-1]
	}
	return strings.Join(words, " ")
}

// Articles often change in speech recognition. Keep all other title words,
// including meaningful "in", "on", etc. This is not a song dictionary.
func titleKey(s string) string {
	words := strings.Fields(strings.ToLower(s))
	if len(words) >= 3 {
		kept := []string{}
		for _, w := range words {
			if w != "the" && w != "a" && w != "an" {
				kept = append(kept, w)
			}
		}
		if len(kept) >= 2 {
			s = strings.Join(kept, " ")
		}
	}
	return normalizeName(s)
}
func titleScore(a, b string) float64 {
	return math.Max(nameScore(a, b), nameScore(titleKey(a), titleKey(b)))
}
func chooseArtist(raw string, candidates []item) (item, bool) {
	for _, c := range candidates {
		if !strings.HasPrefix(c.URI, "spotify:artist:") {
			continue
		}
		score := nameScore(raw, c.Name)
		if score == 1 || (score >= .70 && len(normalizeName(raw)) >= 6) {
			return c, true
		}
	}
	return item{}, false
}

func containsCyrillic(s string) bool {
	for _, r := range s {
		if unicode.In(r, unicode.Cyrillic) {
			return true
		}
	}
	return false
}
func romanizeQuery(s string) string {
	words := strings.Fields(s)
	for i, w := range words {
		words[i] = normalizeName(w)
	}
	return strings.Join(words, " ")
}
