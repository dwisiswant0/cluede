package store

import (
	"math"
	"strings"
)

// Claude Code limits an MCP tool result to 25 000 tokens and about 50 000
// characters, and may count characters as UTF-16 code units. Every cap in
// this package is therefore measured by [tally]: UTF-16 units for the
// character cap, and a conservative token estimate for the token ceiling.
const (
	// MaxResponseTokens is the estimated-token ceiling of a rendered
	// response, under Claude Code's 25 000.
	MaxResponseTokens = 22_000

	// asciiPerToken is the ASCII bytes assumed per token. English text
	// averages about four; code and base64 run lower.
	asciiPerToken = 3
	// supplementaryUnits is the UTF-16 length of a character above U+FFFF.
	supplementaryUnits = 2
	maxBMP             = 0xFFFF
	asciiLimit         = 0x80
)

// tally measures text against the response caps. The zero value is empty and
// tallies add, so a response is measured as it is built.
type tally struct {
	units int // UTF-16 code units
	ascii int // ASCII bytes
	wide  int // non-ASCII characters
}

// addRune counts one character.
func (t *tally) addRune(char rune) {
	switch {
	case char < asciiLimit:
		t.ascii++
		t.units++
	case char > maxBMP:
		t.wide++
		t.units += supplementaryUnits
	default:
		t.wide++
		t.units++
	}
}

// add counts every character of str. An invalid byte counts as one
// character, which can only overcount.
func (t *tally) add(str string) {
	for _, char := range str {
		t.addRune(char)
	}
}

// plus returns the sum of two tallies.
func (t *tally) plus(other tally) tally {
	return tally{units: t.units + other.units, ascii: t.ascii + other.ascii, wide: t.wide + other.wide}
}

// tokens is the estimate: one token per [asciiPerToken] ASCII bytes and one
// per non-ASCII character.
func (t *tally) tokens() int { return t.ascii/asciiPerToken + t.wide }

// measure returns the tally of str.
func measure(str string) tally {
	var tal tally

	tal.add(str)

	return tal
}

// units is the UTF-16 length of str.
func units(str string) int { return measure(str).units }

// caps is a ceiling on both measures of a tally.
type caps struct{ units, tokens int }

// unlimitedTokens is the token ceiling of a cap that only bounds characters.
const unlimitedTokens = math.MaxInt

func (c caps) allows(t tally) bool { return t.units <= c.units && t.tokens() <= c.tokens }

// prefix returns the longest prefix of str that, added to used, stays within
// c. It never splits a character.
func prefix(str string, used tally, limit caps) string {
	for idx, char := range str {
		used.addRune(char)

		if !limit.allows(used) {
			return str[:idx]
		}
	}

	return str
}

// clean makes str valid UTF-8 and cuts it to at most limit UTF-16 units.
func clean(str string, limit int) string {
	return truncate(strings.ToValidUTF8(str, "�"), limit)
}

// truncate cuts str to at most limit UTF-16 units.
func truncate(str string, limit int) string {
	if limit <= 0 {
		return ""
	}

	// A character takes at least as many bytes as it has units, so a string
	// of at most limit bytes can't exceed the limit.
	if len(str) <= limit {
		return str
	}

	var empty tally

	return prefix(str, empty, caps{units: limit, tokens: unlimitedTokens})
}
