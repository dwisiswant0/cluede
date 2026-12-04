package redact

import (
	"strings"
)

// substitutionPlaceholder stands in for a command substitution when the
// rest of its word is analyzed.
const substitutionPlaceholder = "$_"

// dollarParen opens a command substitution.
const dollarParen = "$("

// escapeMark precedes a $ or backtick that is literal text. It is a byte that
// is not valid UTF-8, and analyzeCommand removes it from its input, so no
// byte of the input can be taken for it, the way a backslash could.
const escapeMark byte = 0xff

// liveMark precedes a $ or backtick that the shell that read a word had
// already left live: it expands whatever quotes surround it in the script
// that the word holds, as in bash -c "echo '$t'". Like escapeMark it is not
// valid UTF-8, and analyzeCommand removes it from its input.
const liveMark byte = 0xfe

// markedDollar and markedBacktick are the literal $ and backtick.
const (
	markedDollar   = "\xff$"
	markedBacktick = "\xff`"
)

// startsSubstitution reports whether text begins with $(, a backtick, or a
// process substitution, <( or >(.
func startsSubstitution(text string) bool {
	return text != "" && (text[0] == '`' || strings.HasPrefix(text, dollarParen) ||
		strings.HasPrefix(text, "<(") || strings.HasPrefix(text, ">("))
}

// substitution is a command that a word holds. A captured one, $(...) or
// backticks, hands its output to the word. A process substitution, <(...),
// hands a file name and the command prints to whoever reads it.
type substitution struct {
	body     string
	captured bool
}

// substitutionEnd returns the index of the last byte of the command
// substitution that starts at cmd[pos]: $(...), `...`, <(...) or >(...). An
// unterminated one runs to the end of cmd. The body of a here-document inside
// $(...) is text, so its quotes and parentheses do not count.
func substitutionEnd(cmd string, pos int) int {
	if cmd[pos] == '`' {
		return backtickEnd(cmd, pos)
	}

	depth := 0

	var pending []pendingHeredoc

	for end := pos + 1; end < len(cmd); end++ {
		switch cmd[end] {
		case '\\', '\'', '"':
			end = quoteOrEscapeEnd(cmd, end)
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return end
			}
		case '<':
			if startsHeredoc(cmd, end) {
				pending = append(pending, heredocAt(cmd, end))
			}
		case '\n':
			end = skipHeredocBodies(cmd, end, pending)
			pending = nil
		}
	}

	return len(cmd) - 1
}

// quoteOrEscapeEnd returns the index of the last byte of the backslash
// escape or the quoted string that starts at cmd[pos].
func quoteOrEscapeEnd(cmd string, pos int) int {
	if cmd[pos] == '\\' {
		return pos + 1
	}

	return quoteEnd(cmd, pos)
}

// heredocAt returns the here-document that the << at cmd[pos] opens.
func heredocAt(cmd string, pos int) pendingHeredoc {
	rest := cmd[pos+len("<<"):]

	stripTabs := strings.HasPrefix(rest, "-")
	if stripTabs {
		rest = rest[1:]
	}

	delimiter, quoted := heredocDelimiter(strings.TrimLeft(rest, " \t"))

	return pendingHeredoc{delimiter: delimiter, stripTabs: stripTabs, expands: !quoted, owner: 0}
}

// skipHeredocBodies returns the index of the last byte of the bodies of the
// pending here-documents that start after the newline at cmd[pos], or pos
// when there are none.
func skipHeredocBodies(cmd string, pos int, pending []pendingHeredoc) int {
	for _, doc := range pending {
		_, pos = heredocBody(cmd, pos, doc.delimiter, doc.stripTabs)
	}

	return pos
}

// backtickEnd returns the index of the backtick that closes the one at
// cmd[pos], or the last byte when it is not closed.
func backtickEnd(cmd string, pos int) int {
	for end := pos + 1; end < len(cmd); end++ {
		switch cmd[end] {
		case '\\':
			end++
		case '`':
			return end
		}
	}

	return len(cmd) - 1
}

// quoteEnd returns the index of the quote that closes the one at cmd[pos],
// or the last byte when it is not closed.
func quoteEnd(cmd string, pos int) int {
	for end := pos + 1; end < len(cmd); end++ {
		switch {
		case cmd[end] == '\\' && cmd[pos] == '"':
			end++
		case cmd[end] == cmd[pos]:
			return end
		}
	}

	return len(cmd) - 1
}

