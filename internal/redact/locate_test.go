package redact_test

import (
	"slices"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/redact" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// craftedSecrets returns count secrets of distinct lengths whose first eight
// bytes are rotations of one unit. Every one is the unit repeated with a
// different last byte, so a text made of the unit probes at every position
// and matches none of them.
func craftedSecrets(count int) map[string]string {
	const unit = "abcdefgh"

	secrets := make(map[string]string, count)

	for pos := range count {
		rotation := pos % len(unit)
		body := strings.Repeat(unit[rotation:]+unit[:rotation], 32)[:40+pos]
		secrets[body+"Z"] = "crafted"
	}

	return secrets
}

func TestLocateSecretsFindsEveryOccurrence(t *testing.T) {
	t.Parallel()

	secrets := craftedSecrets(137)
	secrets["short-secret-1"] = "short"
	secrets["short-secret-12"] = "overlapping"

	planted := "xx short-secret-12 yy short-secret-1 " + slices.Sorted(func(yield func(string) bool) {
		for secret := range secrets {
			if strings.HasPrefix(secret, "abcdefgh") && !yield(secret) {
				return
			}
		}
	})[0]
	text := strings.Repeat("abcdefgh", 500) + planted + strings.Repeat("abcdefgh", 500) + " short-secret-12"

	var want []redact.Span

	for secret, rule := range secrets {
		for from := 0; ; {
			index := strings.Index(text[from:], secret)
			if index < 0 {
				break
			}

			want = append(want, redact.Span{Start: from + index, End: from + index + len(secret), Rule: rule})
			from += index + 1
		}
	}

	got := redact.LocateSecrets(text, secrets)

	less := func(a, b redact.Span) int {
		if a.Start != b.Start {
			return a.Start - b.Start
		}

		return a.End - b.End
	}

	slices.SortFunc(want, less)
	slices.SortFunc(got, less)

	if !slices.Equal(got, want) || len(want) < 4 {
		t.Errorf("got %d spans, want %d: %v vs %v", len(got), len(want), got, want)
	}
}

// BenchmarkLocateSecretsCrafted pins the cost of many secrets that all
// probe at every position of the text: it must stay near the cost of one
// scan, about 0.2 s per MiB, not grow with the number of distinct lengths.
func BenchmarkLocateSecretsCrafted(b *testing.B) {
	secrets := craftedSecrets(137)
	text := strings.Repeat("abcdefgh", 1<<17) // 1 MiB

	b.SetBytes(int64(len(text)))

	for b.Loop() {
		if got := redact.LocateSecrets(text, secrets); len(got) != 0 {
			b.Fatalf("found %d spans in text that holds no secret", len(got))
		}
	}
}
