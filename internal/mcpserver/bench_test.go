package mcpserver_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/config" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/ingest" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
	"go.dw1.io/cluede/internal/store"  //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const (
	benchSessions  = 1_000
	benchPerSess   = 100
	benchWords     = 11
	benchProject   = "/work/pub"
	benchEventKind = "reply"
)

// buildIndex fills the shared index of a new home with benchSessions *
// benchPerSess events, the size of a heavy user's history, and returns the
// home.
func buildIndex(tb testing.TB, cfg config.Config) string {
	tb.Helper()

	home := tb.TempDir()

	path, err := store.IndexPath(home, ingest.Stamp(), "")
	if err != nil {
		tb.Fatal(err)
	}

	writer, err := store.OpenWriter(path)
	if err != nil {
		tb.Fatal(err)
	}

	defer func() { _ = writer.Close() }()

	text := strings.Repeat("lorem ipsum dolor sit amet ", benchWords)
	base := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	for sess := range benchSessions {
		sid := fmt.Sprintf("%08x-0000-4000-8000-000000000000", sess)

		events := make([]store.Event, benchPerSess)
		for idx := range events {
			events[idx] = store.Event{
				SessionID: sid, UUID: fmt.Sprintf("%08x-%04x-4000-8000-000000000000", sess, idx), Block: 0,
				Parts: []string{fmt.Sprintf("%s %d", text, idx)}, ParentUUID: "",
				TS: base.Add(time.Duration(idx) * time.Second), Kind: benchEventKind, Tool: "", ToolUseID: "",
				ToolPath: "", ToolCommand: "", ToolResultRule: "",
			}
		}

		err = writer.Update(func() error {
			_, insertErr := writer.InsertEvents(events)
			if insertErr != nil {
				return fmt.Errorf("insert: %w", insertErr)
			}

			return writer.UpsertSession(store.Session{
				ID: sid, RootID: sid, Kind: "main", ParentID: "", ToolUseID: "", Cwd: benchProject, CwdAt: base,
				GitBranch: "", GitBranchAt: time.Time{}, Project: benchProject, Title: "", AgentType: "",
				Description: "", FilesTouched: nil, PRURLs: nil,
			})
		})
		if err != nil {
			tb.Fatal(err)
		}
	}

	err = writer.SetMeta(store.MetaIsolationHash, cfg.IsolationHash())
	if err != nil {
		tb.Fatal(err)
	}

	return home
}

// BenchmarkOpenReader is the cost the server pays per tool call to resolve,
// open and close a reader, alone and with the first search on it. The reused
// case is what a cached reader would cost, for comparison. The index holds
// 100 000 events.
func BenchmarkOpenReader(b *testing.B) {
	cfg := config.Config{Isolate: nil}
	home := buildIndex(b, cfg)

	// "42" matches the one event of each session whose index is 42: about a
	// thousand hits, the size of a typical query.
	search := store.SearchParams{
		Query: "42", Project: "", Session: "", Since: "", Until: "", Kinds: nil, ExcludeSubagents: false, Limit: 20,
	}

	open := func(b *testing.B) *store.Reader {
		b.Helper()

		paths, err := ingest.ResolveReader(home, cfg, benchProject)
		if err != nil {
			b.Fatal(err)
		}

		rdr, err := store.OpenReader(paths.Shared, paths.Isolated, benchProject)
		if err != nil {
			b.Fatal(err)
		}

		return rdr
	}

	b.Run("open", func(b *testing.B) {
		for b.Loop() {
			err := open(b).Close()
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("open+search", func(b *testing.B) {
		for b.Loop() {
			rdr := open(b)

			_, err := rdr.Search(b.Context(), search)
			if err != nil {
				b.Fatal(err)
			}

			err = rdr.Close()
			if err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("reused+search", func(b *testing.B) {
		rdr := open(b)

		defer func() { _ = rdr.Close() }()

		for b.Loop() {
			_, err := rdr.Search(b.Context(), search)
			if err != nil {
				b.Fatal(err)
			}
		}
	})
}
