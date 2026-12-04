package store_test

import (
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Han script, for the character-versus-byte cases of the SQL functions.
const (
	hanWord = "日本語" //nolint:gosmopolitan // CJK input is the case under test
	hanOne  = "日"   //nolint:gosmopolitan // CJK input is the case under test
)

// funcExprs are SQL expressions over the five functions the agent connection
// replaces. Each must evaluate, type and value, exactly as SQLite's own.
func funcExprs() []string {
	return []string{
		// instr: characters for text, bytes for two blobs, NULL, empty needle.
		`instr('hello', 'l')`, `instr('hello', 'xyz')`, `instr('hello', '')`, `instr('', '')`, `instr('', 'a')`,
		`instr(NULL, 'a')`, `instr('a', NULL)`, `instr(NULL, NULL)`, `instr('héllo wörld', 'ö')`,
		"instr('" + hanWord + "テキスト', 'テ')", `instr('abc', 'abcd')`, `instr('aaa', 'aa')`, `instr('abcabc', 'c')`,
		`instr(x'0102030405', x'0304')`, `instr(x'c3a9', x'a9')`, `instr('é', x'a9')`, `instr(x'616263', 'b')`,
		`instr(12345, 34)`, `instr(1.5, '.')`, `instr('a' || char(0) || 'b', 'b')`, `instr('é' || 'x', 'x')`,
		`instr('a😀b', 'b')`, `instr(x'', x'')`, `instr(x'', x'00')`, `instr('😀', '😀')`,
		// trim, ltrim, rtrim: one and two arguments, sets of characters.
		`trim('  x  ')`, `ltrim('  x  ')`, `rtrim('  x  ')`, `trim(NULL)`, `trim(char(9) || 'a')`, `trim('')`,
		`trim('xxhixx', 'x')`, `ltrim('xxhixx', 'x')`, `rtrim('xxhixx', 'x')`, `trim('xyhiyx', 'xy')`,
		`trim('éahié', 'é')`, "trim('" + hanWord + hanOne + "', '" + hanOne + "')",
		`trim('abc', '')`, `trim('abc', NULL)`, `trim(NULL, 'a')`,
		`trim('aaa', 'a')`, `trim(x'202061', ' ')`, `trim(12321, 1)`, `trim('abab', 'ba')`, `trim('😀x😀', '😀')`,
		`trim('éaé', 'aé')`, `trim('a' || char(0) || 'a', 'a')`, `trim('abc', 'a' || char(0) || 'b')`,
		`ltrim('abc', char(0) || 'a')`, `trim('aXbXa', 'aX')`, `rtrim('abc😀😀', '😀')`, `ltrim('😀😀abc', '😀a')`,
		`trim(CAST(x'61ff61' AS TEXT), 'a')`, `trim(CAST(x'c3a9c3a9' AS TEXT), CAST(x'c3a9' AS TEXT))`,
		`trim(CAST(x'e9e9' AS TEXT), CAST(x'e9' AS TEXT))`, `typeof(trim(x'6162', 'a'))`,
		// replace: every non-overlapping occurrence, NULLs, empty pattern.
		`replace('hello', 'l', 'L')`, `replace('hello', '', 'x')`, `replace('hello', 'l', '')`, `replace(NULL, 'a', 'b')`,
		`replace('a', NULL, 'b')`, `replace('a', 'a', NULL)`, `replace('hello', 'x', NULL)`, `replace('hello', '', NULL)`,
		`replace('aaa', 'aa', 'b')`, `replace('abab', 'ab', 'ba')`, `replace('héllo', 'é', 'e')`,
		`replace(x'616263', 'b', 'X')`, `replace(12345, 3, 'x')`, `replace('a' || char(0) || 'b', char(0), 'x')`,
		`replace('aXbX', 'X', '')`, "replace('" + hanOne + "x" + hanOne + "', '" + hanOne + "', 'y')",
		`replace('', 'a', 'b')`, `replace('abc', 'abc', 'abcd')`,
		`replace('aaaa', 'a', 'aa')`, `typeof(replace(x'6162', 'a', 'b'))`, `replace('x', 'x', x'4142')`,
	}
}

// TestLinearFunctionsMatchSQLite compares the agent connection's functions
// with SQLite's own, evaluated on the writer connection that doesn't override
// them.
func TestLinearFunctionsMatchSQLite(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "f.db")
	rdr := openReader(t, path, "", projectP)

	for _, expr := range funcExprs() {
		sql := `SELECT typeof(` + expr + `) || ':' || hex(` + expr + `)`
		want := first(t, wtr, sql)

		res := query(t, rdr, sql)
		if got := res.Rows[0][0].Text; got != want {
			t.Errorf("%s = %q, SQLite gives %q", expr, got, want)
		}
	}
}

func TestReplaceRespectsTheLengthLimit(t *testing.T) {
	t.Parallel()

	wtr, path := openWriter(t, "f.db")
	_ = wtr

	_, err := openReader(t, path, "", projectP).Query(bg(),
		`SELECT length(replace(hex(zeroblob(400000)), '0', '0000'))`)
	if err == nil || !strings.Contains(err.Error(), "too big") {
		t.Errorf("err = %v, want a too-big error", err)
	}
}

// slowFixture stores the inputs the reviewer used to make single built-in
// calls run for seconds: a 400 KB haystack and a 40 000-character trim set.
func slowFixture(t *testing.T) *store.Reader {
	t.Helper()

	wtr, path := openWriter(t, "slow.db")

	seed(t, wtr, sess(sessionS, projectP),
		ev(sessionS, "hay", kindReply, strings.Repeat("a", 400_000), 1),
		ev(sessionS, "needle", kindReply, strings.Repeat("a", 100_000)+"b", 2),
		ev(sessionS, "set", kindReply, strings.Repeat("b", 40_000)+"a", 3))

	return openReader(t, path, "", projectP)
}

func eventText(uuid string) string { return `(SELECT text FROM events WHERE uuid = '` + uuid + `')` }

// TestSingleCallBuiltinsFinishFast: the interrupt can't stop a single
// function call, so the calls themselves must be linear.
func TestSingleCallBuiltinsFinishFast(t *testing.T) {
	t.Parallel()

	rdr := slowFixture(t)

	hay, needle, set := eventText("hay"), eventText("needle"), eventText("set")

	cases := map[string]string{
		"trim with a 40k-char set": `SELECT length(trim(` + hay + `, ` + set + `))`,
		"ltrim":                    `SELECT length(ltrim(` + hay + `, ` + set + `))`,
		"rtrim":                    `SELECT length(rtrim(` + hay + `, ` + set + `))`,
		"ten instr on 400 KB": `SELECT ` + strings.TrimSuffix(strings.Repeat(`instr(`+hay+`, `+needle+`) + `, 10), " + ") +
			` + 0`,
		"replace": `SELECT length(replace(` + hay + `, 'a', 'b'))`,
	}

	for name, sql := range cases {
		start := time.Now()

		res, err := rdr.Query(bg(), sql)
		if err != nil {
			t.Errorf("%s: %v", name, err)

			continue
		}

		if took := time.Since(start); took > time.Second {
			t.Errorf("%s: took %v", name, took)
		}

		if len(res.Rows) != 1 {
			t.Errorf("%s: rows = %d", name, len(res.Rows))
		}
	}
}
