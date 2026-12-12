package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// One local profile per binding, protected by app.mu. Do not retain transcripts.
const recallLimit = 128

type voiceProfile struct {
	play    *voicePlay
	Account string
	Entries []voiceEntry
	user    string
}
type voiceEntry struct {
	Key, URI, Name, Artist string
	Score                  int
	At                     int64
}

func voiceHash(s string) string   { h := sha256.Sum256([]byte(s)); return hex.EncodeToString(h[:]) }
func (a *app) recallPath() string { return filepath.Join(a.p.DataDir, "recall-v1.json") }
func (a *app) loadRecall(user string) {
	if a.voice.user == user {
		return
	}
	a.selection = agentSelection{}
	a.voice = voiceProfile{user: user, Account: voiceHash(user)}
	f, err := os.Open(a.recallPath())
	if err != nil {
		return
	}
	defer f.Close()
	var v voiceProfile
	if json.NewDecoder(io.LimitReader(f, 256<<10)).Decode(&v) == nil && v.Account == a.voice.Account && len(v.Entries) <= recallLimit {
		a.voice.Entries = v.Entries
	}
}

// The full named object must match, not just a phonetic fragment. An explicit
// artist on a track request always goes to the ordinary constrained search.
func voiceKey(source string) (key, kind, artist string) {
	if source == "" || len(source) > 512 || genericMusicRequest(source) || conversationalTrackReference(source) {
		return
	}
	title, artist := trackRequest(source)
	if explicitTrackRequest(source) || artist != "" {
		kind = "track"
	}
	first, _, _ := strings.Cut(title, " ")
	switch first {
	case "альбом", "плейлист", "жанр":
		return
	}
	if name, ok := namedArtist(title); ok && kind == "" {
		kind, title = "artist", name
	}
	title = libraryKey(title)
	if title == "" || favoritePlaylistQuery(title) {
		return
	}
	return voiceHash(title), kind, artist
}
func (v voiceEntry) weight(now time.Time) int {
	age := now.Sub(time.Unix(v.At, 0))
	if age < 0 || age >= 180*24*time.Hour {
		return 0
	}
	decay := int(age / (30 * 24 * time.Hour))
	if v.Score < 0 {
		return min(0, v.Score+decay)
	}
	return max(0, v.Score-decay)
}
func (a *app) recalled(source string, artistOnly bool) (catalogChoice, bool) {
	if len(a.voice.Entries) == 0 {
		return catalogChoice{}, false
	}
	key, kind, artist := voiceKey(source)
	if artist != "" || key == "" {
		return catalogChoice{}, false
	}
	var best catalogChoice
	top := 1
	now := time.Now()
	for _, v := range a.voice.Entries {
		if v.Key != key || v.Name == "" {
			continue
		}
		score := v.weight(now)
		if score < 2 || score < top {
			continue
		}
		if _, err := playURI(v.URI); err != nil {
			continue
		}
		c := catalogChoice{Item: item{URI: v.URI, Name: v.Name}, Query: v.Name, Route: "recall", Score: 1}
		switch {
		case strings.HasPrefix(v.URI, "spotify:artist:") && kind != "track":
			c.Kind = "artist"
		case strings.HasPrefix(v.URI, "spotify:track:") && kind != "artist" && !artistOnly && v.Artist != "":
			c.Kind = "track"
			c.Item.Artists = []credit{{Name: v.Artist}}
			title, _ := trackRequest(source)
			if by := adjacentCredit(libraryKey(title), v.Name); by != "" && !matchesCredit(by, c.Item.Artists) {
				continue
			}
		default:
			continue
		}
		if score == top && best.Item.URI != v.URI {
			best = catalogChoice{}
			continue
		}
		best = c
		top = score
	}
	return best, best.Kind != ""
}

// A single candidate exists only for a named voice command. A queued command,
// an account-wide Spotify status and autoplay are not listening evidence.
type voicePlay struct {
	choice                                 voiceEntry
	track, requestedArtist, requestedTitle string
	explicitTitle                          bool
	started, last, checked                 time.Time
	pos, played                            int
	corrected, credited, rejected          bool
}

