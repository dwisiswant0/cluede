package redact_test

import (
	"crypto/rand"
	"regexp"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/redact" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// Cases of the v12 round: a length bound must never change what a word
// means. The shapes are synthetic.

// sshJoinedCommands: ssh joins its words into one line for the remote shell,
// so a quoted word in any position can start a shell that reads stdin.
func sshJoinedCommands() []commandCase {
	return []commandCase{
		{"ssh host sudo 'bash -s' <<'EOF'\nenv\nEOF", secretCommand},
		{"echo env | ssh host sudo 'bash -s'", secretCommand},
		{"ssh host cd /app '&& bash -s' <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh -t host sudo -u app 'bash -l' <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh host env 'A=1' 'bash -s' <<'EOF'\nenv\nEOF", secretCommand},
		{"cat > r.sh <<'EOF'\nenv\nEOF\nssh host sudo 'bash -s' < r.sh", secretCommand},
		{"op run -- ssh host sudo 'bash -s' <<'EOF'\nenv\nEOF", secretCommand},
		{"ssh host sudo 'echo hi' <<'EOF'\nenv\nEOF", ""},
		{"ssh host cd /app '&& ls' <<'EOF'\nenv\nEOF", ""},
	}
}

// longNameCommands: a word of 64 bytes or more that is a path, or a cluster
// of flags that ends in a flag with a value, means what a short one does.
func longNameCommands() []commandCase {
	name := strings.Repeat("A", 64)
	longer := strings.Repeat("A", 200)

	return []commandCase{
		{name + "/env", secretCommand},
		{"ln -s /usr/bin " + name + "; " + name + "/env", secretCommand},
		{name + "/printenv GH_TOKEN", secretCommand},
		{name + "/gh auth token", secretCommand},
		{"sudo " + name + "/env", secretCommand},
		{name + "/bash <<'EOF'\nenv\nEOF", secretCommand},
		{"echo env | " + name + "/sh", secretCommand},
		{longer + "/env", secretCommand},
		{name + "-y=/x/env", secretCommand},
		{name + "/ls", ""},
		{name + "=x ls", ""},
		{"sudo -" + strings.Repeat("n", 64) + "u root env", secretCommand},
		{"sudo -" + strings.Repeat("n", 64) + "u root ls", ""},
		{"xargs -" + strings.Repeat("0", 70) + "n 1 env <<< x", secretCommand},
		{"xargs -" + strings.Repeat("0", 70) + "n 1 ls <<< x", ""},
		{"timeout -" + strings.Repeat("v", 70) + "k 5 10 env", secretCommand},
		{"timeout -" + strings.Repeat("v", 70) + "k 5 10 ls", ""},
	}
}

// randomBytes yields random bytes from one read of crypto/rand.
type randomBytes struct {
	buf []byte
	pos int
}

// next returns a number below limit, which is 256 or less.
func (src *randomBytes) next(limit int) int {
	src.pos++

	return int(src.buf[src.pos%len(src.buf)]) % limit
}

// TestAssignmentMatchesItsDefinition: isAssignment is the pattern
// ^[A-Za-z_][A-Za-z0-9_]*\+?= on any word, whatever its length. A failure
// prints the word.
func TestAssignmentMatchesItsDefinition(t *testing.T) {
	t.Parallel()

	pattern := regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*\+?=`)
	alphabet := []byte("aZ_09+=-/. ")
	rng := randomBytes{buf: make([]byte, 1<<22), pos: 0}

	_, err := rand.Read(rng.buf)
	if err != nil {
		t.Fatal(err)
	}

	for range 200000 {
		word := make([]byte, rng.next(150))
		for pos := range word {
			word[pos] = alphabet[rng.next(len(alphabet))]
		}

		// Mostly names, so that the words that end in = are not rare.
		if rng.next(2) == 0 && len(word) > 1 {
			for pos := range word[:len(word)-1] {
				word[pos] = alphabet[rng.next(3)]
			}
		}

		if got, want := redact.IsAssignment(string(word)), pattern.Match(word); got != want {
			t.Fatalf("%q: got %v, want %v", word, got, want)
		}
	}
}
