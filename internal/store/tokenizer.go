package store

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"          //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
	"github.com/ncruces/go-sqlite3/ext/fts5" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

// tokenizerName is the FTS5 tokenizer's registered name. It appears in the
// schema, so changing the rules requires bumping [Version].
const tokenizerName = "cluede"

// registerFTS5 loads FTS5 into c and registers the cluede tokenizer. FTS5 and
// its tokenizers are per connection, so every connection, read-write and
// read-only, must call this before it touches an fts5 table. A tokenizer
// registered on a connection also serves the schemas ATTACHed to it.
func registerFTS5(c *sqlite3.Conn) error {
	err := fts5.RegisterCustom(c, func(api *fts5.API) error {
		return api.CreateTokenizer(tokenizerName, func([]string) (fts5.Tokenizer, error) {
			return tokenizer{}, nil
		})
	})

	return wrap("register fts5", err)
}

// tokenizer emits runs of Unicode letters, digits and combining marks,
// lower-cased and split at camelCase and acronym boundaries. Offsets are byte
// offsets into the original text, so snippet() and highlight() work.
type tokenizer struct{}

func (tokenizer) Tokenize(_ fts5.TokenizeFlag, text, _ string, emit fts5.TokenCallback) error {
	start := -1 // byte offset where the current token starts, or -1

	var prev rune

	flush := func(end int) error {
		if start < 0 {
			return nil
		}

		err := emit(0, strings.ToLower(text[start:end]), start, end)
		start = -1

		return err
	}

	for pos, char := range text {
		word := isWordRune(char)

		// A token ends at a non-word rune, and inside a word where the case
		// pattern says a new word begins.
		if !word || start >= 0 && splitBefore(prev, char, text[pos+utf8.RuneLen(char):]) {
			err := flush(pos)
			if err != nil {
				return err
			}
		}

		if !word {
			continue
		}

		if start < 0 {
			start = pos
		}

		prev = char
	}

	return flush(len(text))
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || unicode.IsMark(r)
}

// splitBefore reports whether a token boundary falls between prev and r; rest
// is the text after r. Boundaries are lower|digit followed by Upper (fooBar,
// sha256Sum) and the last Upper of an acronym followed by lower (HTTPServer
// splits into HTTP and Server). A lone trailing "s" after an acronym is a
// plural, not the start of a word, so IDs, URLs and APIs stay whole. Letters
// and digits never split from each other, so sha256 stays whole.
func splitBefore(prev, r rune, rest string) bool {
	if !unicode.IsUpper(r) {
		return false
	}

	if unicode.IsLower(prev) || unicode.IsDigit(prev) {
		return true
	}

	if !unicode.IsUpper(prev) {
		return false
	}

	next, size := utf8.DecodeRuneInString(rest)
	if !unicode.IsLower(next) {
		return false
	}

	if next == 's' {
		after, _ := utf8.DecodeRuneInString(rest[size:])
		if !unicode.IsLower(after) {
			return false
		}
	}

	return true
}