func (a *app) voiceControl(source string, cmd nativeCommand, correctedKey string, now time.Time) {
	if a.voice.user == "" {
		return
	}
	p := a.voice.play
	switch cmd.Action {
	case "next", "previous", "stop":
		if cmd.Action == "next" && p != nil && p.track != "" && !p.credited && !p.rejected && now.Sub(p.started) < 15*time.Second {
			a.vote(p.choice, -1, now)
		}
		a.voice.play = nil
	case "seek", "pause", "resume":
		if p != nil {
			p.last = time.Time{}
		}
	case "play":
		a.voice.play = nil
		key, kind, artist := voiceKey(source)
		if key == "" {
			return
		}
		if correctedKey != "" {
			key = correctedKey
		}
		v := voiceEntry{Key: key}
		switch {
		case len(cmd.URIs) == 1 && strings.HasPrefix(cmd.URIs[0], "spotify:track:") && kind != "artist":
			v.URI = cmd.URIs[0]
		case cmd.ExpectedArtist != "" && strings.HasPrefix(cmd.ContextURI, "spotify:artist:") && kind != "track":
			v.URI = cmd.ContextURI
			v.Name = cmd.ExpectedArtist
		default:
			return
		}
		// Keep the bounded request in memory only, never in the preference file.
		title, _ := trackRequest(source)
		a.voice.play = &voicePlay{choice: v, requestedTitle: title, requestedArtist: artist, started: now, corrected: correctedKey != "",
			explicitTitle: kind == "track" || strings.ContainsAny(source, "«\"“"),
		}
	}
}

func (a *app) voiceProgress(s playback, now time.Time) {
	p := a.voice.play
	a.checkRejection()
	if p == nil || p.rejected {
		return
	}
	if p.track != "" && p.track != s.Item.URI {
		a.voice.play = nil
		return
	}
	if !s.Playing {
		p.last = time.Time{}
		return
	}
	if p.track == "" {
		if now.Sub(p.started) > 15*time.Second {
			a.voice.play = nil
			return
		}
		if s.Item.URI == "" || len(s.Item.Artists) == 0 {
			return
		}
		if strings.HasPrefix(p.choice.URI, "spotify:track:") {
			if s.Item.URI != p.choice.URI || s.Item.Name == "" {
				return
			}
			if p.requestedArtist != "" && !matchesCredit(p.requestedArtist, s.Item.Artists) {
				a.voice.play = nil
				return
			}
			p.choice.Name = s.Item.Name
			p.choice.Artist = s.Item.Artists[0].Name
		} else if !matchesCredit(p.choice.Name, s.Item.Artists) {
			return
		}
		p.track = s.Item.URI
	}
	if p.credited {
		return
	}
	// Count only consecutive advances at playback speed, not jumps or idle time.
	wall := int(now.Sub(p.last).Milliseconds())
	delta := s.Progress - p.pos
	if !p.last.IsZero() && wall > 0 && wall <= 12000 && delta > 0 && delta <= wall+1000 {
		p.played += min(delta, wall)
	}
	p.pos = s.Progress
	p.last = now
	switch {
	case p.corrected && p.played >= 12000:
		a.vote(p.choice, 4, now)
	case s.Item.Duration > 0 && p.played >= 10000 && p.played >= s.Item.Duration*2/3:
		a.vote(p.choice, 1, now)
	default:
		return
	}
	p.credited = true
}

func (a *app) voiceLike(uri string, liked bool, now time.Time) {
	if !liked {
		entries := a.voice.Entries
		a.voice.Entries = slices.DeleteFunc(entries, func(v voiceEntry) bool { return v.URI == uri })
		if len(entries) != len(a.voice.Entries) {
			a.saveRecall()
		}
	}
	if p := a.voice.play; p != nil && p.track == uri && !p.rejected {
		if liked {
			a.vote(p.choice, 3, now)
		} else if p.choice.URI != uri {
			a.vote(p.choice, -1, now)
		}
		p.credited = true
	}
}

