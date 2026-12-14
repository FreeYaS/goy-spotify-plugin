package main

import (
	"fmt"
	"slices"
	"strings"
	"unicode"

	"github.com/FreeYaS/goy-core/pkg/goyplugin"
)

// Keep identifiers, names and durations. No audio, album art or full API responses.
type credit struct {
	Name string `json:"name"`
	URI  string `json:"uri,omitempty"`
}
type savedSong struct {
	Duration int      `json:"duration_ms,omitempty"`
	Name     string   `json:"name"`
	URI      string   `json:"uri"`
	Artists  []credit `json:"artists"`
}
type knownArtist struct {
	credit
	count     int
	ambiguous bool
}
type songLibrary struct {
	weights map[string]int
	songs   []savedSong
	titles  map[string][]int
	artists map[string]knownArtist
	sounds  map[string]string
	spoken  map[string][]string
}

// Keep word boundaries and edition labels: Invisible (Live) is not Invisible.
func libraryKey(s string) string {
	return strings.Join(strings.FieldsFunc(strings.ToLower(s), func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }), " ")
}
func indexLibrary(songs []savedSong) *songLibrary {
	l := &songLibrary{songs: songs, titles: make(map[string][]int), artists: make(map[string]knownArtist), sounds: make(map[string]string)}
	for i := range songs {
		l.add(i)
	}
	return l
}
func (l *songLibrary) add(i int) {
	s := l.songs[i]
	k := libraryKey(s.Name)
	if _, err := playURI(s.URI); err != nil || !strings.HasPrefix(s.URI, "spotify:track:") || k == "" {
		return
	}
	if len(l.titles[k]) == 0 {
		l.addSound(k)
	}
	l.titles[k] = append(l.titles[k], i)
	for _, ar := range s.Artists {
		l.addArtist(ar)
	}
}
func (l *songLibrary) addArtist(ar credit) {
	name := libraryKey(ar.Name)
	if name == "" {
		return
	}
	a := l.artists[name]
	if a.count == 0 {
		l.addSound(name)
		for _, key := range artistAliases(name) {
			if l.spoken == nil {
				l.spoken = make(map[string][]string)
			}
			l.spoken[key] = append(l.spoken[key], name)
		}
	}
	if ar.URI != "" && a.URI != "" && ar.URI != a.URI {
		a.ambiguous = true
	}
	if a.URI == "" {
		a.credit = ar
	}
	a.count++
	l.artists[name] = a
}
func soundKey(k string) string {
	if !latinArtistName(k) {
		return ""
	}
	sound := consonants(normalizeName(k))
	if len(sound) < 4 {
		return ""
	}
	return sound
}

func (l *songLibrary) addSound(k string) {
	sound := soundKey(k)
	if sound == "" {
		return
	}
	if prior, ok := l.sounds[sound]; ok && prior != k {
		l.sounds[sound] = ""
	} else {
		l.sounds[sound] = k
	}
}

func (l *songLibrary) removeSound(k string) {
	if len(l.titles[k]) > 0 || l.artists[k].count > 0 {
		return
	}
	sound := soundKey(k)
	prior, ok := l.sounds[sound]
	if !ok {
		return
	}
	if prior == k {
		delete(l.sounds, sound)
		return
	}
	if prior != "" {
		return
	}
	// Recheck only the collision this removal may have resolved. A title
	// and an artist with the same spelling share one entry in sounds.
	var remaining string
	conflicts := func(name string) bool {
		if name == remaining || soundKey(name) != sound {
			return false
		}
		if remaining != "" {
			return true
		}
		remaining = name
		return false
	}
	for name := range l.titles {
		if conflicts(name) {
			return
		}
	}
	for name := range l.artists {
		if conflicts(name) {
			return
		}
	}
	if remaining == "" {
		delete(l.sounds, sound)
	} else {
		l.sounds[sound] = remaining
	}
}

// Speech recognition can split off a trailing number. Try one alternate
// title key only; keep word boundaries, the digits and exact titles intact.
func (l *songLibrary) titleKey(k string) string {
	if len(l.titles[k]) != 0 {
		return k
	}
	if alt := l.alternateNumberTitle(k); alt != "" {
		return alt
	}
	return k
}

func (l *songLibrary) alternateNumberTitle(k string) string {
	i := len(k)
	for i > 0 && k[i-1] >= '0' && k[i-1] <= '9' {
		i--
	}
	if i == 0 || i == len(k) {
		return ""
	}
	prefix := strings.TrimSuffix(k[:i], " ")
	if strings.TrimRightFunc(prefix, unicode.IsLetter) == prefix {
		return ""
	}
	sep := ""
	if len(prefix) == i {
		sep = " "
	}
	alt := prefix + sep + k[i:]
	if len(l.titles[alt]) > 0 {
		return alt
	}
	return ""
}

