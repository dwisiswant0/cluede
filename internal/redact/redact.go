// Package redact removes secrets from text before cluede indexes it.
//
// A secret is replaced with [REDACTED:<rule-id>]. Two mechanisms apply:
//
//   - Content rules find secrets by shape: the gitleaks default rules plus
//     the table in rules.go. They run on every text.
//   - Context rules replace a whole tool call or tool result when the event
//     itself shows that it carries secrets, such as the output of "cat .env"
//     or "printenv". They need the Context that ingest knows about the event.
package redact

import (
	"cmp"
	"slices"
	"strings"
	"sync"

	"github.com/zricethezav/gitleaks/v8/detect" //nolint:depguard // gitleaks is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

// Version stamps the redaction behavior into the index version. Increase it
// whenever a change here can alter any output, including a gitleaks upgrade.
const Version = 14

const redactedPrefix = "[REDACTED:"

// maxPrefixLen is the longest secret prefix that locateSecrets looks up at
// each position of the text.
const maxPrefixLen = 8

// Kind is the type of the event being redacted. Values other than the two
// below get content rules only.
type Kind string

// Kinds that context rules apply to.
const (
	KindToolCall   Kind = "tool_call"
	KindToolResult Kind = "tool_result"
)

// Context is what ingest knows about the event whose text is redacted.
type Context struct {
	Kind Kind
	// Tool is the tool's name, such as "Bash" or "Read". Informational: the
	// decisions come from Path and Command.
	Tool string
	// Path is the file the tool call targets (the file_path, notebook_path
	// or path input), set on both the tool_call and its tool_result.
	Path string
	// Command is the Bash tool call's command, set on both the tool_call and
	// its tool_result.
	Command string
	// ResultRule, set on a tool_result, is the verdict that ResultRule
	// returned for the call's raw Command and Path. Redact then uses it
	// instead of analyzing Command, which a later sync only has in its
	// stored form, with secrets already replaced and the command cut short
	// at the first one. Leave it empty to analyze Command. A value other
	// than the two rule IDs is ignored. Path still decides on its own.
	ResultRule string
}

// Stats counts what Redact replaced.
type Stats struct {
	Total  int
	ByRule map[string]int
}

func (s *Stats) add(rule string) {
	if s.ByRule == nil {
		s.ByRule = make(map[string]int)
	}

	s.ByRule[rule]++
	s.Total++
}

// Redactor redacts text. Build it once with New; it is safe for concurrent
// use.
type Redactor struct {
	// detector's findings slice is never written: DetectString returns its
	// findings instead of adding them, so reuse does not accumulate state.
	detector *detect.Detector
	rules    []contentRule
}

// detectorInit serializes gitleaks' default-config loader, which fills
// viper's global state.
var detectorInit sync.Mutex //nolint:gochecknoglobals // guards a third-party global

// New builds a Redactor with the gitleaks default rules.
func New() (*Redactor, error) {
	detectorInit.Lock()
	defer detectorInit.Unlock()

	detector, err := detect.NewDetectorDefaultConfig()
	if err != nil {
		return nil, err //nolint:wrapcheck // the error already names gitleaks' config
	}

	err = fixPlaceholderAllowlist(&detector.Config)
	if err != nil {
		return nil, err
	}

	// A "gitleaks:allow" comment in the text would otherwise suppress a
	// finding, and transcripts are untrusted.
	detector.IgnoreGitleaksAllow = true

	return &Redactor{detector: detector, rules: contentRules()}, nil
}

// Redact returns text with secrets replaced and counts of what was replaced.
//
// When event shows that the whole text is sensitive, the result is just
// [REDACTED:sensitive-file] or [REDACTED:secret-command]: a tool_call or
// tool_result that targets a sensitive Path, or a Bash tool_result whose
// Command names a sensitive path or runs a secret dumper, or a Bash tool_call
// whose Command writes a sensitive path or names one to a program that is not
// a known reader (see readerPrograms). Ingest keeps the path or command
// itself in other fields.
func (r *Redactor) Redact(text string, event Context) (string, Stats) {
	if rule := wholeTextRule(event); rule != "" {
		var stats Stats

		stats.add(rule)

		return redactedPrefix + rule + "]", stats
	}

	return r.redactContent(text)
}

// ResultRule returns the whole-text rule that the tool_result of the call
// described by event gets: "sensitive-file", "secret-command", or "" for
// none. It reads the Path and Command of event, whatever its Kind, so ingest
// can compute it from the raw call, store it with the call, and pass it as
// Context.ResultRule when it redacts the result in a later sync.
func (r *Redactor) ResultRule(event Context) string {
	return resultRule(event)
}

func resultRule(event Context) string {
	if event.Path != "" && isSensitivePath(event.Path) {
		return ruleSensitiveFile
	}

	// When a call was indexed in an earlier sync, ingest has only its stored
	// command or path, already redacted. A replaced call (for example a
	// heredoc that writes a file, then cat .env in the same command) means
	// that its result may hold the file.
	if rule := replacedBy(event.Path); rule != "" {
		return rule
	}

	if rule := replacedBy(event.Command); rule != "" {
		return rule
	}

	if event.Command == "" {
		return ""
	}

	return toolResultRule(event.Command)
}

// wholeTextRule returns the rule that replaces the entire text of the event
// described by event, or "" when the text is redacted by content alone.
func wholeTextRule(event Context) string {
	switch event.Kind {
	case KindToolCall:
		if event.Path != "" && isSensitivePath(event.Path) {
			return ruleSensitiveFile
		}

		if event.Command == "" {
			return ""
		}

		return toolCallRule(event.Command)
	case KindToolResult:
		if event.Path != "" && isSensitivePath(event.Path) {
			return ruleSensitiveFile
		}

		if event.ResultRule == ruleSensitiveFile || event.ResultRule == ruleSecretCommand {
			return event.ResultRule
		}

		return resultRule(event)
	}

	return ""
}

// replacedBy returns the rule whose whole-text marker is exactly text.
func replacedBy(text string) string {
	for _, rule := range []string{ruleSensitiveFile, ruleSecretCommand} {
		if text == redactedPrefix+rule+"]" {
			return rule
		}
	}

	return ""
}

// toolCallRule applies to a Bash tool_call. A command that only reads a
// sensitive file keeps its text, here-documents included: the command is
// not the secret. One that writes a sensitive file, or that names one to
// a program that is not a known reader, may carry the secret in its own
// text.
func toolCallRule(command string) string {
	facts := analyzeCommand(command, 0)

	if facts.writesSensitivePath || facts.unreadSensitive {
		return ruleSensitiveFile
	}

	return ""
}

// toolResultRule applies to the output of a Bash tool_call.
func toolResultRule(command string) string {
	facts := analyzeCommand(command, 0)

	switch {
	case facts.namesSensitivePath:
		return ruleSensitiveFile
	case facts.runsDumper:
		return ruleSecretCommand
	}

	return ""
}

// span is a byte range of the text to replace.
type span struct {
	start, end int
	rule       string
}

func (r *Redactor) redactContent(text string) (string, Stats) {
	var stats Stats

	spans := r.findSpans(text)
	if len(spans) == 0 {
		return text, stats
	}

	var out strings.Builder

	out.Grow(len(text))

	last := 0

	for _, found := range mergeSpans(spans) {
		out.WriteString(text[last:found.start])
		out.WriteString(redactedPrefix + found.rule + "]")
		stats.add(found.rule)

		last = found.end
	}

	out.WriteString(text[last:])

	return out.String(), stats
}

// findSpans returns every match of every content rule, in no fixed order.
func (r *Redactor) findSpans(text string) []span {
	spans, covered := blockSpans(text)

	for _, rule := range r.rules {
		for _, m := range rule.re.FindAllStringSubmatchIndex(text, -1) {
			start, end := m[2*rule.group], m[2*rule.group+1]
			if start < 0 || covered[start] || rule.ignores(text[m[0]:m[1]], text[start:end]) {
				continue
			}

			spans = append(spans, span{start: start, end: end, rule: rule.id})
		}
	}

	// gitleaks reports each secret's text rather than its offset, and the
	// same secret can recur, so redact every occurrence.
	secrets := make(map[string]string)

	for _, finding := range r.detector.DetectString(text) {
		if _, seen := secrets[finding.Secret]; !seen && finding.Secret != "" {
			secrets[finding.Secret] = finding.RuleID
		}
	}

	return append(spans, locateSecrets(text, secrets)...)
}

// locateSecrets returns every occurrence of every secret (a map to its rule
// ID) in one scan of text. Only positions that start with the first bytes of
// a secret are probed, and only against the secrets that start with those
// bytes, so the cost is one map lookup per position plus a comparison per
// secret that shares the prefix, however many secrets there are.
//
// A trie (github.com/BobuSumisu/aho-corasick) would also take one pass, but
// it allocates 2 KiB per byte of pattern: 309 MB for 4,000 tokens of 40 bytes
// and 1.2 GB for 16,000.
func locateSecrets(text string, secrets map[string]string) []span {
	if len(secrets) == 0 {
		return nil
	}

	prefixLen := maxPrefixLen
	for secret := range secrets {
		prefixLen = min(prefixLen, len(secret))
	}

	byPrefix := make(map[string][]string, len(secrets))
	for secret := range secrets {
		byPrefix[secret[:prefixLen]] = append(byPrefix[secret[:prefixLen]], secret)
	}

	var spans []span

	for start := 0; start+prefixLen <= len(text); start++ {
		for _, secret := range byPrefix[text[start:start+prefixLen]] {
			if strings.HasPrefix(text[start:], secret) {
				spans = append(spans, span{start: start, end: start + len(secret), rule: secrets[secret]})
			}
		}
	}

	return spans
}

// mergeSpans sorts spans and unions the ones that overlap or touch: two
// markers side by side read as one value to the env-secret rule, which would
// redact them again on a later pass. A merged span keeps the rule of its
// first, then longest, member.
func mergeSpans(spans []span) []span {
	slices.SortStableFunc(spans, func(a, b span) int {
		return cmp.Or(cmp.Compare(a.start, b.start), cmp.Compare(b.end, a.end))
	})

	merged := spans[:1]

	for _, next := range spans[1:] {
		last := &merged[len(merged)-1]
		if next.start <= last.end {
			last.end = max(last.end, next.end)

			continue
		}

		merged = append(merged, next)
	}

	return merged
}
