package main

import (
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
func rankedCatalog(title, artist string, pool []catalogChoice, previous musicQueryMemory) []catalogChoice {
	ranked := []catalogChoice{}
	for _, c := range pool {
		if _, err := playURI(c.Item.URI); err != nil {
			continue
		}
		query := strings.TrimSpace(title + " " + artist)
		if c.Kind == "artist" {
			c.Score = nameScore(query, c.Item.Name)
		} else {
			c.Score = catalogFit(query, c.Item)
		}
		// Native junk still invokes discovery; web-resolved pairs are never gated.
		if !c.Web && previous.Query == "" && c.Kind == "track" && !relatedTitle(title, c.Item.Name) {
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
	sort.SliceStable(ranked, func(i, j int) bool { return math.Round(ranked[i].Score*50) > math.Round(ranked[j].Score*50) })
	return ranked
}
func rankCatalog(title, artist string, pool []catalogChoice, previous musicQueryMemory) (catalogChoice, float64, bool) {
	ranked := rankedCatalog(title, artist, pool, previous)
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
	a.catalogCache = nil
	a.queryHistory = nil
	a.queryMemory = musicQueryMemory{}
}
