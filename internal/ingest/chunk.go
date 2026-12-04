package ingest

import "unicode/utf8"

// Chunk sizes. Text longer than chunkLimit is stored as parts of about
// chunkSize bytes. The evidence: in 30 days of real transcripts the p99 of a
// tool_result is 24.8 K characters and about 3% of events exceed 16 KiB, so
// those few get split while the rest stay one row. A search snippet and a
// bm25 score are then computed over a part of a few KB, not over a 1 MB
// build log, which would match nearly any query and rank it first.
const (
	chunkLimit = 16 << 10
	chunkSize  = 8 << 10
)

// chunk splits text into parts of at most chunkSize bytes at newline
// boundaries, so lines stay whole. A part with no newline is cut at a rune
// boundary. Text of at most chunkLimit is returned whole, and joining the
// parts always gives back text.
//
// Redaction runs on the whole text before this, so a secret can't straddle
// two parts.
func chunk(text string) []string {
	if len(text) <= chunkLimit {
		return []string{text}
	}

	var parts []string

	for len(text) > chunkSize {
		cut := cutPoint(text[:chunkSize])
		parts = append(parts, text[:cut])
		text = text[cut:]
	}

	return append(parts, text)
}

// cutPoint returns where to cut window: just after its last newline, else at
// the last rune boundary, else the end.
func cutPoint(window string) int {
	for idx := len(window) - 1; idx > 0; idx-- {
		if window[idx] == '\n' {
			return idx + 1
		}
	}

	for idx := len(window) - 1; idx > 0; idx-- {
		if utf8.RuneStart(window[idx]) {
			return idx
		}
	}

	return len(window)
}