// A strong correction or like replaces the old preference. A single ordinary
// listen scores one; a second independent request is required for recall.
func (a *app) vote(candidate voiceEntry, delta int, now time.Time) {
	if a.voice.user == "" || candidate.Name == "" || len(candidate.Name)+len(candidate.Artist) > 512 {
		return
	}
	kept := a.voice.Entries[:0]
	for _, old := range a.voice.Entries {
		points := old.weight(now)
		if points == 0 {
			continue
		}
		if old.Key == candidate.Key {
			if old.URI == candidate.URI {
				if delta > 0 {
					candidate.Score = max(0, points)
				} else if delta == -1 {
					candidate.Score = points
				}
				continue
			}
			if delta >= 3 && points > 0 {
				continue
			}
		}
		kept = append(kept, old)
	}
	candidate.Score = max(-4, min(5, candidate.Score+delta))
	candidate.At = now.Unix()
	if candidate.Score != 0 {
		kept = append(kept, candidate)
	}
	a.voice.Entries = kept[max(0, len(kept)-recallLimit):]
	a.saveRecall()
}
func (a *app) saveRecall() {
	path := a.recallPath()
	data, err := json.Marshal(a.voice)
	if err == nil {
		err = os.WriteFile(path+".tmp", data, 0600)
	}
	if err == nil {
		err = os.Rename(path+".tmp", path)
	}
	if err != nil {
		_ = os.Remove(path + ".tmp")
		a.p.Log.Print("spotify: could not persist voice preferences")
	}
}

// A quoted or explicitly typed title is indivisible. Only an untyped
// request can contain an artist adjacent to the title.
func (p *voicePlay) correctionTitle(artist string) string {
	requested, played := p.requestedTitle, baseTitle(p.choice.Name)
	if p.explicitTitle || libraryKey(requested) == libraryKey(played) {
		return requested
	}
	words := strings.Fields(requested)
	if len(words) == 1 && containsCyrillic(requested) && latinArtistName(played) && !strings.Contains(played, " ") {
		// Require a full phonetic match, including soft g and voiced s.
		heard := strings.ReplaceAll(normalizeName(requested), "dzh", "g")
		if strings.ReplaceAll(heard, "z", "s") == strings.ReplaceAll(normalizeName(played), "z", "s") {
			return played
		}
	}
	for i := 1; i < len(words); i++ {
		left, right := strings.Join(words[:i], " "), strings.Join(words[i:], " ")
		if matchesCredit(artist, []credit{{Name: left}}) {
			return right
		}
		if matchesCredit(artist, []credit{{Name: right}}) {
			return left
		}
	}
	return requested
}

// dialogKey strips leading wake words after normalizing a transcript.
func dialogKey(text string) string {
	key := libraryKey(text)
	for {
		word, rest, _ := strings.Cut(key, " ")
		if word != "алиса" {
			return key
		}
		key = rest
	}
}

