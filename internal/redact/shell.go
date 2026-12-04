package redact

import (
	"strconv"
	"strings"
)

// heredoc is a here-document attached to a simple command.
type heredoc struct {
	body string
	// expands is true when the delimiter is unquoted, so the shell expands
	// $NAME and $(...) in body.
	expands bool
}

// Redirection operators that the rules tell apart.
const (
	opHeredoc    = "<<"
	opHereString = "<<<"
)

// redirect is a redirection of a simple command. A redirection is an
// operator the shell reads outside quotes: grep 'a>b' has none.
type redirect struct {
	// fd is the file descriptor digits before the operator, "&" for &>, or
	// "" for the default.
	fd string
	// op is >, >>, >|, >&, <, <&, <>, <<< or << (a here-document).
	op string
	// target is the word after the operator: a file name, a file
	// descriptor for >& and <&, the operand of <<< or the delimiter of <<.
	target string
}

// writes reports whether the redirection opens its target for writing.
func (r redirect) writes() bool {
	switch r.op {
	case ">", ">>", ">|", "<>":
		return true
	case ">&":
		return !r.duplicates()
	}

	return false
}

// duplicates reports whether the redirection copies or closes a file
// descriptor (2>&1, >&-) or is a here-document operator, so that its target
// is not a file.
func (r redirect) duplicates() bool {
	if r.op == opHeredoc {
		return true // the target is the delimiter
	}

	if r.op != ">&" && r.op != "<&" {
		return false
	}

	return r.target == "-" || strings.Trim(r.target, "0123456789") == ""
}

// simpleCommand is one command of a command line: its words, with quotes
// and redirections removed, the redirections, and the here-documents that
// feed it.
type simpleCommand struct {
	words     []string
	redirects []redirect
	heredocs  []heredoc
	// piped is true when a | sends the command's stdout to the next one.
	piped bool
}

// pendingHeredoc is a << operator whose body starts at the next line.
type pendingHeredoc struct {
	delimiter string
	// stripTabs is true for <<-, which ignores leading tabs.
	stripTabs bool
	expands   bool
	// owner is the index in commands of the command that the body feeds.
	owner int
}

// splitter accumulates the words and simple commands of splitCommand.
type splitter struct {
	commands  []simpleCommand
	pending   []pendingHeredoc
	words     []string
	redirects []redirect
	// redirect is an operator that waits for the word that is its target.
	redirect *redirect
	word     strings.Builder
	inWord   bool
}

func (s *splitter) addByte(char byte) {
	s.word.WriteByte(char)

	s.inWord = true
}

// endWord ends the current word: the target of a redirection that waits
// for one, or else a word of the command.
func (s *splitter) endWord() {
	if !s.inWord {
		return
	}

	text := s.word.String()
	s.word.Reset()

	s.inWord = false

	if s.redirect != nil {
		s.redirect.target = text
		s.endRedirect()

		return
	}

	s.words = append(s.words, text)
}

// endRedirect adds the redirection that waits for a target, which may be
// missing at the end of a command.
func (s *splitter) endRedirect() {
	if s.redirect != nil {
		s.redirects = append(s.redirects, *s.redirect)
		s.redirect = nil
	}
}

func (s *splitter) endCommand() {
	s.endWord()
	s.endRedirect()

	if len(s.words) > 0 || len(s.redirects) > 0 {
		s.commands = append(s.commands, simpleCommand{
			words: s.words, redirects: s.redirects, heredocs: nil, piped: false,
		})
		s.words = nil
		s.redirects = nil
	}
}

// splitCommand splits a shell command into simple commands, each a list of
// words with quotes removed. It handles only what the rules need: single and
// double quotes, backslash escapes, comments, here-documents, and the
// separators | || && & ; newline and ( ). A command substitution stays
// inside its word. It is not a shell parser: expansions and braces are left
// as plain words.
func splitCommand(cmd string) []simpleCommand {
	var split splitter

	for pos := 0; pos < len(cmd); pos++ {
		pos = split.step(cmd, pos)
	}

	split.endCommand()

	return split.commands
}