// splitSubstitutions returns word with each substitution replaced by a
// placeholder, and the commands inside them.
func splitSubstitutions(word string) (string, []substitution) {
	var (
		subs []substitution
		rest strings.Builder
	)

	for pos := 0; pos < len(word); pos++ {
		if word[pos] == escapeMark && pos+1 < len(word) { // an escaped $ or ` is literal
			rest.WriteString(word[pos : pos+2])

			pos++

			continue
		}

		if !startsSubstitution(word[pos:]) {
			rest.WriteByte(word[pos])

			continue
		}

		start, closer := pos+1, byte('`')
		if word[pos] != '`' {
			start, closer = pos+len(dollarParen), ')'
		}

		end := substitutionEnd(word, pos)
		stop := end + 1 // the end of the body, unless a closer ends it sooner

		if end > pos && word[end] == closer {
			stop = end
		}

		subs = append(subs, substitution{body: word[min(start, stop):stop], captured: word[pos] == '`' || word[pos] == '$'})

		rest.WriteString(substitutionPlaceholder)

		pos = end
	}

	return rest.String(), subs
}

// unescapeExpansions removes the escape marks before $ and `. A word keeps
// them while the shell that reads it treats the expansion as text, and loses
// them for the shell that it is passed to, as in bash -c "echo \$t".
func unescapeExpansions(text string) string {
	return strings.ReplaceAll(strings.ReplaceAll(text, markedDollar, "$"), markedBacktick, "`")
}

// escapeExpansions marks $ and `, which start an expansion, as literal,
// except where liveMark made them live.
func escapeExpansions(text string) string {
	var out strings.Builder

	for pos := 0; pos < len(text); pos++ {
		switch char := text[pos]; {
		case char == liveMark && pos+1 < len(text) && (text[pos+1] == '$' || text[pos+1] == '`'):
			pos++

			out.WriteByte(text[pos]) // stays live
		case char == '$' || char == '`':
			out.WriteByte(escapeMark)
			out.WriteByte(char)
		case char != liveMark:
			out.WriteByte(char)
		}
	}

	return out.String()
}

// liveExpansions marks the $ and backtick of text, the script that a word
// holds, that were live in the shell that read the word: the ones that no
// quote or backslash escaped (see escapeMark).
func liveExpansions(text string) string {
	if !strings.ContainsAny(text, "$`") {
		return text
	}

	var out strings.Builder

	for pos := 0; pos < len(text); pos++ {
		switch char := text[pos]; {
		case char == escapeMark && pos+1 < len(text):
			out.WriteByte(char)

			pos++

			out.WriteByte(text[pos])
		case char == '$' || char == '`':
			out.WriteByte(liveMark)
			out.WriteByte(char)
		default:
			out.WriteByte(char)
		}
	}

	return out.String()
}

// heredocOutput returns the body of the here-document that the text prints
// when it is one substitution of cat with a here-document, as in
// "$(cat <<'EOF' ... EOF)", which eval and bash -c run.
func heredocOutput(text string) (string, bool) {
	text = strings.TrimSpace(text)
	if !isSubstitution(text) {
		return "", false
	}

	_, subs := splitSubstitutions(text)
	if len(subs) != 1 {
		return "", false
	}

	simples := splitCommand(subs[0].body)
	if len(simples) != 1 {
		return "", false
	}

	if simple := simples[0]; len(simple.heredocs) == 1 && len(simple.words) == 1 && simple.words[0] == programCat {
		return simple.heredocs[0].body, true
	}

	return "", false
}

// isSubstitution reports whether the whole word is one command substitution.
func isSubstitution(word string) bool {
	return startsSubstitution(word) && substitutionEnd(word, 0) == len(word)-1
}

// printsWords reports whether the program writes its arguments to stdout.
func printsWords(program string) bool {
	return program == "echo" || program == "printf"
}

// storesInVariable reports whether the command assigns its VAR=value words
// to variables of the shell, as a bare assignment or the builtins that
// declare one do, instead of passing them to another program.
func storesInVariable(program string) bool {
	switch program {
	case "", "export", "local", programDeclare, "readonly", programTypeset:
		return true
	}

	return false
}

// readsInput reports whether the builtin stores its input in variables
// instead of printing it.
func readsInput(program string) bool {
	return program == "read" || program == "mapfile" || program == "readarray"
}
