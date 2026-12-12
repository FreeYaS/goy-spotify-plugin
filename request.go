package main

import (
	"errors"
	"github.com/FreeYaS/goy-core/pkg/goyplugin"
	"strings"
	"unicode"
)

// Only the utterance or an explicit reference to the current artist can provide
// search evidence. No hardcoded song/artist dictionary and no global history cuts.
func normalizeRequest(c goyplugin.MediaCommand, currentArtist string) (goyplugin.MediaCommand, error) {
	if c.Action != "play" || strings.TrimSpace(c.Source) == "" {
		return c, nil
	}
	raw := strings.ToLower(strings.TrimSpace(c.Source))
	// An explicit reference delegates entity resolution to the dialog model,
	// which has the conversation. Never search for the pronoun itself.
	if conversationalTrackReference(raw) {
		if strings.TrimSpace(c.Query) == "" || conversationalTrackReference(c.Query) {
			return c, errors.New("Уточните, какую из обсуждавшихся песен включить.")
		}
		c.Kind, c.Source = "track", ""
		return c, nil
	}
	if genericMusicRequest(raw) {
		c.Kind = ""
		c.Query = ""
		c.Source = ""
		return c, nil
	}
	for _, ref := range []string{"этого исполнителя", "этой группы", "его песню", "его песни", "её песню", "ее песню", "её песни", "ее песни"} {
		if strings.Contains(raw, ref) {
			if currentArtist == "" {
				return c, errors.New("Сейчас нет исполнителя, на которого можно сослаться. Уточните имя.")
			}
			c.Kind = "artist"
			c.Query = currentArtist
			c.Source = ""
			return c, nil
		}
	}
	// An explicit conversational reference authorizes resolving the model's
	// proposal from dialog history. Ordinary named requests never use that path.
	if strings.Contains(raw, "котор") && (strings.Contains(raw, "советов") || strings.Contains(raw, "назвал")) {
		if strings.TrimSpace(c.Query) == "" {
			return c, errTrackUnclear
		}
		c.Kind = "track"
		c.Source = ""
		return c, nil
	}
	c.Source = correctionTarget(c.Source, c.Kind == "artist")
	if c.Source == "" {
		return c, errTrackUnclear
	}
	title, artist := trackRequest(c.Source)
	if favoritePlaylistQuery(title) {
		c.Kind = "favorites"
		c.Query = ""
		return c, nil
	}
	if name, ok := namedArtist(title); ok && artist == "" && !explicitTrackRequest(c.Source) {
		c.Kind = "artist"
		if !groundedArtist(c.Source, c.Query) {
			c.Query = name
		}
		return c, nil
	}
	words := strings.Fields(title)
	if len(words) > 1 {
		kinds := map[string]string{"плейлист": "playlist", "альбом": "album", "жанр": "genre"}
		if kind := kinds[words[0]]; kind != "" {
			c.Kind = kind
			c.Query = strings.Join(words[1:], " ")
			return c, nil
		}
	}
	if artist != "" || explicitTrackRequest(c.Source) {
		c.Kind = "track"
		return c, nil
	}
	// A bad spelling suggestion is not evidence that the user wants a song.
	if c.Kind == "artist" {
		if !groundedArtistEvidence(c.Source, c.Query, currentArtist) {
			c.Query = title
		}
		if c.Query == "" {
			return c, errTrackUnclear
		}
		return c, nil
	}
	if c.Kind != "track" && title != "" {
		c.Query = title
	}
	return c, nil
}

// Strip only a leading correction, before parsing the command. Do not
// split a quoted title or treat a bare rejection as a new search.
func correctionTarget(source string, artist bool) string {
	s := strings.TrimSpace(source)
	lower := strings.ToLower(s)
	if !strings.HasPrefix(lower, "нет,") && !strings.HasPrefix(lower, "нет ") {
		return source
	}
	const separators = " ,.!?:;—–\t"
	rest := strings.TrimLeft(s[len("нет"):], separators)
	for _, prefix := range []string{"неправильно", "неверно", "не то", "не это", "я имел в виду", "я имела в виду"} {
		if strings.HasPrefix(strings.ToLower(rest), prefix) {
			tail := rest[len(prefix):]
			if target := strings.TrimLeft(tail, separators); tail == "" || target != tail {
				return target
			}
		}
	}
	_, cue := namedArtist(libraryKey(rest))
	if artist || cue || strings.HasPrefix(lower, "нет,") {
		return rest
	}
	return source
}

// Keep the type cue through normalization. Only strip a trailing imperative
// (including a common recognition error) after an explicit artist cue.
func namedArtist(title string) (string, bool) {
	cue, name, _ := strings.Cut(title, " ")
	switch cue {
	case "исполнителя", "исполнитель", "артиста", "артист", "группу", "группа":
	default:
		return "", false
	}
	if i := strings.LastIndexByte(name, ' '); i > 0 {
		last := name[i+1:]
		if playbackVerb(last) || last == "включил" {
			name = name[:i]
		}
	}
	return name, name != ""
}

func conversationalTrackReference(raw string) bool {
	title, artist := trackRequest(raw)
	if artist != "" {
		return false
	}
	switch title {
	case "её", "ее", "его", "это", "эту", "эту песню", "этот трек", "эту музыку", "песню эту", "трек этот":
		return true
	}
	return false
}

// Generic listening requests must not become a catalogue search for "музыку".
// A type cue such as "песню" keeps a similarly named song an explicit search.
func genericMusicRequest(raw string) bool {
	words := strings.FieldsFunc(strings.ToLower(raw), func(r rune) bool { return !unicode.IsLetter(r) })
	allowed := map[string]bool{"алиса": true, "пожалуйста": true, "просто": true, "мне": true, "давай": true, "музыку": true, "музыка": true, "музыки": true, "любую": true, "какую": true, "нибудь": true, "что": true, "чтонибудь": true, "какуюнибудь": true}
	music, anything := false, false
	for _, word := range words {
		if !allowed[word] && !playbackVerb(word) {
			return false
		}
		if strings.HasPrefix(word, "музык") {
			music = true
		}
		if word == "нибудь" || word == "чтонибудь" || word == "какуюнибудь" {
			anything = true
		}
	}
	return music || anything
}
