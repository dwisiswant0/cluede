package redact

import (
	"regexp"
	"slices"
	"strings"
)

// Rule IDs for whole-result replacement. Content rules carry their own IDs
// in contentRules.
const (
	ruleSensitiveFile = "sensitive-file"
	ruleSecretCommand = "secret-command"
	ruleEnvSecret     = "env-secret"
)

// contentRule is a regexp-based rule that complements the gitleaks defaults.
type contentRule struct {
	id string
	re matcher
	// group is the capture group holding the secret, so the key name or
	// header stays searchable. 0 means the whole match.
	group int
	// exempt, if set, reports whether a match whose secret group is value
	// is a false positive that the rule leaves alone.
	exempt func(match, value string) bool
}

// matcher finds a content rule's matches. *regexp.Regexp is one.
type matcher interface {
	FindAllStringSubmatchIndex(s string, n int) [][]int
}

// lineHinted runs re only on the lines that contain one of hints. Every match
// of re must sit within one line and contain a hint, and re must not use ^, $,
// \A or \z, so the result is the same as re's on the whole text. It is faster when the pattern has no literal
// prefix: Go's regexp then steps an NFA through every byte of a long text,
// while a short line gets its backtracker, and most lines are skipped.
type lineHinted struct {
	re    *regexp.Regexp
	hints []string
}

// FindAllStringSubmatchIndex is regexp.Regexp's method of the same name.
func (l lineHinted) FindAllStringSubmatchIndex(text string, limit int) [][]int {
	var matches [][]int

	offset := 0

	for line := range strings.Lines(text) {
		if slices.ContainsFunc(l.hints, func(hint string) bool { return strings.Contains(line, hint) }) {
			for _, match := range l.re.FindAllStringSubmatchIndex(line, -1) {
				if len(matches) == limit {
					return matches
				}

				for i := range match {
					if match[i] >= 0 {
						match[i] += offset
					}
				}

				matches = append(matches, match)
			}
		}

		offset += len(line)
	}

	return matches
}

// ignores reports whether the rule leaves a match alone. match is the whole
// matched text and value its secret group.
func (r contentRule) ignores(match, value string) bool {
	return isReference(value) || (r.exempt != nil && r.exempt(match, value))
}

// Values that are numbers or switches rather than secrets, such as
// MAX_OUTPUT_TOKENS=64000 and DEBUG_TOKEN=true.
var (
	numberValue  = regexp.MustCompile(`^[0-9]+(?:\.[0-9]+)?$`)
	booleanValue = regexp.MustCompile(`(?i)^(?:true|false|yes|no|on|off)$`)
)

