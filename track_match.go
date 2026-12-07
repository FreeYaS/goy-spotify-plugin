package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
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
	raw := strings.TrimSpace(source)
	if raw == "" {
		raw = proposal
	}
	if len([]rune(raw)) > 400 {
		return nil, errors.New("слишком длинный музыкальный запрос")
	}
	title, artist := trackRequest(raw)
	if title == "" {
		return nil, errTrackUnclear
	}
	full := strings.TrimSpace(title + " " + artist)
	queries := []string{full}
	if containsCyrillic(full) {
		queries = append(queries, romanizeQuery(full))
	}
	if artist == "" {
		if alternative := withoutTypeWords(title); alternative != title {
			queries = append(queries, alternative)
		}
	}
	words := strings.Fields(title)
	// Bounded discovery: a garbled artist must not hide a clear song title.
	if artist != "" {
		queries = append(queries, title)
	} else {
		for n := 1; n <= 2 && n < len(words); n++ {
			queries = append(queries, strings.Join(words[:n], " "))
		}
	}
	// Three ordinary Spotify queries at most; reserve two for web spelling hints.
	unique := []string{}
	initialSeen := map[string]bool{}
	for _, q := range queries {
		if q != "" && !initialSeen[q] && len(unique) < 3 {
			unique = append(unique, q)
			initialSeen[q] = true
		}
	}
	queries = unique
	seenQueries, seenTracks := map[string]bool{}, map[string]bool{}
	resolvedQueries := map[string]bool{}
	resolvedSeen := map[string]bool{}
	requestCount := 0
	candidates := []item{}
	allowArtist := artistOnly || (artist == "" && !explicitTrackRequest(raw))
	hintsRequested := false
	for i := 0; i < len(queries); i++ {
		query := queries[i]
		if requestCount >= 5 {
			break
		}
		if seenQueries[query] && (!resolvedQueries[query] || resolvedSeen[query]) {
			continue
		}
		seenQueries[query] = true
		if resolvedQueries[query] {
			resolvedSeen[query] = true
		}
		requestCount++
		searchType := "track"
		if allowArtist {
			searchType = "track,artist"
			if artistOnly {
				searchType = "artist"
			}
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
			return nil, err
		}
		route := "spotify"
		if resolvedQueries[query] {
			route = "web-fallback"
		}
		selectionTitle := title
		if resolvedQueries[query] {
			selectionTitle = query
		}
		var selectedArtist item
		artistFound := false
		if artistOnly && resolvedQueries[query] {
			selectedArtist, artistFound = firstCatalogItem(results.Artists.Items, "artist")
		} else if allowArtist {
			selectedArtist, artistFound = chooseArtist(selectionTitle, results.Artists.Items)
		}
		if artistFound {
			chosen := selectedArtist

			a.p.Log.Printf("spotify search selected artist: %s; uri=%s; search=%s; queries=%d", chosen.Name, chosen.URI, route, requestCount)
			body, err := playURI(chosen.URI)
			if err == nil {
				body.(map[string]any)["expected_artist"] = chosen.Name
			}
			return body, err
		}
		for _, candidate := range results.Tracks.Items {
			if !seenTracks[candidate.URI] && strings.HasPrefix(candidate.URI, "spotify:track:") {
				candidates = append(candidates, candidate)
				seenTracks[candidate.URI] = true
			}
		}
		selectedTrack, trackFound := item{}, false
		if resolvedQueries[query] {
			selectedTrack, trackFound = firstCatalogItem(results.Tracks.Items, "track")
		} else {
			selectedTrack, trackFound = chooseTrack(title, artist, candidates)
		}
		if chosen, ok := selectedTrack, trackFound; ok && !artistOnly {
			a.p.Log.Printf("spotify search selected: %s; uri=%s; search=%s; queries=%d", trackDescription(chosen), chosen.URI, route, requestCount)
			return playURI(chosen.URI)
		}
		// The web result resolves spelling/word order. Spotify remains the
		// source of playable URIs; do not reapply ASR similarity to this query.
		if i == len(queries)-1 && !hintsRequested && a.searchHints != nil {
			hintsRequested = true
			hints, err := a.searchHints(ctx, raw)
			if err == nil {
				for _, hint := range hints {
					if len(queries) >= 5 {
						break
					}
					hint = strings.TrimSpace(hint)
					if hint != "" && !resolvedQueries[hint] && len([]rune(hint)) <= 100 {
						a.p.Log.Printf("spotify discovery query: %q", hint)
						queries = append(queries, hint)
						resolvedQueries[hint] = true
					}
				}
			}
		}
	}
	a.p.Log.Printf("spotify search unresolved: request=%q; candidates=%d", raw, len(candidates))
	return nil, errTrackUnclear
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

func trackRequest(raw string) (string, string) {
	words := strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\'' })
	commands := map[string]bool{"включи": true, "включить": true, "включу": true, "включите": true, "поставь": true, "поставить": true}
	polite := func(w string) bool { return w == "алиса" || w == "пожалуйста" }
	for len(words) > 1 && polite(words[0]) {
		words = words[1:]
	}
	command := len(words) > 1 && commands[words[0]]
	if len(words) >= 3 && !command && words[1] != "группы" && words[1] != "исполнителя" && nameScore(words[0], "включи") >= .5 {
		command = true
	}
	if command {
		words = words[1:]
		for len(words) > 1 && polite(words[0]) {
			words = words[1:]
		}
		// Consume one grammatical type cue, never every occurrence in a title.
		if len(words) > 1 && typeWord(words[0]) {
			words = words[1:]
		}
	}
	for len(words) > 1 && words[len(words)-1] == "пожалуйста" {
		words = words[:len(words)-1]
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