func (l *songLibrary) key(title string) string {
	k := libraryKey(title)
	if containsCyrillic(k) && len(l.titles[k]) == 0 && l.artists[k].count == 0 {
		alt := l.sounds[consonants(normalizeName(k))]
		if alt != "" && nameScore(k, alt) >= .95 {
			return alt
		}
	}
	return k
}

// Only index spelling variants of artists actually present in this account.
// Compare full pronunciations, never a partial title or a consonant prefix.
var artistSounds = strings.NewReplacer("ice", "ays", "ea", "i", "ee", "i", "ph", "f", "ck", "k", "oo", "u", "ild", "ayld", "way", "vey", "w", "v")

func artistPronunciations(name string) []string {
	if !latinArtistName(name) {
		return nil
	}
	s := strings.ReplaceAll(name, "3", "e")
	if strings.HasSuffix(s, " j") {
		s = strings.TrimSuffix(s, " j") + "dzhey"
	}
	sound := artistSounds.Replace(strings.ReplaceAll(s, " ", ""))
	if len(sound) < 5 {
		return nil
	}
	// Russian speech often devoices a final stop. Keep the voiced form as
	// well; collisions are resolved across both libraries, never by order.
	if stem, ok := strings.CutSuffix(sound, "d"); ok {
		return []string{sound, stem + "t"}
	}
	if strings.HasSuffix(sound, "eys") {
		return []string{sound, strings.TrimSuffix(sound, "s") + "z"}
	}
	if sound == strings.ReplaceAll(name, " ", "") {
		return nil
	}
	// The final t in a cluster before a spoken letter can disappear in ASR.
	if strings.HasSuffix(sound, "ltdzhey") {
		return []string{sound, strings.TrimSuffix(sound, "tdzhey") + "dzhey"}
	}
	return []string{sound}
}

// Keep word-boundary aliases separate from pronunciations and song titles.
// A single-word name already has its own entry in artists.
func artistAliases(name string) []string {
	keys := artistPronunciations(name)
	if joined := strings.ReplaceAll(name, " ", ""); joined != name && len([]rune(joined)) >= 5 {
		keys = append(keys, "="+joined)
	}
	return keys
}

func (l *songLibrary) removeArtist(name string) {
	delete(l.artists, name)
	l.removeSound(name)
	for _, key := range artistAliases(name) {
		names := slices.DeleteFunc(l.spoken[key], func(k string) bool { return k == name })
		if len(names) == 0 {
			delete(l.spoken, key)
		} else {
			l.spoken[key] = names
		}
	}
}

// A literal name wins over a pronunciation. Never break ties by map order,
// including when the two candidates came from different Spotify sources.
func (a *app) personalArtist(title string) (catalogChoice, error) {
	key := libraryKey(title)
	if name, ok := namedArtist(key); ok {
		key = name
	}
	var best catalogChoice
	joined := strings.ReplaceAll(key, " ", "")
	// Prefer original spelling, then missing spaces, then pronunciation.
	variants := []string{""}
	if len([]rune(joined)) >= 5 {
		variants = append(variants, "="+joined)
	}
	if containsCyrillic(key) {
		variants = append(variants, normalizeName(key))
	}
	for _, alias := range variants {
		for _, l := range []*songLibrary{a.library, a.taste} {
			if l == nil {
				continue
			}
			keys := []string{key}
			if alias != "" {
				keys = l.spoken[alias]
				// Direct transliterations (сомбр -> sombr) need no extra index.
				if alias[0] != '=' && len(alias) >= 5 && l.artists[alias].count > 0 {
					keys = append([]string{alias}, keys...)
				}
				if alias[0] == '=' && joined != key && l.artists[joined].count > 0 {
					keys = append([]string{joined}, keys...)
				}
			}
			for _, name := range keys {
				ar := l.artists[name]
				if ar.ambiguous {
					return catalogChoice{}, errTrackUnclear
				}
				if !strings.HasPrefix(ar.URI, "spotify:artist:") {
					continue
				}
				if _, err := playURI(ar.URI); err != nil {
					continue
				}
				if best.Item.URI != "" {
					if best.Item.URI != ar.URI {
						return catalogChoice{}, errTrackUnclear
					}
					continue
				}
				route := "library"
				if l == a.taste {
					route = "taste"
				}
				best = catalogChoice{Item: item{URI: ar.URI, Name: ar.Name}, Kind: "artist", Query: ar.Name, Route: route, Score: 1}
			}
		}
		if best.Kind != "" {
			break
		}
	}
	return best, nil
}