// exemptEnvValue reports whether an env-secret or assigned-secret match
// holds no secret. It trims quotes and the punctuation that closes a JSON
// value or a shell command, for this check only: the caller redacts the whole
// original run, so nothing after a stop character leaks. Booleans and empty
// values are exempt for every name; numbers are exempt unless the name is a
// password or secret, whose values can be numeric.
func exemptEnvValue(match, value string) bool {
	value = strings.TrimRight(strings.TrimLeft(value, `"'\`), `"'\,;)}]`)

	switch {
	case value == "" || booleanValue.MatchString(value):
		return true
	case !numberValue.MatchString(value):
		return false
	}

	name := strings.ToLower(match)

	return !strings.Contains(name, "password") && !strings.Contains(name, "passwd") && !strings.Contains(name, "secret")
}

// secretVarName matches a whole variable name that looks like it holds a
// secret, by the same test as the env-secret rule.
var secretVarName = regexp.MustCompile(`^` + envNameBody + `$`)

func isSecretName(name string) bool {
	return secretVarName.MatchString(name)
}

const (
	// envNameBody matches the name of an environment variable that looks
	// like it holds a secret.
	envNameBody = `[A-Z0-9_]*(?:_KEY|TOKEN|SECRET|PASSWORD|PASSWD|CREDENTIAL)[A-Z0-9_]*`
	// envNamePattern also accepts a name right after a JSON escape such as
	// \n, where \b finds no boundary between the n and the name.
	envNamePattern = `(?:\\[nrtbf]|\b)` + envNameBody
	// assignedValue matches, as one group, what follows a : = or =>:
	// a JSON-escaped, double-quoted, single-quoted or $'...' value (the
	// closing quote is optional, for a line cut short), a ${{ }} expression,
	// a [...] list with whatever sticks to its end, or a bare word, which may hold backslash escapes other
	// than the JSON ones \n \r \t and \".
	assignedValue = `(?:\\?["'])?[ \t]*(?:=>|[:=])[ \t]*` +
		`(\\"[^"\n]*"|"(?:[^"\\\n]|\\.)*"?|'[^'\n]*'?|\$'(?:[^'\\\n]|\\.)*'?|\$\{\{[^}\n]*\}\}|` +
		`\[[^\]\n]*(?:\](?:[^\s"'\\,;)}\]]|\\[^nrt"\s])*)?|(?:[^\s"'\\]|\\[^nrt"\s])+)`

	// assignedSecretName matches a name that holds a lower-case letter and
	// ends in a secret word, in snake or camel case: mysqlReportingPassword,
	// db_token, clientSecret, vt_serverKey. Upper-case names such as
	// DB_PASSWORD stay with envNameBody. A key needs a qualifier, as in
	// api_key, apiKey, apikey or x-api-key, because sortKey and primary_key
	// are not secrets.
	assignedSecretName = `\b[A-Za-z0-9_]*(?:` +
		`(?i:api|secret|private|access|server|client|auth|master|signing|encryption)[_-]?[Kk]ey|` +
		`[Pp]assword|[Pp]asswd|[Ss]ecret|[Tt]oken)`
	// assignedQuotedValue matches, as one group, a JSON-escaped, double-quoted
	// or single-quoted value after a : = := or =>. Unlike in the shell, a
	// single-quoted value can hold \' (PHP, JavaScript, Python) or ''
	// (YAML, SQL), so neither ends it.
	assignedQuotedValue = `(?:\\?["'])?[ \t]*(?:=>|:=|[:=])[ \t]*` +
		`(\\"[^"\n]*"|"(?:[^"\\\n]|\\.)*"?|'(?:[^'\\\n]|\\.|'')*'?)`

	pemHeader = `-----BEGIN [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
	pemFooter = `-----END [A-Z0-9 ]*PRIVATE KEY(?: BLOCK)?-----`
)

// contentRules is the one table of rules beyond gitleaks' defaults.
func contentRules() []contentRule {
	return []contentRule{
		{
			// From the header to the footer, or to the end of the text, because
			// transcripts often hold PEM blocks truncated before the footer.
			id:     "private-key",
			re:     regexp.MustCompile(`(?s)` + pemHeader + `.*?(?:` + pemFooter + `|\z)`),
			group:  0,
			exempt: nil,
		},
		{
			// Claude Code's OAuth access and refresh tokens (oat01, ort01) and
			// API and admin keys with a short tail that gitleaks' rules skip.
			id:     "anthropic-token",
			re:     regexp.MustCompile(`\bsk-ant-[a-z]+[0-9]{2}-[A-Za-z0-9_-]{20,}`),
			group:  0,
			exempt: nil,
		},
		{
			// Plain header, JSON (`"Authorization":"Bearer x"`), JSON escaped
			// inside a string (`\"Authorization\":\"Bearer x\"`), and the value
			// inside a list (`Authorization:[Bearer x]`).
			id: "authorization-header",
			re: regexp.MustCompile(
				`(?i)authorization\\?["']?\s*[:=]\s*\[?\\?["']?(?:bearer|basic|token)\s+([A-Za-z0-9._~+/=-]{8,})`),
			group:  1,
			exempt: nil,
		},
		{
			// The password runs to the last @ before the host, so a password
			// that contains @ does not leak its tail.
			id:     "url-password",
			re:     regexp.MustCompile(`[A-Za-z][A-Za-z0-9+.-]*://[^\s/:@'"]*:([^\s/?#'"]+)@`),
			group:  1,
			exempt: nil,
		},
		{
			// curl -u user:password, in any flag cluster such as -sSu.
			id: "curl-user",
			re: regexp.MustCompile(
				`\bcurl\b[^\n|;&]*?\s(?:-[A-Za-z]*u\s*|--user[ =])['"]?[^\s:'"\[]+:([^\s'"]+)`),
			group:  1,
			exempt: nil,
		},
		{
			// KEY=value, KEY: value and "KEY": "value" for names that look
			// like secrets. Numbers and flags are left alone:
			// MAX_OUTPUT_TOKENS=64000.
			id:     ruleEnvSecret,
			re:     regexp.MustCompile(envNamePattern + assignedValue),
			group:  1,
			exempt: exemptEnvValue,
		},
		{
			// key: "value" and 'key' => 'value' for lower and camel case names
			// such as dbPassword and clientSecret. Only a quoted value counts:
			// an unquoted one under such a name is usually code, as in
			// password: str or this.password=e. Every name it matches ends in
			// one of the hints.
			id: "assigned-secret",
			re: lineHinted{
				re:    regexp.MustCompile(assignedSecretName + assignedQuotedValue),
				hints: []string{"assword", "asswd", "ecret", "oken", "Key", "key"},
			},
			group:  1,
			exempt: exemptEnvValue,
		},
		{
			// A JWT in a URL ends at & or ), which gitleaks' jwt rule does not
			// accept after a token. The ID is the same as gitleaks', so the
			// marker does not depend on which rule finds it. No \b comes
			// before eyJ, so a JWT stuck to a word is found too, and Go's
			// regexp can jump to each eyJ instead of stepping through every
			// byte.
			id:     "jwt",
			re:     regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.eyJ[A-Za-z0-9_-]+(?:\.[A-Za-z0-9_-]+)?`),
			group:  0,
			exempt: nil,
		},
	}
}

// referenceValue matches a value that points at a secret instead of holding
// one: $NAME, ${NAME}, a ${{ }} expression, a $( ) substitution, or the
// marker this package leaves behind, which keeps Redact idempotent. It may
// end in the punctuation that closes a JSON value or a shell command, as in
// [REDACTED:x], or $NAME). NAME is all upper case (digits allowed) or all
// lower case letters and underscores, as variable names are, which is also
// how gitleaks' allowlist reads them; $uperS3cret and $ecretPassw0rd, which
// mix cases and digits, are secrets.
var referenceValue = regexp.MustCompile(
	`^(?:\$(?:[A-Z_][A-Z0-9_]*|[a-z_]+)|\$\{(?:[A-Z_][A-Z0-9_]*|[a-z_]+)\}|\$\{\{[^}\n]*\}\}|` +
		`\[REDACTED:[a-z0-9-]+\])[,;)}\]]*$|^\$\(.*`)

// isReference reports whether value holds no secret: it is empty or a
// reference. A single-quoted value is literal, so $TOKEN there is text.
func isReference(value string) bool {
	value = strings.Trim(value, `"\`)

	if strings.Trim(value, "'") == "" {
		return true
	}

	return !strings.HasPrefix(value, "'") && referenceValue.MatchString(value)
}

