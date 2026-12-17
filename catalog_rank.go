package main

import (
	"context"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"
)

// Token coverage rewards the complete name, not just one shared title word.
// Cross-script comparison uses the same general phonetics as Spotify discovery.
func wordCoverage(query, name string) float64 {
	words := strings.Fields(query)
	names := strings.Fields(name)
	total, sum := 0.0, 0.0
	for _, w := range words {
		weight := float64(utf8.RuneCountInString(w))
		if weight <= 1 {
			weight = .15
		}
		best := 0.0
		for _, n := range names {
			best = math.Max(best, nameScore(w, n))
		}
		sum += weight * best
		total += weight
	}
	if total == 0 {
		return 0
	}
	return sum / total
}
func catalogFit(query string, c item) float64 {
	title := baseTitle(c.Name)
	forward := math.Max(titleScore(query, title), wordCoverage(query, title))
	joint := titleScore(query, title)
	for _, ar := range c.Artists {
		joint = math.Max(joint, math.Max(titleScore(query, title+" "+ar.Name), titleScore(query, ar.Name+" "+title)))
	}
	return .5*forward + .35*joint + .15*wordCoverage(title, query)
}
func recordingMatches(title string, c item) bool {
	return libraryKey(title) == libraryKey(c.Name) || titleScore(title, baseTitle(c.Name)) >= .88
}

// A complete catalogue title at one edge leaves a potential artist at the other.
// Do not split arbitrary words in titles or trust the model's spelling alone.
func adjacentCredit(query, name string) string {
	title := libraryKey(baseTitle(name))
	if title == "" || libraryKey(name) == query {
		return ""
	}
	if artist, ok := strings.CutSuffix(query, " "+title); ok {
		return artist
	}
	if artist, ok := strings.CutPrefix(query, title+" "); ok {
		return artist
	}
	return ""
}

func requestedRecording(query string, pool []catalogChoice) (string, string) {
	query = libraryKey(query)
	var title, artist string
	var confirmed, baseMatch bool
	for _, c := range pool {
		if c.Kind != "track" {
			continue
		}
		name := libraryKey(baseTitle(c.Item.Name))
		if libraryKey(c.Item.Name) == query {
			return "", ""
		}
		// A title without its edition outranks a guessed credit, not a verified one.
		if name == query {
			baseMatch = true
			continue
		}
		if confirmed {
			continue
		}
		by := adjacentCredit(query, c.Item.Name)
		if by == "" || by == "the" || by == "a" || by == "an" {
			continue
		}
		if matchesCredit(by, c.Item.Artists) {
			// Keep looking for a complete title elsewhere in the response.
			title, artist, confirmed = name, by, true
			continue
		}
		// Missing recording: do not fall back to a cover when only the
		// artist differs. Short damaged ASR fragments still need discovery.
		sameScript := len(c.Item.Artists) > 0 && containsCyrillic(c.Item.Artists[0].Name)
		foreignTitle := !containsCyrillic(name) && strings.Contains(name, " ")
		if len(name) > len(title) && (latinArtistName(by) || containsCyrillic(by) && (sameScript || foreignTitle)) {
			title, artist = name, by
		}
	}
	if baseMatch && !confirmed {
		return "", ""
	}
	return title, artist
}
func rankedCatalog(title, artist string, pool []catalogChoice, previous musicQueryMemory) []catalogChoice {
	return catalogResults(title, artist, pool, previous, false)
}

