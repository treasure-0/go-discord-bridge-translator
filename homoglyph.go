package main

import (
	"strings"
	"unicode"
)

// Words typed with a mix of Latin and Cyrillic look-alike letters ("hellо" with a
// Cyrillic о, "xyйня" with Latin x and y) confuse translators. Before
// translating, such a word is rewritten in one script when that is unambiguous.
// Only the text sent to the translator changes, never the original message.

var latToCyr = map[rune]rune{
	'a': 'а', 'c': 'с', 'e': 'е', 'o': 'о', 'p': 'р', 'x': 'х', 'y': 'у', 'k': 'к',
	'A': 'А', 'B': 'В', 'C': 'С', 'E': 'Е', 'H': 'Н', 'K': 'К', 'M': 'М', 'O': 'О',
	'P': 'Р', 'T': 'Т', 'X': 'Х', 'Y': 'У',
}

var cyrToLat = func() map[rune]rune {
	m := make(map[rune]rune, len(latToCyr))
	for l, c := range latToCyr {
		m[c] = l
	}
	return m
}()

// fixHomoglyphs normalizes mixed-script words outside protected Discord syntax
// (mentions, emoji, links, code).
func fixHomoglyphs(s string) string {
	locs := protectedRe.FindAllStringIndex(s, -1)
	if len(locs) == 0 {
		return fixHomoglyphWords(s)
	}
	var b strings.Builder
	last := 0
	for _, loc := range locs {
		b.WriteString(fixHomoglyphWords(s[last:loc[0]]))
		b.WriteString(s[loc[0]:loc[1]])
		last = loc[1]
	}
	b.WriteString(fixHomoglyphWords(s[last:]))
	return b.String()
}

func fixHomoglyphWords(s string) string {
	rs := []rune(s)
	for i := 0; i < len(rs); {
		if !unicode.IsLetter(rs[i]) {
			i++
			continue
		}
		// Invisible format characters (zero-width space/joiner, soft hyphen) inside
		// a word don't split it, otherwise "hell\u200bо" would escape the fix.
		j := i
		for j < len(rs) && (unicode.IsLetter(rs[j]) || unicode.Is(unicode.Cf, rs[j])) {
			j++
		}
		fixWord(rs[i:j])
		i = j
	}
	return string(rs)
}

// fixWord rewrites w in place. A word is converted to a script only if every
// letter of the other script has a look-alike there; if both directions work,
// the majority script wins (a tie is left alone).
func fixWord(w []rune) {
	lat, cyr := 0, 0
	toCyr, toLat := true, true
	for _, r := range w {
		switch {
		case unicode.Is(unicode.Latin, r):
			lat++
			if _, ok := latToCyr[r]; !ok {
				toCyr = false
			}
		case unicode.Is(unicode.Cyrillic, r):
			cyr++
			if _, ok := cyrToLat[r]; !ok {
				toLat = false
			}
		case unicode.Is(unicode.Cf, r):
			// invisible, belongs to neither script
		default:
			return // other scripts: leave the word alone
		}
	}
	if lat == 0 || cyr == 0 {
		return
	}
	if toCyr && toLat {
		switch {
		case cyr > lat:
			toLat = false
		case lat > cyr:
			toCyr = false
		default:
			return
		}
	}
	var m map[rune]rune
	switch {
	case toCyr:
		m = latToCyr
	case toLat:
		m = cyrToLat
	default:
		return
	}
	for i, r := range w {
		if c, ok := m[r]; ok {
			w[i] = c
		}
	}
}