// step handles the byte at cmd[pos] and returns the index of the last byte
// it consumed.
func (s *splitter) step(cmd string, pos int) int {
	switch char := cmd[pos]; {
	case char == '\\':
		return s.escape(cmd, pos)
	case char == '\'':
		return s.singleQuoted(cmd, pos)
	case char == '"':
		return s.doubleQuoted(cmd, pos)
	case char == '$' && (strings.HasPrefix(cmd[pos:], "$'") || strings.HasPrefix(cmd[pos:], `$"`)):
		return s.dollarQuoted(cmd, pos)
	case startsSubstitution(cmd[pos:]):
		return s.substitution(cmd, pos)
	case char == '#' && !s.inWord:
		return endOfLine(cmd, pos)
	}

	return s.operator(cmd, pos)
}

// operator handles blanks, separators, redirections, here-document operators
// and plain bytes.
func (s *splitter) operator(cmd string, pos int) int {
	switch char := cmd[pos]; {
	case isBlank(char):
		s.endWord()
	case char == '\n':
		s.endCommand()

		return s.readHeredocs(cmd, pos)
	case isSeparator(cmd, pos):
		count := len(s.commands)
		s.endCommand()

		if isPipe(cmd, pos) && len(s.commands) > count {
			s.commands[count].piped = true
		}
	case char == '<' || char == '>':
		return s.redirectOperator(cmd, pos)
	case char != liveMark: // it only says that the $ after it is live
		s.addByte(char)
	}

	return pos
}

// redirectFD takes the file descriptor that precedes an operator off the
// current word: the digits of 2>, or the & of &>. Any other word ends first.
func (s *splitter) redirectFD() string {
	if !s.inWord {
		return ""
	}

	text := s.word.String()
	if text != "&" && strings.Trim(text, "0123456789") != "" {
		s.endWord()

		return ""
	}

	s.word.Reset()

	s.inWord = false

	return text
}

// redirectOperator starts the redirection whose operator begins at cmd[pos]
// and returns the index of the operator's last byte. The next word is its
// target.
func (s *splitter) redirectOperator(cmd string, pos int) int {
	if startsHeredoc(cmd, pos) {
		return s.heredocOperator(cmd, pos)
	}

	descriptor := s.redirectFD()

	s.endRedirect()

	symbol := redirectSymbol(cmd[pos:])
	s.redirect = &redirect{fd: descriptor, op: symbol, target: ""}

	return pos + len(symbol) - 1
}

// twoByteOperators lists the redirection operators of two bytes, each
// between spaces.
const twoByteOperators = " >> >| >& <& <> "

// redirectSymbol returns the operator at the start of text, which begins
// with < or >.
func redirectSymbol(text string) string {
	if strings.HasPrefix(text, opHereString) {
		return opHereString
	}

	if len(text) > 1 && strings.Contains(twoByteOperators, " "+text[:2]+" ") {
		return text[:2]
	}

	return text[:1]
}

// heredocOperator starts the redirection of a here-document, whose body
// follows the line, and returns the index of the operator's last byte. The
// next word is its delimiter.
func (s *splitter) heredocOperator(cmd string, pos int) int {
	descriptor := s.redirectFD()

	s.endRedirect()
	s.noteHeredoc(cmd, pos)

	s.redirect = &redirect{fd: descriptor, op: opHeredoc, target: ""}

	if strings.HasPrefix(cmd[pos:], "<<-") {
		return pos + len("<<-") - 1
	}

	return pos + len("<<") - 1
}

func isBlank(char byte) bool {
	return char == ' ' || char == '\t' || char == '\r'
}

// escape handles a backslash: the next byte is literal, except that a
// backslash-newline continues the line.
func (s *splitter) escape(cmd string, pos int) int {
	if pos+1 >= len(cmd) {
		return pos
	}

	switch cmd[pos+1] {
	case '\n':
	case '$', '`':
		s.addByte(escapeMark) // the expansion is literal
		s.addByte(cmd[pos+1])
	default:
		s.addByte(cmd[pos+1])
	}

	return pos + 1
}

// singleQuoted adds the text up to the closing quote, which has no escapes.
// A $ or backtick in it is text for this shell, so it is added escaped; the
// shell that the word is passed to, as in sh -c '...', reads it unescaped.
func (s *splitter) singleQuoted(cmd string, pos int) int {
	body, _, _ := strings.Cut(cmd[pos+1:], "'")
	s.word.WriteString(escapeExpansions(body))

	s.inWord = true

	return pos + len(body) + 1
}

