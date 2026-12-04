package store_test

import (
	"bytes"
	"errors"
	"io/fs"
	"path/filepath"
	"testing"

	"go.dw1.io/cluede/internal/store" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const (
	isoCanary  = "zq9canaryiso7k2m"
	projectISO = "/work/iso"
)

// isoFixture builds a shared index and an isolated one holding isoCanary,
// and closes both so the files on disk are the whole truth.
func isoFixture(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	mainPath, isoPath := filepath.Join(dir, "index.main.db"), filepath.Join(dir, "index.iso-x.db")

	mainW, err := store.OpenWriter(mainPath)
	if err != nil {
		t.Fatal(err)
	}

	isoW, err := store.OpenWriter(isoPath)
	if err != nil {
		t.Fatal(err)
	}

	public := sess("M1", projectA)
	public.Title = "public title"
	seed(t, mainW, public, ev("M1", "m1", kindReply, "ordinary public text", 1))

	secret := sess("I1", projectISO)
	secret.Title = "title " + isoCanary
	secret.FilesTouched = []string{projectISO + "/" + isoCanary}
	seed(t, isoW, secret, ev("I1", "i1", kindPrompt, "secret plan "+isoCanary, 2))
	seed(t, isoW, subagent("I2", "I1", projectISO), ev("I2", "i2", kindReply, "subagent saw "+isoCanary, 3))

	var state store.FileState

	state.Path, state.RootID = "/src/"+isoCanary+".jsonl", "I1"

	err = isoW.SetFile(state)
	if err != nil {
		t.Fatal(err)
	}

	for _, wtr := range []*store.Writer{mainW, isoW} {
		err = wtr.Close()
		if err != nil {
			t.Fatal(err)
		}
	}

	return mainPath, isoPath
}

func TestIsolatedRowsReachableInsideTheProject(t *testing.T) {
	t.Parallel()

	mainPath, isoPath := isoFixture(t)
	rdr := openReader(t, mainPath, isoPath, projectISO)

	if !rdr.Isolated() {
		t.Error("an existing isolated file is not reported as attached")
	}

	if res := search(t, rdr, forQuery(isoCanary)); len(res.Hits) != 2 {
		t.Errorf("search: %+v", res.Hits)
	}

	// Merged with the shared index under project "*".
	if res := search(t, rdr, inProject("public OR "+isoCanary, store.AllProjects)); len(res.Hits) != 3 {
		t.Errorf("merged search: %d hits", len(res.Hits))
	}

	list, err := rdr.List(bg(), listAll())
	if err != nil || len(list.Sessions) != 3 {
		t.Errorf("merged list: %+v, %v", list, err)
	}

	read, err := rdr.Read(bg(), readSession("I1"))
	if err != nil || len(read.Rows) != 1 || read.Rows[0].UUID != "i1" {
		t.Errorf("read: %+v, %v", read, err)
	}

	res := query(t, rdr, `SELECT count(*) FROM iso.events WHERE text LIKE '%`+isoCanary+`%'`)
	if res.Rows[0][0].Text != "2" {
		t.Errorf("query iso.events: %+v", res)
	}
}

func TestIsolatedRowsUnreachableOutsideTheProject(t *testing.T) {
	t.Parallel()

	mainPath, _ := isoFixture(t)
	rdr := openReader(t, mainPath, "", projectA)

	if res := search(t, rdr, inProject(isoCanary, store.AllProjects)); len(res.Hits) != 0 {
		t.Errorf("search *: %+v", res.Hits)
	}

	// An explicit session id doesn't reach it either.
	for _, session := range []string{"I1", "I2"} {
		if res := search(t, rdr, forSession(isoCanary, session)); len(res.Hits) != 0 {
			t.Errorf("search session %s: %+v", session, res.Hits)
		}

		_, err := rdr.Read(bg(), readSession(session))
		if !errors.Is(err, store.ErrNotFound) {
			t.Errorf("read session %s: err = %v, want ErrNotFound", session, err)
		}
	}

	list, err := rdr.List(bg(), listAll())
	if err != nil || len(list.Sessions) != 1 || list.Sessions[0].ID != "M1" {
		t.Errorf("list *: %+v, %v", list, err)
	}
}

// TestIsolatedRowsUnreachableByArbitrarySQL covers the sessions_query path: the
// attached schema doesn't exist for another project's reader and nothing can
// attach it.
func TestIsolatedRowsUnreachableByArbitrarySQL(t *testing.T) {
	t.Parallel()

	mainPath, isoPath := isoFixture(t)
	rdr := openReader(t, mainPath, "", projectA)

	// Arbitrary SQL over every visible table finds nothing.
	for _, sql := range []string{
		`SELECT count(*) FROM events WHERE text LIKE '%` + isoCanary + `%'`,
		`SELECT count(*) FROM sessions WHERE title || files_touched LIKE '%` + isoCanary + `%'`,
		`SELECT count(*) FROM events_fts WHERE events_fts MATCH '` + isoCanary + `'`,
	} {
		if res := query(t, rdr, sql); res.Rows[0][0].Text != "0" {
			t.Errorf("%s: %+v", sql, res.Rows)
		}
	}

	// The attached schema doesn't exist, and nothing can attach it.
	for _, sql := range []string{
		`SELECT * FROM iso.events`,
		`SELECT * FROM iso.sessions`,
		`ATTACH 'file:` + isoPath + `?mode=ro' AS iso`,
		`SELECT * FROM pragma_database_list`,
	} {
		_, err := rdr.Query(bg(), sql)
		if err == nil {
			t.Errorf("not rejected: %s", sql)
		}
	}
}

func TestSharedFileNeverHoldsIsolatedBytes(t *testing.T) {
	t.Parallel()

	mainPath, isoPath := isoFixture(t)

	for _, suffix := range sidecars() {
		data, found := readIndexFile(t, mainPath+suffix)
		if found && bytes.Contains(data, []byte(isoCanary)) {
			t.Errorf("shared index%s contains the canary", suffix)
		}
	}

	data, found := readIndexFile(t, isoPath)
	if !found || !bytes.Contains(data, []byte(isoCanary)) {
		t.Error("isolated file should hold the canary")
	}
}

func TestMissingIsolatedFileIsAnEmptyCompartment(t *testing.T) {
	t.Parallel()

	mainPath, _ := isoFixture(t)
	rdr := openReader(t, mainPath, filepath.Join(filepath.Dir(mainPath), "index.iso-none.db"), projectISO)

	list, err := rdr.List(bg(), listAll())
	if err != nil || len(list.Sessions) != 1 {
		t.Errorf("list: %+v, %v", list, err)
	}

	if rdr.Isolated() {
		t.Error("a missing isolated file is reported as attached")
	}
}

func TestOpenReaderMissingIndex(t *testing.T) {
	t.Parallel()

	_, err := store.OpenReader(filepath.Join(t.TempDir(), "nope.db"), "", projectP)
	if !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("err = %v, want fs.ErrNotExist", err)
	}
}