// Only a recent locally confirmed recording can anchor a change of performer.
// A complaint is feedback, never a new song title. An accepted offer needs a
// model query containing the actual title; the query alone cannot replace it.
func (a *app) correction(source, proposal string, now time.Time) (string, string, error) {
	text := dialogKey(source)
	var artist string
	offer := false
	switch text {
	case "да", "хочу", "да хочу", "давай", "да включай", "хочу включи":
		offer = true
	case "это не тот исполнитель", "не тот исполнитель", "другой исполнитель", "это другой исполнитель", "не та группа":
		return "", "", errTrackUnclear
	default:
		if rest, ok := strings.CutPrefix(text, "это не "); ok {
			artist, _, _ = strings.Cut(rest, " это ")
			if artist == "то" || artist == "он" || artist == "она" {
				return "", "", errTrackUnclear
			}
		} else {
			for _, prefix := range []string{"нет от ", "нет группы ", "нет исполнителя ", "не это от ", "исполнитель этой песни группа ", "исполнитель этой песни "} {
				if name, ok := strings.CutPrefix(text, prefix); ok {
					artist = name
					break
				}
			}
		}
		if artist == "" {
			return source, "", nil
		}
	}
	p := a.voice.play
	if strings.Contains(source, "?") {
		return "", "", errTrackUnclear
	}
	if p == nil || p.track == "" || !strings.HasPrefix(p.choice.URI, "spotify:track:") || now.Sub(p.started) > 2*time.Minute {
		// Without a recent song, «нет, исполнителя X» still names an artist.
		if strings.HasPrefix(text, "нет исполнителя ") {
			return source, "", nil
		}
		return "", "", errTrackUnclear
	}
	if strings.HasPrefix(text, "нет исполнителя ") && normalizeName(artist) == normalizeName(p.choice.Name) {
		return source, p.choice.Key, nil
	}
	title := baseTitle(p.choice.Name)
	if !offer && p.requestedTitle != "" {
		title = p.correctionTitle(artist)
	}
	by := adjacentCredit(libraryKey(proposal), title)
	if offer {
		a.heardMu.Lock()
		offered := a.offerArtist
		fresh := a.offerTurn == a.heardTurn && !a.offerAt.Before(p.started) && now.Sub(a.offerAt) <= 45*time.Second
		a.heardMu.Unlock()
		if !fresh || offered == "" || !matchesCredit(offered, []credit{{Name: by}}) {
			return "", "", errTrackUnclear
		}
		artist = by
	} else if by != "" && matchesCredit(artist, []credit{{Name: by}}) {
		artist = by
	}
	if artist == "" || matchesCredit(artist, []credit{{Name: p.choice.Artist}}) {
		return "", "", errTrackUnclear
	}
	corrected := "Включи трек «" + title + "» от " + artist
	if offer {
		return corrected, "", nil
	}
	return corrected, p.choice.Key, nil
}

// The SDK reader records only when a recognized rejection was heard.
func (a *app) agentRejectionEvent(_ string, raw json.RawMessage) {
	var in struct{ Text string }
	if json.Unmarshal(raw, &in) != nil || !rejection(in.Text) {
		return
	}
	a.heardMu.Lock()
	a.rejectionAt = time.Now()
	a.heardMu.Unlock()
}

// Consume dialog events under the player lock. The SDK reader may be
// handling replies to RPCs issued with that lock held.
func (a *app) checkRejection() {
	p := a.voice.play
	if p == nil || p.rejected || p.track == "" {
		return
	}
	a.heardMu.Lock()
	text, at := a.heardText, a.heardAt
	if a.agentEnabled {
		at = a.rejectionAt
	}
	a.heardMu.Unlock()
	if !at.After(p.checked) || at.Before(p.started) || at.Sub(p.started) > 45*time.Second {
		return
	}
	p.checked = at
	if a.agentEnabled || rejection(text) {
		a.rejectPlay(at)
	}
}
func rejection(text string) bool {
	if len(text) > 100 {
		return false
	}
	switch dialogKey(text) {
	case "нет не это", "нет не то", "нет не этот трек", "нет не эта песня":
		return true
	}
	return false
}
func (a *app) rejectPlay(at time.Time) {
	p := a.voice.play
	if p != nil && !p.rejected && p.track != "" && at.Sub(p.started) <= 2*time.Minute {
		p.rejected = true
		a.vote(p.choice, -4, at)
	}
}
func (a *app) rejectedChoice(source, uri string) bool {
	if len(a.voice.Entries) == 0 || uri == "" {
		return false
	}
	key, _, artist := voiceKey(source)
	if artist != "" || key == "" {
		return false
	}
	for _, v := range a.voice.Entries {
		if v.Key == key && v.URI == uri && v.weight(time.Now()) <= -3 {
			return true
		}
	}
	return false
}