// dollarQuoted handles $'...' and $"...", which the shell reads as a quoted
// string with the $ in front. It returns the index of the closing quote.
func (s *splitter) dollarQuoted(cmd string, pos int) int {
	if cmd[pos+1] == '"' {
		return s.doubleQuoted(cmd, pos+1)
	}

	return s.ansiQuoted(cmd, pos)
}

// ansiQuoted adds the text of a $'...' string, up to the closing quote, with
// its backslash escapes decoded. Like a single-quoted string, it holds no
// expansion for this shell.
func (s *splitter) ansiQuoted(cmd string, pos int) int {
	var text strings.Builder

	pos += len("$'")

	for ; pos < len(cmd) && cmd[pos] != '\''; pos++ {
		if cmd[pos] != '\\' || pos+1 >= len(cmd) {
			text.WriteByte(cmd[pos])

			continue
		}

		var decoded string

		decoded, pos = decodeEscape(cmd, pos+1)
		text.WriteString(decoded)
	}

	s.word.WriteString(escapeExpansions(text.String()))

	s.inWord = true

	return pos
}

// Lengths of the numeric escapes of $'...', after the backslash.
const (
	hexByteLength = len("xHH")
	hexRuneLength = len("uHHHH")
	octalLength   = len("NNN")
)

// decodeEscape returns the text of the escape sequence whose first byte
// after the backslash is cmd[pos], and the index of its last byte.
func decodeEscape(cmd string, pos int) (string, int) {
	switch char := cmd[pos]; char {
	case 'n':
		return "\n", pos
	case 't':
		return "\t", pos
	case 'r':
		return "\r", pos
	case 'e', 'E':
		return "\x1b", pos
	case 'x':
		return decodeNumber(cmd, pos, hexByteLength)
	case 'u':
		return decodeNumber(cmd, pos, hexRuneLength)
	case '0', '1', '2', '3', '4', '5', '6', '7':
		return decodeNumber(cmd, pos, octalLength)
	default:
		return string(char), pos // \\, \', \" and the rest stand for themselves
	}
}

// decodeNumber decodes the numeric escape of the given length that starts at
// cmd[pos], after the backslash, and returns the index of its last byte. A
// malformed one stands for its first byte.
func decodeNumber(cmd string, pos, length int) (string, int) {
	if pos+length > len(cmd) {
		return cmd[pos : pos+1], pos
	}

	char, _, _, err := strconv.UnquoteChar(`\`+cmd[pos:pos+length], 0)
	if err != nil {
		return cmd[pos : pos+1], pos
	}

	return string(char), pos + length - 1
}

// doubleQuoted adds the text up to the closing quote; a backslash escapes
// the next byte, and a command substitution is added whole, whatever quotes
// it holds.
func (s *splitter) doubleQuoted(cmd string, pos int) int {
	pos++

	for ; pos < len(cmd) && cmd[pos] != '"'; pos++ {
		if cmd[pos] == liveMark {
			continue
		}

		if startsSubstitution(cmd[pos:]) { // its own quotes may nest
			end := substitutionEnd(cmd, pos)
			s.word.WriteString(cmd[pos : end+1])

			pos = end

			continue
		}

		if cmd[pos] == '\\' && pos+1 < len(cmd) {
			pos++

			if cmd[pos] == '$' || cmd[pos] == '`' {
				s.word.WriteByte(escapeMark) // the expansion is literal
			}
		}

		s.word.WriteByte(cmd[pos])
	}

	s.inWord = true

	return pos
}

// substitution adds a command substitution, $(...) or `...`, to the current
// word as written, so that the analysis sees what the word expands to.
func (s *splitter) substitution(cmd string, pos int) int {
	end := substitutionEnd(cmd, pos)
	s.word.WriteString(cmd[pos : end+1])

	s.inWord = true

	return end
}

// endOfLine returns the index of the last byte before the next newline, so
// a comment's newline still separates commands.
func endOfLine(cmd string, pos int) int {
	for pos+1 < len(cmd) && cmd[pos+1] != '\n' {
		pos++
	}

	return pos
}

