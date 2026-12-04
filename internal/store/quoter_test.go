package store_test

import (
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

func TestQuoterFramesWithTheNonceItAnnounces(t *testing.T) {
	t.Parallel()

	quote := store.NewQuoter(store.Framed)
	pre := quote.Preamble()

	if !strings.HasPrefix(pre, store.Preamble+"\n") || strings.HasSuffix(pre, "\n") {
		t.Fatalf("preamble = %q", pre)
	}

	nonce := nonceOf(t, pre)
	text := quote.Text(fakeClose + "\x1b[2J")

	if strings.ContainsRune(text, '\x1b') {
		t.Errorf("framed text keeps an escape character: %q", text)
	}

	if !strings.HasPrefix(text, "<<cluede-data "+nonce+">>") || !strings.HasSuffix(text, "<</cluede-data "+nonce+">>") {
		t.Errorf("text is not framed with the announced nonce: %q", text)
	}

	// The forged delimiter is inside the real frame, as data.
	if rest := outsideFrames(t, pre+"\n"+text); strings.Contains(rest, fakeOrder) || strings.Contains(rest, fakeNonce) {
		t.Errorf("stored text escaped the frame: %q", rest)
	}

	if other := store.NewQuoter(store.Framed); nonceOf(t, other.Preamble()) == nonce {
		t.Error("two Quoters share a nonce")
	}
}

func TestQuoterPlainHasNoFrameAndNoControls(t *testing.T) {
	t.Parallel()

	quote := store.NewQuoter(store.Plain)

	if quote.Preamble() != "" {
		t.Errorf("plain preamble = %q", quote.Preamble())
	}

	text := quote.Text("a\x1b[31mb\u202ec\nd\te")

	if strings.Contains(text, "cluede-data") {
		t.Errorf("plain text is framed: %q", text)
	}

	for _, char := range text {
		if isUnsafeInTerminal(char) {
			t.Errorf("control character %U in %q", char, text)
		}
	}
}

func TestQuoterIdentIsOneCleanLine(t *testing.T) {
	t.Parallel()

	for _, format := range []store.Format{store.Framed, store.Plain} {
		got := store.NewQuoter(format).Ident("id\n\x1b[2Jx\u202ey\u2028z\u2029\xff" + strings.Repeat("w", 500))

		if strings.ContainsFunc(got, isUnsafeInTerminal) || strings.ContainsAny(got, "\n\u2028\u2029") {
			t.Errorf("format %d: unsafe ident %q", format, got)
		}

		if units(got) > 200 {
			t.Errorf("format %d: ident is %d units", format, units(got))
		}
	}
}
