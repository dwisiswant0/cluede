package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/ncruces/go-sqlite3" //nolint:depguard // github.com/ncruces/go-sqlite3 is a required dependency; depguard has no allow-list configured and the repo adds no golangci config
)

// AllProjects is the project parameter that disables the project filter. It
// reaches every project in the files the reader holds, not other compartments.
const AllProjects = "*"

// ErrBadTime reports a since or until value that is neither RFC 3339 nor a
// YYYY-MM-DD date.
var ErrBadTime = errors.New("store: invalid time, want RFC 3339 or YYYY-MM-DD")

// normTime converts a since or until value to the stored timestamp format, so
// the text comparison in SQL is a time comparison. A date means midnight UTC.
func normTime(str string) (string, error) {
	if str == "" {
		return "", nil
	}

	for _, layout := range []string{time.RFC3339Nano, time.DateOnly} {
		parsed, err := time.Parse(layout, str)
		if err == nil {
			return parsed.UTC().Format(tsLayout), nil
		}
	}

	return "", fmt.Errorf("%w: %q", ErrBadTime, str)
}

// clauses accumulates the WHERE terms and bound arguments of one statement.
type clauses struct {
	terms []string
	args  []any
}

func (cl *clauses) add(term string, args ...any) {
	cl.terms = append(cl.terms, term)
	cl.args = append(cl.args, args...)
}

// where returns " AND t1 AND t2" or "" for appending to an existing WHERE.
func (cl *clauses) where() string {
	if len(cl.terms) == 0 {
		return ""
	}

	return " AND " + strings.Join(cl.terms, " AND ")
}

// timeRange adds "sinceCol >= since" and "untilCol < until"; empty values
// add nothing. Both bounds are normalized to the stored timestamp format.
func (cl *clauses) timeRange(sinceCol, untilCol, since, until string) error {
	lower, err := normTime(since)
	if err != nil {
		return err
	}

	upper, err := normTime(until)
	if err != nil {
		return err
	}

	if lower != "" {
		cl.add(sinceCol+" >= ?", lower)
	}

	if upper != "" {
		cl.add(untilCol+" < ?", upper)
	}

	return nil
}

// projectClause adds the project filter for the parameter value project, on
// the sessions alias s, and returns the scope label to echo. "" means the
// caller's current project, matched exactly. "*" means no filter. Anything
// else is a project path or a substring of one.
func (r *Reader) projectClause(filter *clauses, project string) string {
	switch {
	case project == "" && r.project == "", project == AllProjects:
		return AllProjects
	case project == "":
		filter.add("s.project = ?", r.project)

		return r.project
	default:
		filter.add("instr(s.project, ?) > 0", project)

		return project
	}
}

// interrupted maps an SQLite interrupt to the caller's context error when the
// caller cancelled, or to [ErrQueryTimeout] when the deadline passed.
func interrupted(ctx context.Context, err error) error {
	if !errors.Is(err, sqlite3.INTERRUPT) {
		return err
	}

	if errors.Is(context.Cause(ctx), context.Canceled) {
		return fmt.Errorf("store: %w", context.Canceled)
	}

	return ErrQueryTimeout
}

// clampLimit applies the default for 0 and the maximum for large values.
func clampLimit(val, def, maxVal int) int {
	if val <= 0 {
		return def
	}

	return min(val, maxVal)
}
