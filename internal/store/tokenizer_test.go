package store_test

import (
	"slices"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func tok(text string, start, end int) store.Token {
	var token store.Token

	token.Text, token.Start, token.End = text, start, end

	return token
}

func TestTokenizer(t *testing.T) {
	t.Parallel()

	cases := map[string][]store.Token{
		"HTTPServer": {tok("http", 0, 4), tok("server", 4, 10)},
		textConfig:   {tok("new", 0, 3), tok("detector", 3, 11), tok("config", 11, 17)},
		textSha:      {tok(textSha, 0, 6)},
		"sha256Sum":  {tok(textSha, 0, 6), tok("sum", 6, 9)},
		"foo_bar.baz/qux-1:2": {
			tok("foo", 0, 3), tok("bar", 4, 7), tok("baz", 8, 11), tok("qux", 12, 15), tok("1", 16, 17), tok("2", 18, 19),
		},
		textPkgFunc:    {tok("pkg", 0, 3), tok("func", 4, 8)},
		"parseXMLFile": {tok("parse", 0, 5), tok("xml", 5, 8), tok("file", 8, 12)},
		// A trailing plural s stays attached to its acronym.
		"IDs":               {tok("ids", 0, 3)},
		"URLs":              {tok("urls", 0, 4)},
		"APIs":              {tok("apis", 0, 4)},
		"the APIs and IDs.": {tok("the", 0, 3), tok("apis", 4, 8), tok("and", 9, 12), tok("ids", 13, 16)},
		"UserIDs":           {tok("user", 0, 4), tok("ids", 4, 7)},
		"IDsFoo":            {tok("ids", 0, 3), tok("foo", 3, 6)},
		"HTTPServers":       {tok("http", 0, 4), tok("servers", 4, 11)},
		"HTTPSServer":       {tok("https", 0, 5), tok("server", 5, 11)},
		// Offsets are bytes; tokens are lower-cased runes.
		"héllo ÜberCafé": {tok("héllo", 0, 6), tok("über", 7, 12), tok("café", 12, 17)},
		"日本語":            {tok("日本語", 0, 9)}, //nolint:gosmopolitan // CJK input is the case under test
		"a\xffb":         {tok("a", 0, 1), tok("b", 2, 3)},
		"":               nil,
	}

	for input, want := range cases {
		got, err := store.Tokenize(input)
		if err != nil {
			t.Fatal(err)
		}

		if !slices.Equal(got, want) {
			t.Errorf("tokenize(%q) = %v, want %v", input, got, want)
		}

		for _, token := range got {
			if !strings.EqualFold(input[token.Start:token.End], token.Text) {
				t.Errorf("tokenize(%q): offsets [%d:%d] = %q, token %q", input, token.Start, token.End,
					input[token.Start:token.End], token.Text)
			}
		}
	}
}

// TestFTSOnReadOnlyConnection checks the tokenizer through SQL on a read-only
// connection, including snippet offsets.
func TestFTSOnReadOnlyConnection(t *testing.T) {
	t.Parallel()

	const text = "call NewDetectorConfig with HTTPServer, then pkg.Func at internal/store/db.go; hash sha256; the IDs"

	wtr, path := openWriter(t, "a.db")
	seed(t, wtr, sess("s1", projectP), ev("s1", uuidU1, kindReply, text, 1))

	rdr := openReader(t, path, "", projectP)

	// Each case names the text that the snippet must mark.
	cases := []struct{ name, match, marked string }{
		{"sub-word", `detector`, "Detector"},
		{"bareword", `NewDetectorConfig`, textConfig},
		{"acronym", `http`, "HTTP"},
		{"quoted dotted", `"pkg.Func"`, textPkgFunc},
		{"quoted path", `"internal/store/db.go"`, "internal/store/db.go"},
		{"letter-digit whole", `sha256`, textSha},
		{"plural acronym", `ids`, "IDs"},
	}

	for _, tcase := range cases {
		want := strings.Replace(text, tcase.marked, "["+tcase.marked+"]", 1)

		res := search(t, rdr, inProject(tcase.match, store.AllProjects))
		if len(res.Hits) != 1 || res.Hits[0].Snippet != want {
			t.Errorf("%s: got %+v, want snippet %q", tcase.name, res.Hits, want)
		}
	}

	for _, partial := range []string{"sha", "id"} {
		res := search(t, rdr, inProject(partial, store.AllProjects))
		if len(res.Hits) != 0 {
			t.Errorf("%q must not match a longer token, got %+v", partial, res.Hits)
		}
	}
}
