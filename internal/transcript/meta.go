package transcript

import (
	"maps"
	"slices"
	"time"
)

// SessionMeta is the deterministic, per-session summary that the parser
// accumulates. Directory names are lossy, so cwd and branch come from the
// records themselves.
type SessionMeta struct {
	Title        string   // the last ai-title
	PRURLs       []string // pr-link URLs, first-seen order
	ParentID     string   // first derived-from session other than this one
	FirstPrompt  string
	FilesTouched []string // Edit, Write and Read paths, first-seen order
	// CWD and GitBranch are the first values seen on a conversation record.
	CWD       string
	GitBranch string
	// StartedAt and EndedAt are the minimum and maximum conversation-record
	// timestamp, zero when none was valid.
	StartedAt time.Time
	EndedAt   time.Time
	NPrompts  int // records that held at least one prompt
	NEvents   int // events emitted, including copies of records seen in other files
	// CWDFirstSeen maps each distinct cwd to the earliest timestamp of a
	// conversation record that carried it. Isolation routing needs it.
	CWDFirstSeen map[string]time.Time
}

// Merge folds the metadata of a later increment of the same file into m.
// Scalars that the first record decides keep m's value; the title takes the
// later one; counts add up and the time ranges widen.
func (m *SessionMeta) Merge(later SessionMeta) {
	if later.Title != "" {
		m.Title = later.Title
	}

	for _, u := range later.PRURLs {
		m.PRURLs = addUnique(m.PRURLs, u)
	}

	for _, f := range later.FilesTouched {
		m.FilesTouched = addUnique(m.FilesTouched, f)
	}

	m.ParentID = cmpFirst(m.ParentID, later.ParentID)
	m.FirstPrompt = cmpFirst(m.FirstPrompt, later.FirstPrompt)
	m.CWD = cmpFirst(m.CWD, later.CWD)
	m.GitBranch = cmpFirst(m.GitBranch, later.GitBranch)
	m.StartedAt = earliest(m.StartedAt, later.StartedAt)
	m.EndedAt = latest(m.EndedAt, later.EndedAt)
	m.NPrompts += later.NPrompts
	m.NEvents += later.NEvents

	for cwd, seen := range later.CWDFirstSeen {
		m.noteCWD(cwd, seen)
	}
}

// noteCWD records seen as the cwd's first timestamp if it is the earliest.
func (m *SessionMeta) noteCWD(cwd string, seen time.Time) {
	if m.CWDFirstSeen == nil {
		m.CWDFirstSeen = map[string]time.Time{}
	}

	m.CWDFirstSeen[cwd] = earliest(m.CWDFirstSeen[cwd], seen)
}

func (m *SessionMeta) clone() SessionMeta {
	dup := *m
	dup.PRURLs = slices.Clone(m.PRURLs)
	dup.FilesTouched = slices.Clone(m.FilesTouched)
	dup.CWDFirstSeen = maps.Clone(m.CWDFirstSeen)

	return dup
}

func cmpFirst(a, b string) string {
	if a != "" {
		return a
	}

	return b
}

// addUnique appends s unless it is empty or already present.
func addUnique(list []string, s string) []string {
	if s == "" || slices.Contains(list, s) {
		return list
	}

	return append(list, s)
}

// earliest and latest treat the zero time as "unset".
func earliest(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}

	return a
}

func latest(a, b time.Time) time.Time {
	if a.IsZero() || b.After(a) {
		return b
	}

	return a
}
