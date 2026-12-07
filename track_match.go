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

// Initial queries come from the current utterance, never a dialog model's
// proposed artist. Web-resolved spellings become new Spotify queries and are
// not compared again to the original, potentially damaged ASR text.
func (a *app) resolveTrack(ctx context.Context, proposal, source string) (any, error) {
	return a.resolveCatalog(ctx, proposal, source, false)
}

func (a *app) resolveCatalog(ctx context.Context, proposal, source string, artistOnly bool) (any, error) {
	chosen, err := a.findCatalog(ctx, proposal, source, artistOnly)
	if err != nil {
		return nil, err
	}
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

// findCatalog is shared by read-only discovery and playback. All playable web
// alternatives remain eligible: scores order candidates, never reject a pair.
// Calls are serialized by app.mu; no dialog history or model-invented artist.
func (a *app) findCatalog(ctx context.Context, proposal, source string, artistOnly bool) (catalogChoice, error) {
	raw := strings.TrimSpace(source)
	if raw == "" {
		raw = proposal
	}
	if len([]rune(raw)) > 400 {
		return catalogChoice{}, errors.New("слишком длинный музыкальный запрос")
	}
	title, artist := trackRequest(raw)
	if title == "" {
		return catalogChoice{}, errTrackUnclear
	}
	full := strings.TrimSpace(title + " " + artist)
	allowArtist := artistOnly || (artist == "" && !explicitTrackRequest(raw))
	previous := a.clarification(full)
	if artist != "" || artistOnly && previous.Choice.Kind != "artist" || !allowArtist && previous.Choice.Kind == "artist" {
		previous = musicQueryMemory{}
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
			if !web && kind == "artist" {
				if _, ok := chooseArtist(title, []item{c}); !ok {
					return
				}
			}
			if web && kind == "artist" && !artistOnly {
				if _, ok := chooseArtist(query, []item{c}); !ok {
					return
				}
			}
			entry := catalogChoice{Item: c, Kind: kind, Query: query, Route: route, Web: web}
			if old, ok := seen[c.URI]; ok {
				if web && !pool[old].Web {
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
		a.p.Log.Printf("spotify search selected %s: %s; uri=%s; search=%s; queries=%d; score=%.3f; margin=%.3f", chosen.Kind, trackDescription(chosen.Item), chosen.Item.URI, chosen.Route, count, chosen.Score, margin)
		// Do not turn an ambiguous first guess into a self-reinforcing cache hit.
		if margin >= .10 && cacheableCatalog(full, chosen.Item) || completeTrackMatch(title, artist, chosen.Item) {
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
	if cached, ok := a.catalogCache[cacheKey]; ok && time.Since(cached.At) < 15*time.Minute {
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
	if chosen, margin, ok := rankCatalog(title, artist, pool, previous); ok && previous.Query == "" {
		if chosen.Kind == "track" && completeTrackMatch(title, artist, chosen.Item) || chosen.Kind == "artist" && nameScore(title, chosen.Item.Name) >= .85 {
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
		if chosen.Kind == "track" && completeTrackMatch(title, artist, chosen.Item) || chosen.Kind == "artist" && nameScore(title, chosen.Item.Name) >= .85 {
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

// Confidence routes uncertain results to web; it never rejects a playable
// fallback. Partial titles alone must not outrank the rest of the utterance.
func completeTrackMatch(title, artist string, c item) bool {
	title = withoutTypeWords(title)
	if artist != "" {
		for _, ar := range c.Artists {
			if titleScore(title, baseTitle(c.Name)) >= .88 && nameScore(artist, ar.Name) >= .9 {
				return true
			}
		}
		return false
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

// Strip grammatical scaffolding at phrase boundaries. Quoted musical names
// are data and retain words such as "Песня" or "Ты знаешь" verbatim.
func trackRequest(raw string) (string, string) {
	quoted := false
	for _, pair := range [][2]string{{"«", "»"}, {"\"", "\""}, {"“", "”"}} {
		if i := strings.Index(raw, pair[0]); i >= 0 {
			if j := strings.Index(raw[i+len(pair[0]):], pair[1]); j >= 0 {
				prefix, _ := trackRequest(raw[:i])
				if typeWord(prefix) || prefix == "алиса" || prefix == "пожалуйста" || prefix == "включи" || prefix == "поставь" || prefix == "включите" || prefix == "включить" || prefix == "поставить" {
					prefix = ""
				}
				end := i + len(pair[0]) + j
				suffix := strings.Trim(strings.TrimSpace(raw[end+len(pair[1]):]), ".,!?")
				if suffix == "пожалуйста" {
					suffix = ""
				}
				raw = strings.TrimSpace(prefix + " " + raw[i+len(pair[0]):end] + " " + suffix)
				quoted = true
				break
			}
		}
	}
	words := strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\'' })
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
		commands := map[string]bool{"включи": true, "включить": true, "включу": true, "включите": true, "поставь": true, "поставить": true}
		command := len(words) > 1 && commands[words[0]]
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
	for i, w := range words {
		if i > 0 && (w == "группы" || w == "исполнителя" || w == "исполнительницы") {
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

func baseTitle(s string) string {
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
func consonants(s string) string {
	s = strings.NewReplacer("ph", "f", "sh", "s", "ch", "s", "zh", "s", "th", "t", "ck", "k").Replace(s)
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

func groundedArtist(source, proposal string) bool {
	raw, _ := trackRequest(source)
	words := strings.Fields(raw)
	nouns := map[string]bool{"исполнителя": true, "исполнитель": true, "группу": true, "группа": true, "артиста": true, "музыку": true, "музыка": true, "песни": true}
	for len(words) > 0 && nouns[words[0]] {
		words = words[1:]
	}
	for len(words) > 0 && nouns[words[len(words)-1]] {
		words = words[:len(words)-1]
	}
	return nameScore(strings.Join(words, " "), proposal) >= .73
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