// blockIndicator matches a YAML block scalar header: | or >, then an
// indentation digit and a chomping sign in either order.
const blockIndicator = `[|>](?:[1-9][+-]?|[+-][1-9]?)?`

var (
	// blockHeader matches a YAML key with a block scalar, such as
	// "  API_TOKEN: |", whose value is the indented lines that follow. The key
	// may be quoted, the header may end in a comment, and lines may end in
	// CRLF. Group 2 is the indicator.
	blockHeader = regexp.MustCompile(
		`(?m)^([ \t]*)(?:-[ \t]+)?["']?` + envNameBody + `["']?[ \t]*:[ \t]*(` + blockIndicator +
			`)[ \t]*(?:#.*)?\r?$`)

	// escapedBlockHeader is the same inside a JSON string, where the lines
	// of the YAML are separated by the two characters \n, as in the input of
	// a tool that is not Bash, Read, Write or Edit.
	escapedBlockHeader = regexp.MustCompile(
		`(?:\\n|")( *)(?:- +)?["']?` + envNameBody + `["']? *: *(` + blockIndicator +
			`) *(?:#(?:[^\\\n]|\\[^n])*)?(?:\\r)?\\n`)
)

// blockSpans returns the value of every secret-named YAML block scalar. The
// second result holds the offset of the indicator of every header it
// recognized, whether or not a block follows: the env-secret rule leaves
// those indicators alone, and only those.
func blockSpans(text string) ([]span, map[int]bool) {
	var spans []span

	covered := make(map[int]bool)

	for _, header := range blockHeader.FindAllStringSubmatchIndex(text, -1) {
		covered[header[4]] = true

		start, end, found := indentedBlock(text, header[1]+1, header[3]-header[2], "\n")
		if found && !isReference(text[start:end]) {
			spans = append(spans, span{start: start, end: end, rule: ruleEnvSecret})
		}
	}

	for _, header := range escapedBlockHeader.FindAllStringSubmatchIndex(text, -1) {
		covered[header[4]] = true

		start, end, found := indentedBlock(text, header[1], header[3]-header[2], `\n`)
		if found && !isReference(text[start:end]) {
			spans = append(spans, span{start: start, end: end, rule: ruleEnvSecret})
		}
	}

	return spans, covered
}

// indentedBlock returns the lines from pos on that are indented deeper than
// keyIndent, from the first non-blank character to the end of the last
// non-blank line. Blank lines may sit inside the block. Lines end at
// newline, which is "\n" in a text and the two characters \n in a JSON
// string; in a JSON string the block also ends at the closing quote.
func indentedBlock(text string, pos, keyIndent int, newline string) (int, int, bool) {
	start, end := -1, -1

	for pos <= len(text) {
		lineEnd, last := lineBounds(text, pos, newline)
		line := strings.TrimSuffix(text[pos:lineEnd], carriageReturn(newline))
		body := strings.TrimLeft(line, " \t")
		indent := len(line) - len(body)

		if body != "" && indent <= keyIndent {
			break
		}

		if body != "" {
			if start < 0 {
				start = pos + indent
			}

			end = pos + len(line)
		}

		if last {
			break
		}

		pos = lineEnd + len(newline)
	}

	return start, end, start >= 0
}

// carriageReturn returns how a CR spells where lines end in newline.
func carriageReturn(newline string) string {
	if newline == "\n" {
		return "\r"
	}

	return `\r`
}

// lineBounds returns the end of the line that starts at pos, and whether it
// is the last line of the block: the text ends, or the JSON string does.
func lineBounds(text string, pos int, newline string) (int, bool) {
	lineEnd, last := len(text), true

	if at := strings.Index(text[pos:], newline); at >= 0 {
		lineEnd, last = pos+at, false
	}

	if newline == "\n" {
		return lineEnd, last
	}

	for at := pos; at < lineEnd; at++ {
		switch text[at] {
		case '\\':
			at++
		case '"':
			return at, true
		}
	}

	return lineEnd, last
}
