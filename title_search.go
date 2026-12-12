package main

import (
	"slices"
	"strings"
)

// A query is normalized once; library keys already have punctuation and case
// folded. No fuzzy index to maintain after a like, unlike or account change.
type titleSearch struct {
	joined  string
	letters []rune
	digits  []string
}

func searchTitle(key string) titleSearch {
	joined := strings.ReplaceAll(key, " ", "")
	return titleSearch{joined, []rune(joined), numericParts(key)}
}

// Match consecutive whole words even if the recognizer misplaced spaces.
// A short fragment or a different number must not become a different song.
func (q titleSearch) score(key string) float64 {
	if key == "" || q.joined == "" {
		return 0
	}
	// Work on the existing key: a corpus scan must not allocate a new
	// compacted string for every song.
	size := len(key) - strings.Count(key, " ")
	if size >= len(q.joined) && containsWords(key, q.joined) {
		if size == len(q.joined) {
			return 1
		}
		if len(q.letters) >= 4 {
			return .65 + .20*float64(len(q.joined))/float64(size)
		}
	}
	if len(q.letters) >= 6 && size <= len(q.joined)+4 && len(q.joined) <= size+4 && oneEdit(q.letters, key) && slices.Equal(q.digits, numericParts(key)) {
		return .9
	}
	return 0
}

// Compare whole words, not substrings within another word.
func containsWords(key, joined string) bool {
	for len(key) >= len(joined) {
		rest := joined
		for word := range strings.SplitSeq(key, " ") {
			var ok bool
			rest, ok = strings.CutPrefix(rest, word)
			if !ok {
				break
			}
			if rest == "" {
				return true
			}
		}
		_, key, _ = strings.Cut(key, " ")
	}
	return false
}

// A combined query may name a known artist at either edge. The caller still
// verifies the actual credits; never discard an arbitrary word as an artist.
func (l *songLibrary) splitArtist(key string) (by, title string) {
	for i, ch := range key {
		if ch != ' ' {
			continue
		}
		left, right := key[:i], key[i+1:]
		if ar, ok := l.artists[left]; ok && !ar.ambiguous && len(left) > len(by) {
			by, title = left, right
		}
		if ar, ok := l.artists[right]; ok && !ar.ambiguous && len(right) > len(by) {
			by, title = right, left
		}
	}
	return by, title
}

// One insertion, deletion, substitution or transposition, without a distance matrix.
func oneEdit(x []rune, key string) bool {
	var buf [64]rune
	y := buf[:0]
	for _, r := range key {
		if r != ' ' {
			y = append(y, r)
		}
	}
	if len(x) > len(y) {
		x, y = y, x
	}
	if len(y)-len(x) > 1 {
		return false
	}
	for len(x) > 0 && x[0] == y[0] {
		x, y = x[1:], y[1:]
	}
	if len(y) > len(x) {
		return slices.Equal(x, y[1:])
	}
	if len(x) == 0 {
		return false
	}
	return slices.Equal(x[1:], y[1:]) || len(x) >= 2 && x[0] == y[1] && x[1] == y[0] && slices.Equal(x[2:], y[2:])
}
