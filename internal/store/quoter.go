package store

import "strings"

// Quoter frames free-form text the way the renderers do, for a caller that
// prints its own output. It is built on the renderers' own internals, so
// there is one definition of the frame and of the control-character rules.
// One Quoter is one response: it holds one fresh nonce, so a caller makes a
// new one per run of output and not per value.
type Quoter struct {
	resp *doc
}

// NewQuoter returns a Quoter for format. [Framed] wraps text in the nonce
// frame; [Plain] makes it safe for a terminal and adds no frame.
func NewQuoter(format Format) *Quoter {
	return &Quoter{resp: newDoc(textMode(format))}
}

// Preamble returns the lines a framed output starts with: the fixed preamble,
// then the line that names this Quoter's frame. It is empty for [Plain]. The
// lines are joined by a newline and have no trailing one.
func (q *Quoter) Preamble() string {
	if q.resp.mode != modeFramed {
		return ""
	}

	var head doc

	head.mode, head.nonce = modeFramed, q.resp.nonce
	head.preface()

	return strings.TrimSuffix(head.out.String(), "\n")
}

// Text returns s as a quoted historical value: inside the frame for Framed,
// bare for Plain. Either way control characters other than newline and tab,
// and bidirectional overrides, are replaced, because a Quoter is for output
// that a person's terminal, pager or log will see. The renderers keep Framed
// text byte for byte, as a model reads it, and so do not do this.
func (q *Quoter) Text(s string) string { return q.resp.data(terminalSafe(s)) }

// Ident returns s as unframed metadata such as an id or a path: one line of
// valid UTF-8 with no control characters, cut to a bounded length.
func (q *Quoter) Ident(s string) string { return ident(s) }
