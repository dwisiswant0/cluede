package store

import (
	"strings"

	"github.com/ncruces/go-sqlite3" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

// SQLite checks its interrupt every 1 000 VM ops, so a single call to a
// built-in that does quadratic work in its arguments runs to the end however
// long that takes, ignoring the deadline and holding the connection: trim()
// with a 40 000-character set took seconds, and instr() on a 400 KB value
// took more. sessions_query keeps these functions, because instr() is the
// exact-substring route the agent is pointed to, but the agent connection
// replaces them with linear-time versions that behave the same on the same
// inputs: the same NULL rules, the same byte or character positions, and the
// same text result type.

const (
	utf8ContMask = 0xC0
	utf8Cont     = 0x80
	// maxTrimUnit is the longest character of a trim set that is matched. A
	// UTF-8 character has at most four bytes; SQLite also treats a lead byte
	// followed by any number of continuation bytes as one unit, which valid
	// text can't contain, and those longer units never match here.
	maxTrimUnit = 4
	trimArgs    = 2
)

// registerLinearFuncs replaces instr, trim, ltrim, rtrim and replace.
func registerLinearFuncs(conn *sqlite3.Conn) error {
	const flags = sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS

	funcs := []struct {
		name string
		args int
		fn   sqlite3.ScalarFunction
	}{
		{"instr", 2, instrFunc},
		{"replace", 3, replaceFunc},
		{"trim", 1, trimFunc(true, true)}, {"trim", trimArgs, trimFunc(true, true)},
		{"ltrim", 1, trimFunc(true, false)}, {"ltrim", trimArgs, trimFunc(true, false)},
		{"rtrim", 1, trimFunc(false, true)}, {"rtrim", trimArgs, trimFunc(false, true)},
	}

	for _, fun := range funcs {
		err := conn.CreateFunction(fun.name, fun.args, flags, fun.fn)
		if err != nil {
			return wrap("create "+fun.name, err)
		}
	}

	return nil
}

func isContinuation(char byte) bool { return char&utf8ContMask == utf8Cont }

// instrFunc is instr(haystack, needle): 1-based, in characters when either
// argument is text and in bytes when both are blobs; 0 when absent, 1 for an
// empty needle, NULL for a NULL argument.
func instrFunc(ctx sqlite3.Context, args ...sqlite3.Value) {
	hayType, needleType := args[0].Type(), args[1].Type()
	if hayType == sqlite3.NULL || needleType == sqlite3.NULL {
		ctx.ResultNull()

		return
	}

	if hayType == sqlite3.BLOB && needleType == sqlite3.BLOB {
		ctx.ResultInt(position(args[0].Text(), args[1].Text(), false))

		return
	}

	ctx.ResultInt(position(args[0].Text(), args[1].Text(), true))
}

// position is the 1-based place of needle in hay, or 0. With text set, only
// character starts count as places, and the place is a character count.
func position(hay, needle string, text bool) int {
	if needle == "" {
		return 1
	}

	from := 0

	for {
		idx := strings.Index(hay[from:], needle)
		if idx < 0 {
			return 0
		}

		found := from + idx
		if !text {
			return found + 1
		}

		if found == 0 || !isContinuation(hay[found]) {
			return characters(hay[:found]) + 1
		}

		from = found + 1
	}
}

// characters counts the characters in str the way SQLite steps through
// text: a byte starts a new one unless it continues the one before it.
func characters(str string) int {
	count := 0

	for idx := range len(str) {
		if idx == 0 || !isContinuation(str[idx]) {
			count++
		}
	}

	return count
}

// trimFunc is trim, ltrim and rtrim. The one-argument form trims spaces; the
// two-argument form trims any of the characters of its second argument. The
// result is text, and NULL if either argument is NULL.
func trimFunc(left, right bool) sqlite3.ScalarFunction {
	return func(ctx sqlite3.Context, args ...sqlite3.Value) {
		if args[0].Type() == sqlite3.NULL {
			ctx.ResultNull()

			return
		}

		set := " "

		if len(args) == trimArgs {
			if args[1].Type() == sqlite3.NULL {
				ctx.ResultNull()

				return
			}

			set = args[1].Text()
		}

		ctx.ResultText(trimSet(args[0].Text(), set, left, right))
	}
}

// trimSet removes the characters of set from the start and, or, end of str.
// SQLite reads the set as a C string, so it ends at the first NUL.
func trimSet(str, set string, left, right bool) string {
	set, _, _ = strings.Cut(set, "\x00")

	members, widths := trimMembers(set)
	if len(members) == 0 {
		return str
	}

	if left {
		for len(str) > 0 {
			width := matchWidth(members, widths, str, false)
			if width == 0 {
				break
			}

			str = str[width:]
		}
	}

	if right {
		for len(str) > 0 {
			width := matchWidth(members, widths, str, true)
			if width == 0 {
				break
			}

			str = str[:len(str)-width]
		}
	}

	return str
}

// trimMembers splits set into characters, as SQLite does: a byte, and the
// continuation bytes that follow it. It returns each distinct character with
// its position in the set, and the distinct widths in increasing order.
func trimMembers(set string) (map[string]int, []int) {
	members := map[string]int{}

	var present [maxTrimUnit + 1]bool

	for idx, count := 0, 0; idx < len(set); count++ {
		end := idx + 1
		if set[idx] >= utf8ContMask {
			for end < len(set) && isContinuation(set[end]) {
				end++
			}
		}

		if end-idx <= maxTrimUnit {
			_, seen := members[set[idx:end]]
			if !seen {
				members[set[idx:end]] = count
			}

			present[end-idx] = true
		}

		idx = end
	}

	var widths []int

	for width, found := range present {
		if found {
			widths = append(widths, width)
		}
	}

	return members, widths
}

// matchWidth returns the width of the first member of the set, in set order,
// that str starts with, or ends with when atEnd; 0 if none does.
func matchWidth(members map[string]int, widths []int, str string, atEnd bool) int {
	best, bestWidth := -1, 0

	for _, width := range widths {
		if width > len(str) {
			break
		}

		cand := str[:width]
		if atEnd {
			cand = str[len(str)-width:]
		}

		order, found := members[cand]
		if found && (best < 0 || order < best) {
			best, bestWidth = order, width
		}
	}

	return bestWidth
}

// replaceFunc is replace(str, pattern, replacement): every non-overlapping
// occurrence, left to right. An empty pattern leaves str unchanged, and so
// does a pattern that starts with a NUL byte, which SQLite reads as empty.
func replaceFunc(ctx sqlite3.Context, args ...sqlite3.Value) {
	if args[0].Type() == sqlite3.NULL || args[1].Type() == sqlite3.NULL {
		ctx.ResultNull()

		return
	}

	str, pattern := args[0].Text(), args[1].Text()
	if pattern == "" || pattern[0] == 0 {
		ctx.ResultText(str)

		return
	}

	if args[2].Type() == sqlite3.NULL {
		ctx.ResultNull()

		return
	}

	repl := args[2].Text()

	// The result is sized before it is built, so a replace that would exceed
	// the length limit fails like SQLite's does instead of allocating it.
	size := len(str) + strings.Count(str, pattern)*(len(repl)-len(pattern))
	if size > limitLength {
		ctx.ResultError(sqlite3.TOOBIG)

		return
	}

	ctx.ResultText(strings.ReplaceAll(str, pattern, repl))
}
