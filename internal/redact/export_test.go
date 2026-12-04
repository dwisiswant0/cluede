package redact

// Span is a byte range of a secret that LocateSecrets found.
type Span struct {
	Start, End int
	Rule       string
}

// LocateSecrets exposes locateSecrets to the tests of package redact_test.
func LocateSecrets(text string, secrets map[string]string) []Span {
	spans := locateSecrets(text, secrets)
	found := make([]Span, 0, len(spans))

	for _, s := range spans {
		found = append(found, Span{Start: s.start, End: s.end, Rule: s.rule})
	}

	return found
}

// IsAssignment exposes isAssignment to the tests of package redact_test.
func IsAssignment(word string) bool { return isAssignment(word) }
