package redact

import (
	"regexp"
	"slices"
	"strings"
)

// mergeHeredoc adds the facts of a here-document of cmd. What the body means
// depends on what reads it:
//   - a shell runs it as commands, so each is judged by its own program;
//   - an interpreter runs it as code, so a name in it counts only when it
//     looks like a path;
//   - any other program takes it as data. Its names still reach the result
//     rule and a program that writes the files that it lists, as in
//     cat <<EOF | xargs sed -i. Only a cat or tee that ends the command and
//     is not piped or run by xargs names no path itself: it prints or stores
//     the text, as cat <<EOF > notes.md does. Piped on, the text lists the
//     files that the next program reads.
//
// An unquoted body is expanded first: a dumper in it, or a variable that
// holds credentials, prints them for any program.
func (f *commandFacts) mergeHeredoc(doc heredoc, cmd command, input streams, depth int, env *shellEnv) {
	body := doc.body

	if doc.expands {
		body = escapeBody(body)

		stripped, dumps := f.mergeSubstitutions(body, depth, env)
		if env.leaks(stripped, dumps) {
			f.runsDumper = true
		}
	}

	switch {
	case input.readsShell(), input.readsCode():
		// An unquoted body was expanded by this shell: its expansions are live.
		f.mergeInput(body, input, depth, env, doc.expands)
	case namesSensitivePath(body):
		f.listsSensitivePath = true
		f.namesSensitivePath = f.namesSensitivePath || !printsOrStores(cmd)
	}
}

// printsOrStores reports whether cmd prints or stores its input as it is: cat
// or tee that is neither piped nor run by xargs.
func printsOrStores(cmd command) bool {
	return (cmd.program == programCat || cmd.program == programTee) && !cmd.piped && !cmd.viaXargs
}

// mergeCode adds the names that a script in another language holds.
func (f *commandFacts) mergeCode(text string, env *shellEnv) {
	if env.state.charge(len(text)) && namesInCode(text) {
		f.namesSensitivePath = true
		f.listsSensitivePath = true
		f.unreadSensitive = true
	}
}

// escapeBody marks the $ and backtick that a backslash makes literal in the
// body of an unquoted here-document. \\ is a backslash.
func escapeBody(body string) string {
	if !strings.Contains(body, `\`) {
		return body
	}

	var out strings.Builder

	for pos := 0; pos < len(body); pos++ {
		if body[pos] == '\\' && pos+1 < len(body) {
			switch body[pos+1] {
			case '$', '`':
				out.WriteByte(escapeMark)

				pos++
			case '\\':
				pos++
			}
		}

		out.WriteByte(body[pos])
	}

	return out.String()
}

// quotedString finds the strings of a script, which hold a file name whole.
var quotedString = regexp.MustCompile(`'([^'\n]*)'|"([^"\n]*)"`)

// namesInCode reports whether code in another language names a sensitive
// file. A whole string does: open('credentials.json'). Elsewhere only a
// token that looks like a path does, because code is full of names like
// cfg.env and s.key that are fields, not files.
func namesInCode(code string) bool {
	for _, match := range quotedString.FindAllStringSubmatch(code, -1) {
		if text := match[1] + match[2]; isSensitivePath(text) || namesSensitivePath(text) && looksLikePath(text) {
			return true
		}
	}

	pieces := strings.FieldsFunc(code, func(char rune) bool {
		return strings.ContainsRune(pathSeparators+" \t\n", char)
	})

	return slices.ContainsFunc(pieces, func(piece string) bool { return looksLikePath(piece) && isSensitivePath(piece) })
}

// looksLikePath reports whether the token is written like a path: it has a
// slash, or starts with a dot or a tilde.
func looksLikePath(token string) bool {
	return strings.ContainsRune(token, '/') || strings.HasPrefix(token, ".") || strings.HasPrefix(token, "~")
}
