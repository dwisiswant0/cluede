package redact

import (
	"slices"

	"github.com/zricethezav/gitleaks/v8/config"                //nolint:depguard // gitleaks is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
	gitleaksregexp "github.com/zricethezav/gitleaks/v8/regexp" //nolint:depguard // gitleaks is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

const (
	// brokenPlaceholder is an entry of gitleaks v8.30.1's global allowlist,
	// meant to skip secrets that are just true, false or null. | binds looser
	// than ^ and $, so it means "starts with true", "contains false" or "ends
	// with null", and drops real secrets that happen to have such a substring
	// (https://github.com/gitleaks/gitleaks/issues/2293, open).
	brokenPlaceholder = `(?i)^true|false|null$`
	fixedPlaceholder  = `(?i)^(?:true|false|null)$`
)

// fixPlaceholderAllowlist replaces each global allowlist of cfg that holds
// brokenPlaceholder with a copy that holds fixedPlaceholder. Editing the
// Regexes slice is not enough: Validate has already joined them into a
// private pattern, so the copy is rebuilt and validated. When a gitleaks
// release fixes the entry, nothing matches and this does nothing.
func fixPlaceholderAllowlist(cfg *config.Config) error {
	fixed := gitleaksregexp.MustCompile(fixedPlaceholder)

	for pos, old := range cfg.Allowlists {
		regexes := slices.Clone(old.Regexes)
		changed := false

		for i, re := range regexes {
			if re.String() == brokenPlaceholder {
				regexes[i] = fixed
				changed = true
			}
		}

		if !changed {
			continue
		}

		replacement := &config.Allowlist{
			Description:    old.Description,
			MatchCondition: old.MatchCondition,
			Commits:        old.Commits,
			Paths:          old.Paths,
			RegexTarget:    old.RegexTarget,
			Regexes:        regexes,
			StopWords:      old.StopWords,
		}

		err := replacement.Validate()
		if err != nil {
			return err //nolint:wrapcheck // the error already names the allowlist check that failed
		}

		cfg.Allowlists[pos] = replacement
	}

	return nil
}
