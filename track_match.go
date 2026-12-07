package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strings"
	"unicode"
)

var errTrackUnclear = errors.New("Не удалось уверенно найти музыку. Уточните название песни или исполнителя; музыка не изменена.")

// Search candidates come from Spotify; only the original request is evidence
// for choosing them. In particular, a model-proposed artist is never evidence.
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
	queries := []string{strings.TrimSpace(title + " " + artist)}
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
	seenQueries, seenTracks := map[string]bool{}, map[string]bool{}
	candidates := []item{}
	allowArtist := artistOnly || (artist == "" && !explicitTrackRequest(raw))
	hintsRequested := false
	for i := 0; i < len(queries); i++ {
		query := queries[i]
		if len(seenQueries) >= 5 {
			break
		}
		if seenQueries[query] {
			continue
		}
		seenQueries[query] = true
		searchType := "track"
		if allowArtist {
			searchType = "track,artist"
			if artistOnly {
				searchType = "artist"
			}
		}
		q := url.Values{"q": {query}, "type": {searchType}, "limit": {"5"}}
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
		if allowArtist {
			if chosen, ok := chooseArtist(title, results.Artists.Items); ok {
				a.p.Log.Printf("spotify search selected artist: %s; uri=%s", chosen.Name, chosen.URI)
				body, err := playURI(chosen.URI)
				if err == nil {
					body.(map[string]any)["expected_artist"] = chosen.Name
				}
				return body, err
			}
		}
		for _, candidate := range results.Tracks.Items {
			if !seenTracks[candidate.URI] && strings.HasPrefix(candidate.URI, "spotify:track:") {
				candidates = append(candidates, candidate)
				seenTracks[candidate.URI] = true
			}
		}
		if chosen, ok := chooseTrack(title, artist, candidates); ok && !artistOnly {
			a.p.Log.Printf("spotify search selected: %s; uri=%s", trackDescription(chosen), chosen.URI)
			return playURI(chosen.URI)
		}
		// Discovery hints only extend the catalog query, never supply identity or
		// an artist as evidence. Final selection still compares Spotify to raw speech.
		if i == len(queries)-1 && !hintsRequested && a.searchHints != nil {
			hintsRequested = true
			hints, err := a.searchHints(ctx, raw)
			if err == nil {
				for _, hint := range hints {
					if len(queries) >= 5 {
						break
					}
					hint = strings.TrimSpace(hint)
					if hint != "" && !seenQueries[hint] && len([]rune(hint)) <= 100 && !strings.Contains(hint, ":") && nameScore(title+" "+artist, hint) >= .55 {
						a.p.Log.Printf("spotify discovery query: %q", hint)
						queries = append(queries, hint)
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

type scoredTrack struct {
	item     item
	score    float64
	identity string
}

func chooseTrack(title, artist string, candidates []item) (item, bool) {
	// A title without an artist uses the first exact title match in Spotify's
	// relevance order; other candidates still need phonetic disambiguation.
	if artist == "" {
		for _, candidate := range candidates {
			if titleKey(title) == titleKey(baseTitle(candidate.Name)) {
				return candidate, true
			}
		}
	}
	ranked := []scoredTrack{}
	for _, c := range candidates {
		score := trackScore(title, artist, c)
		if score < .88 {
			continue
		}
		names := []string{}
		for _, a := range c.Artists {
			names = append(names, normalizeName(a.Name))
		}
		ranked = append(ranked, scoredTrack{c, score, titleKey(baseTitle(c.Name)) + "/" + strings.Join(names, "/")})
	}
	sort.SliceStable(ranked, func(i, j int) bool { return ranked[i].score > ranked[j].score })
	if len(ranked) == 0 {
		if artist == "" {
			if alternative := withoutTypeWords(title); alternative != title {
				return chooseTrack(alternative, "", candidates)
			}
		}
		return item{}, false
	}
	for _, r := range ranked[1:] {
		if r.identity != ranked[0].identity && ranked[0].score-r.score < .08 {
			return item{}, false
		}
	}
	return ranked[0].item, true
}
func trackScore(title, artist string, c item) float64 {
	scorePair := func(t, a string) float64 {
		ts := titleScore(t, baseTitle(c.Name))
		if ts < .86 {
			return 0
		}
		if a == "" {
			if ts < .94 {
				return 0
			}
			return ts
		}
		as := 0.0
		for _, ar := range c.Artists {
			as = math.Max(as, nameScore(a, ar.Name))
		}
		// ASR may merge a short connector into an artist name. Compare one
		// leading spoken token less only with a strong independently matched title.
		aw := strings.Fields(a)
		if len(aw) > 2 && ts >= .97 {
			for _, ar := range c.Artists {
				as = math.Max(as, nameScore(strings.Join(aw[1:], " "), ar.Name)*.97)
			}
		}
		if as < .73 {
			return 0
		}
		return .65*ts + .35*as
	}
	if artist != "" {
		return scorePair(title, artist)
	}
	best := scorePair(title, "")
	words := strings.Fields(title)
	for i := 1; i < len(words); i++ {
		left, right := strings.Join(words[:i], " "), strings.Join(words[i:], " ")
		best = math.Max(best, scorePair(left, right))
		best = math.Max(best, scorePair(right, left))
	}
	return best
}
func baseTitle(s string) string {
	if i := strings.IndexAny(s, "(["); i > 0 {
		return strings.TrimSpace(s[:i])
	}
	return s
}

// Script-independent name comparison, without a dictionary of artists/songs.
// Romanization and a conservative consonant comparison handle spoken foreign
// names; a margin between candidates is still required above.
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
	best := item{}
	score, second := 0.0, 0.0
	for _, c := range candidates {
		if !strings.HasPrefix(c.URI, "spotify:artist:") {
			continue
		}
		s := nameScore(raw, c.Name)
		if s > score {
			if normalizeName(c.Name) != normalizeName(best.Name) {
				second = score
			}
			best, score = c, s
		} else if normalizeName(c.Name) != normalizeName(best.Name) {
			second = math.Max(second, s)
		}
	}
	if score == 1 {
		return best, true
	}
	return best, score >= .73 && score-second >= .10 && len(normalizeName(raw)) >= 6
}