// A damaged transcription may use the proposed spelling only for a named
// artist already in this account. Never widen discovery to an arbitrary song.
func (a *app) matchPersonalArtist(title, proposal string, explicit bool) (catalogChoice, error) {
	c, err := a.personalArtist(title)
	if err != nil || c.Kind != "" || !explicit || !containsCyrillic(title) || !latinArtistName(proposal) {
		return c, err
	}
	known, err := a.personalArtist(proposal)
	if err != nil || known.Kind == "" || !strings.EqualFold(known.Item.Name, proposal) {
		return c, nil
	}
	if closeArtistSpeech(title, proposal) {
		return known, nil
	}
	return c, nil
}

// The model's inferred kind is weaker evidence than an explicit type or
// a known artist. Use the same personal choice for lookup and playback.
func (a *app) musicRequest(c goyplugin.MediaCommand) (goyplugin.MediaCommand, error) {
	proposal := c.Query
	c, err := normalizeRequest(c, a.last.Track.Artist)
	if err != nil || c.Action != "play" || c.Source == "" || (a.library == nil && a.taste == nil) || (c.Kind != "" && c.Kind != "artist" && c.Kind != "track") {
		return c, err
	}
	title, by := trackRequest(c.Source)
	if by != "" || explicitTrackRequest(c.Source) {
		return c, nil
	}
	name, explicit := namedArtist(title)
	if explicit {
		title = name
	}
	artist, err := a.matchPersonalArtist(title, proposal, explicit)
	if err != nil {
		return c, err
	}
	if artist.Kind != "" {
		c.Kind, c.Query = "artist", artist.Item.Name
	} else if c.Kind == "artist" && !explicit {
		key := libraryKey(title)
		for _, l := range []*songLibrary{a.library, a.taste} {
			if l != nil && len(l.titles[l.titleKey(key)]) > 0 {
				c.Kind = "track"
				break
			}
		}
	}
	return c, nil
}

func (l *songLibrary) familiarity(artists []credit) int {
	best := 0
	for _, ar := range artists {
		a := l.artists[libraryKey(ar.Name)]
		if !a.ambiguous && (ar.URI == "" || a.URI == "" || ar.URI == a.URI) {
			best = max(best, a.count)
		}
	}
	return best
}

func (l *songLibrary) lookup(title, artist string, artistOnly, allowArtist bool) (catalogChoice, error) {
	return l.lookupWeighted(title, artist, artistOnly, allowArtist, nil)
}
func (l *songLibrary) lookupWeighted(title, artist string, artistOnly, allowArtist bool, weights map[string]int) (catalogChoice, error) {
	k := l.key(title)
	if l.weights != nil {
		k = libraryKey(title)
		weights = l.weights
	}
	ar := l.artists[k]
	if allowArtist && !ar.ambiguous && strings.HasPrefix(ar.URI, "spotify:artist:") && (artistOnly || len(l.titles[k]) == 0) {
		if _, err := playURI(ar.URI); err == nil && (!artistOnly || !latinArtistName(title) || strings.EqualFold(ar.Name, title)) {
			return catalogChoice{Item: item{URI: ar.URI, Name: ar.Name}, Kind: "artist", Query: ar.Name, Route: "library", Score: 1}, nil
		}
	}
	if artistOnly {
		return catalogChoice{}, nil
	}
	k = l.titleKey(k)
	var best, second *savedSong
	var top, next int
	for _, i := range l.titles[k] {
		s := &l.songs[i]
		if len(s.Artists) == 0 || artist != "" && !matchesCredit(artist, s.Artists) {
			continue
		}
		if best != nil && (s.URI == best.URI || strings.EqualFold(s.Artists[0].Name, best.Artists[0].Name)) {
			continue
		}
		score := l.familiarity(s.Artists[:1]) + weights[s.URI] + weights[s.Artists[0].URI]
		if best == nil || score > top {
			second, next = best, top
			best, top = s, score
		} else if second == nil || score > next {
			second, next = s, score
		}
	}
	if best == nil {
		return catalogChoice{}, nil
	}
	if second != nil && top-next < 2 {
		if l.weights != nil {
			return catalogChoice{}, errTrackUnclear
		}
		return catalogChoice{}, fmt.Errorf("В избранном несколько песен с таким названием. Уточните исполнителя: %s или %s?", best.Artists[0].Name, second.Artists[0].Name)
	}
	return catalogChoice{Item: item{URI: best.URI, Name: best.Name, Artists: best.Artists}, Kind: "track", Query: best.Name, Route: "library", Score: 1}, nil
}
func matchesCredit(name string, artists []credit) bool {
	for _, ar := range artists {
		if strings.TrimPrefix(libraryKey(name), "the ") == strings.TrimPrefix(libraryKey(ar.Name), "the ") || containsCyrillic(name) != containsCyrillic(ar.Name) && artistScore(name, ar.Name) >= .9 {
			return true
		}
	}
	return false
}