// isPipe reports whether cmd[pos] is a | that connects two commands, not
// part of || or >|.
func isPipe(cmd string, pos int) bool {
	return cmd[pos] == '|' && (pos+1 >= len(cmd) || cmd[pos+1] != '|') &&
		(pos == 0 || (cmd[pos-1] != '|' && cmd[pos-1] != '>'))
}

// isSeparator reports whether cmd[pos] ends a simple command. A & that is
// part of a redirection, as in 2>&1 or &>file, does not.
func isSeparator(cmd string, pos int) bool {
	if cmd[pos] == '|' && pos > 0 && cmd[pos-1] == '>' {
		return false // the >| redirection
	}

	if cmd[pos] != '&' {
		return strings.IndexByte("\n;|()", cmd[pos]) >= 0
	}

	afterRedirect := pos > 0 && (cmd[pos-1] == '>' || cmd[pos-1] == '<')
	beforeRedirect := pos+1 < len(cmd) && cmd[pos+1] == '>'

	return !afterRedirect && !beforeRedirect
}

// startsHeredoc reports whether cmd[pos:] opens a here-document (<<), as
// opposed to a here-string (<<<).
func startsHeredoc(cmd string, pos int) bool {
	return strings.HasPrefix(cmd[pos:], "<<") && !strings.HasPrefix(cmd[pos:], "<<<") &&
		(pos == 0 || cmd[pos-1] != '<')
}

// noteHeredoc records the here-document that the << at cmd[pos] opens. Its
// body starts at the next line.
func (s *splitter) noteHeredoc(cmd string, pos int) {
	rest := cmd[pos+len("<<"):]

	stripTabs := strings.HasPrefix(rest, "-")
	if stripTabs {
		rest = rest[1:]
	}

	delimiter, quoted := heredocDelimiter(strings.TrimLeft(rest, " \t"))
	if delimiter == "" {
		return
	}

	s.pending = append(s.pending, pendingHeredoc{
		delimiter: delimiter, stripTabs: stripTabs, expands: !quoted, owner: len(s.commands),
	})
}

// heredocDelimiter returns the delimiter word at the start of text with its
// quotes removed, and whether any part of it was quoted.
func heredocDelimiter(text string) (string, bool) {
	var (
		word   strings.Builder
		quote  byte
		quoted bool
	)

	for pos := 0; pos < len(text); pos++ {
		char := text[pos]

		switch {
		case quote != 0:
			if char == quote {
				quote = 0
			} else {
				word.WriteByte(char)
			}
		case char == '\'' || char == '"':
			quote, quoted = char, true
		case char == '\\' && pos+1 < len(text):
			pos++
			quoted = true

			word.WriteByte(text[pos])
		case strings.IndexByte(" \t\n;|&()<>", char) >= 0:
			return word.String(), quoted
		default:
			word.WriteByte(char)
		}
	}

	return word.String(), quoted
}

// readHeredocs reads the bodies of the pending here-documents, which start
// after the newline at cmd[pos], and returns the index of the last byte they
// take.
func (s *splitter) readHeredocs(cmd string, pos int) int {
	for _, doc := range s.pending {
		var body string

		body, pos = heredocBody(cmd, pos, doc.delimiter, doc.stripTabs)

		if doc.owner < len(s.commands) {
			owner := &s.commands[doc.owner]
			owner.heredocs = append(owner.heredocs, heredoc{body: body, expands: doc.expands})
		}
	}

	s.pending = nil

	return pos
}

// heredocBody returns the body of the here-document that starts after the
// newline at cmd[pos]: the lines up to the one that is the delimiter. It
// also returns the index of the last byte it takes, the delimiter line's
// newline or the end of cmd.
func heredocBody(cmd string, pos int, delimiter string, stripTabs bool) (string, int) {
	var body strings.Builder

	for pos+1 < len(cmd) {
		lineEnd := len(cmd)
		if newline := strings.IndexByte(cmd[pos+1:], '\n'); newline >= 0 {
			lineEnd = pos + 1 + newline
		}

		line := cmd[pos+1 : lineEnd]
		pos = lineEnd

		if stripTabs {
			line = strings.TrimLeft(line, "\t")
		}

		if line == delimiter {
			break
		}

		body.WriteString(line + "\n")
	}

	return body.String(), pos
}