// Only the read-only agent search can offer partial matches. Legacy direct
// playback still needs a confident recording match.
func catalogResults(title, artist string, pool []catalogChoice, previous musicQueryMemory, allowPartial bool) []catalogChoice {
	var literalKey string
	if allowPartial {
		literalKey = libraryKey(title)
	}
	if artist == "" {
		if name, by := requestedRecording(title, pool); by != "" {
			title, artist = name, by
		}
	}
	var pattern titleSearch
	if allowPartial {
		pattern = searchTitle(libraryKey(title))
	}
	ranked := []catalogChoice{}
	for _, c := range pool {
		if _, err := playURI(c.Item.URI); err != nil {
			continue
		}
		fragment := false
		if allowPartial && c.Kind == "track" {
			name := libraryKey(c.Item.Name)
			c.exactTitle = name == literalKey
			fragment = pattern.score(name) > 0
		}
		if artist != "" && (c.Kind != "track" || !matchesCredit(artist, c.Item.Artists) || !fragment && !recordingMatches(title, c.Item)) {
			continue
		}
		query := strings.TrimSpace(title + " " + artist)
		if c.Kind == "artist" {
			c.Score = artistScore(query, c.Item.Name)
		} else {
			c.Score = catalogFit(query, c.Item)
		}
		// Discovery can repair damaged speech, but a search hit must still
		// match the spoken title or the resolved artist/title pair.
		if previous.Query == "" && c.Kind == "track" && !fragment && !relatedTitle(title, c.Item.Name) && (!c.Web || !completeTrackMatch(c.Query, "", c.Item)) {
			continue
		}
		if c.Web {
			c.Score += .12 + .08*catalogFit(c.Query, c.Item)
		}
		if artist != "" {
			best := 0.0
			for _, ar := range c.Item.Artists {
				best = math.Max(best, nameScore(artist, ar.Name))
			}
			c.Score += .18 * best
		}
		if previous.Query != "" {
			c.Score += .28 * catalogFit(previous.Query, c.Item)
			if c.Item.URI == previous.Choice.Item.URI {
				c.Score += .12
			}
		}
		for _, edition := range []string{"live", "remix", "karaoke", "cover"} {
			if strings.Contains(strings.ToLower(c.Item.Name), edition) && !strings.Contains(strings.ToLower(query), edition) {
				c.Score -= .05
			}
		}
		ranked = append(ranked, c)
	}
	sort.SliceStable(ranked, func(i, j int) bool {
		if ranked[i].exactTitle != ranked[j].exactTitle {
			return ranked[i].exactTitle
		}
		left, right := math.Round(ranked[i].Score*50), math.Round(ranked[j].Score*50)
		if left == right {
			return ranked[i].familiar > ranked[j].familiar
		}
		return left > right
	})
	return ranked
}
func rankCatalog(title, artist string, pool []catalogChoice, previous musicQueryMemory) (catalogChoice, float64, bool) {
	return bestCatalog(rankedCatalog(title, artist, pool, previous))
}

func bestCatalog(ranked []catalogChoice) (catalogChoice, float64, bool) {
	if len(ranked) == 0 {
		return catalogChoice{}, 0, false
	}
	margin := ranked[0].Score
	for _, next := range ranked[1:] {
		same := normalizeName(baseTitle(next.Item.Name)) == normalizeName(baseTitle(ranked[0].Item.Name)) && len(next.Item.Artists) > 0 && len(ranked[0].Item.Artists) > 0 && normalizeName(next.Item.Artists[0].Name) == normalizeName(ranked[0].Item.Artists[0].Name)
		if !same {
			margin -= next.Score
			break
		}
	}
	return ranked[0], margin, true
}

// Only a short continuation that sounds like the preceding requested name can
// borrow context. Unrelated complete requests never inherit a previous artist.
func (a *app) clarification(query string) musicQueryMemory {
	history := a.queryHistory
	if len(history) == 0 {
		history = []musicQueryMemory{a.queryMemory}
	}
	for i := len(history) - 1; i >= 0; i-- {
		p := history[i]
		if query == p.Query {
			return musicQueryMemory{}
		}
		if p.Query == "" || time.Since(p.At) > 2*time.Minute || p.Choice.Item.URI == "" {
			continue
		}
		if len(strings.Fields(query)) > 3 {
			continue
		}
		old := strings.Fields(p.Query)
		for n := 1; n <= min(2, len(old)); n++ {
			if nameScore(query, strings.Join(old[len(old)-n:], " ")) >= .72 {
				return p
			}
		}
		if nameScore(query, p.Query) >= .72 || nameScore(query, p.Choice.Item.Name) >= .60 && wordCoverage(query, p.Choice.Item.Name) >= .65 {
			return p
		}
	}
	return musicQueryMemory{}
}

func cacheableCatalog(query string, c item) bool {
	if titleScore(query, baseTitle(c.Name)) >= .8 {
		return true
	}
	for _, ar := range c.Artists {
		if titleScore(query, baseTitle(c.Name)+" "+ar.Name) >= .75 || titleScore(query, ar.Name+" "+baseTitle(c.Name)) >= .75 {
			return true
		}
	}
	return false
}

func (a *app) clearCatalogContext() {
	a.selection = agentSelection{}
	if a.agentEnabled {
		ctx, cancel := context.WithTimeout(a.ctx, time.Second)
		defer cancel()
		if err := a.p.Call(ctx, "history.clear_choices", map[string]string{"tool": "spotify_search"}, &struct{}{}); err != nil {
			a.p.Log.Printf("could not invalidate search context")
		}
	}
	a.catalogCache = nil
	a.queryHistory = nil
	a.queryMemory = musicQueryMemory{}
	a.searchAt = time.Time{}
}
