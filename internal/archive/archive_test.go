package archive_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.dw1.io/cluede/internal/archive" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

const (
	sidA = "11111111-1111-1111-1111-111111111111"
	sidB = "11111111-1111-1111-1111-111111111112" // shares a 35-byte prefix with sidA
	proj = "-tmp-proj"
)

// genFile is the archive-relative name of generation gen of rel.
func genFile(rel string, gen int) string {
	return fmt.Sprintf("%s.g%d.gz", rel, gen)
}

// mainRel is the session transcript most tests work on.
const mainRel = proj + "/" + sidA + ".jsonl"

// crashBase is what the archive holds before a simulated crash.
const crashBase = "a-0\na-1\n"

// fixture is a source tree and an archive in a temp dir. Every source file
// written through it gets the mtime epoch.
type fixture struct {
	t      *testing.T
	srcDir string
	arcDir string
	a      *archive.Archive
	epoch  time.Time
	// idle is a clock far enough past epoch that every source counts as idle.
	idle time.Time
	// busy is a clock at which a source last modified at epoch is still active.
	busy time.Time
}

func newFixture(t *testing.T) *fixture {
	t.Helper()

	base := t.TempDir()
	srcDir := filepath.Join(base, "projects")
	arcDir := filepath.Join(base, "archive")

	err := os.Mkdir(srcDir, 0o700)
	if err != nil {
		t.Fatal(err)
	}

	arch, err := archive.New(srcDir, arcDir)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() {
		err := arch.Close()
		if err != nil {
			t.Error(err)
		}
	})

	epoch := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)

	return &fixture{
		t: t, srcDir: srcDir, arcDir: arcDir, a: arch,
		epoch: epoch,
		idle:  epoch.Add(archive.IdleAfter + time.Second),
		busy:  epoch.Add(time.Minute),
	}
}

// write replaces the source file rel and pins its mtime to epoch.
func (fix *fixture) write(rel, data string) {
	fix.t.Helper()

	name := filepath.Join(fix.srcDir, filepath.FromSlash(rel))

	err := os.MkdirAll(filepath.Dir(name), 0o700)
	if err != nil {
		fix.t.Fatal(err)
	}

	err = os.WriteFile(name, []byte(data), 0o600)
	if err != nil {
		fix.t.Fatal(err)
	}

	fix.touch(rel, fix.epoch)
}

// appendMain appends to mainRel and resets its mtime to epoch.
func (fix *fixture) appendMain(data string) {
	fix.t.Helper()

	appendFile(fix.t, filepath.Join(fix.srcDir, filepath.FromSlash(mainRel)), []byte(data))
	fix.touch(mainRel, fix.epoch)
}

func (fix *fixture) touch(rel string, mtime time.Time) {
	fix.t.Helper()

	err := os.Chtimes(filepath.Join(fix.srcDir, filepath.FromSlash(rel)), mtime, mtime)
	if err != nil {
		fix.t.Fatal(err)
	}
}

func (fix *fixture) sync(rel string, now time.Time) archive.Result {
	fix.t.Helper()

	res, err := fix.a.Sync(rel, now)
	if err != nil {
		fix.t.Fatalf("Sync(%s): %v", rel, err)
	}

	return res
}

func (fix *fixture) arcPath(name string) string {
	return filepath.Join(fix.arcDir, filepath.FromSlash(name))
}

// raw returns the compressed bytes of an archive file, by archive-relative name.
func (fix *fixture) raw(name string) []byte {
	fix.t.Helper()

	data, err := os.ReadFile(fix.arcPath(name))
	if err != nil {
		fix.t.Fatal(err)
	}

	return data
}

// content returns the decompressed bytes of generation gen of rel.
func (fix *fixture) content(rel string, gen int) string {
	fix.t.Helper()

	reader, err := fix.a.Open(rel, gen)
	if err != nil {
		fix.t.Fatal(err)
	}

	data, err := io.ReadAll(reader)
	if err != nil {
		fix.t.Fatal(err)
	}

	err = reader.Close()
	if err != nil {
		fix.t.Fatal(err)
	}

	return string(data)
}

// purged reports IsPurged, failing the test on an error.
func (fix *fixture) purged(sid string) bool {
	fix.t.Helper()

	purged, err := fix.a.IsPurged(sid)
	if err != nil {
		fix.t.Fatal(err)
	}

	return purged
}

// expect syncs rel and fails unless it reports action and generation gen.
func (fix *fixture) expect(rel string, now time.Time, action archive.Action, gen int) {
	fix.t.Helper()

	res := fix.sync(rel, now)
	if res.Action != action || res.Gen != gen {
		fix.t.Fatalf("Sync(%s) = %+v, want action %d, generation %d", rel, res, action, gen)
	}
}

// expectAction is expect for callers that do not care about the generation.
func (fix *fixture) expectAction(rel string, now time.Time, action archive.Action) {
	fix.t.Helper()

	if res := fix.sync(rel, now); res.Action != action {
		fix.t.Fatalf("Sync(%s) = %+v, want action %d", rel, res, action)
	}
}

// wantContent fails unless generation gen of rel decompresses to want.
func (fix *fixture) wantContent(rel string, gen int, want string) {
	fix.t.Helper()

	if got := fix.content(rel, gen); got != want {
		fix.t.Fatalf("%s generation %d = %q, want %q", rel, gen, got, want)
	}
}

//nolint:tagliatelle // mirrors the frozen on-disk sidecar format, which uses snake_case
type sidecar struct {
	Gen          int    `json:"gen"`
	SrcLen       int64  `json:"src_len"`
	GzLen        int64  `json:"gz_len"`
	PrefixSHA256 string `json:"prefix_sha256"`
	SrcMtime     int64  `json:"src_mtime"`
}

func (fix *fixture) sidecar(rel string) sidecar {
	fix.t.Helper()

	var current sidecar

	err := json.Unmarshal(fix.raw(rel+".json"), &current)
	if err != nil {
		fix.t.Fatal(err)
	}

	return current
}

func (fix *fixture) gens(rel string) []int {
	fix.t.Helper()

	gens, err := fix.a.Generations(rel)
	if err != nil {
		fix.t.Fatal(err)
	}

	return gens
}

// archiveFiles lists every regular file under the archive root, slash-separated.
func (fix *fixture) archiveFiles() []string {
	fix.t.Helper()

	var files []string

	err := filepath.WalkDir(fix.arcDir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		rel, err := filepath.Rel(fix.arcDir, name)
		if err != nil {
			return fmt.Errorf("rel: %w", err)
		}

		files = append(files, filepath.ToSlash(rel))

		return nil
	})
	if err != nil {
		fix.t.Fatal(err)
	}

	slices.Sort(files)

	return files
}

// lines returns n numbered lines starting with prefix.
func lines(prefix string, count int) string {
	var builder strings.Builder

	for i := range count {
		builder.WriteString(prefix + strconv.Itoa(i) + "\n")
	}

	return builder.String()
}

func gzMember(t *testing.T, data string) []byte {
	t.Helper()

	var buf bytes.Buffer

	gzw := gzip.NewWriter(&buf)

	_, err := gzw.Write([]byte(data))
	if err != nil {
		t.Fatal(err)
	}

	err = gzw.Close()
	if err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

// members counts the gzip members in raw.
func members(t *testing.T, raw []byte) int {
	t.Helper()

	src := bytes.NewReader(raw)

	gzr, err := gzip.NewReader(src)
	if err != nil {
		t.Fatal(err)
	}

	gzr.Multistream(false)

	count := 1

	for {
		_, err = io.ReadAll(io.LimitReader(gzr, 1<<20))
		if err != nil {
			t.Fatal(err)
		}

		err = gzr.Reset(src)
		if errors.Is(err, io.EOF) {
			return count
		} else if err != nil {
			t.Fatal(err)
		}

		gzr.Multistream(false)

		count++
	}
}

func appendFile(t *testing.T, name string, data []byte) {
	t.Helper()

	old, err := os.ReadFile(name) //nolint:gosec // test file under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}

	err = os.WriteFile(name, append(old, data...), 0o600) //nolint:gosec // test file under t.TempDir()
	if err != nil {
		t.Fatal(err)
	}
}

func TestAppend(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/" + sidA + ".jsonl"
	src := lines("one-", 3)

	fix.write(rel, src)

	fix.expect(rel, fix.idle, archive.ActionNewGeneration, 1)

	src += lines("two-", 2)
	fix.appendMain(lines("two-", 2))

	fix.expect(rel, fix.idle, archive.ActionAppended, 1)

	src += lines("three-", 4)
	fix.appendMain(lines("three-", 4))
	fix.sync(rel, fix.idle)

	fix.wantContent(rel, 1, src)

	if n := members(t, fix.raw(genFile(rel, 1))); n != 3 {
		t.Fatalf("gzip members = %d, want 3", n)
	}

	sc := fix.sidecar(rel)
	if sc.Gen != 1 || sc.SrcLen != int64(len(src)) || sc.GzLen != int64(len(fix.raw(genFile(rel, 1)))) {
		t.Fatalf("sidecar = %+v for %d source bytes", sc, len(src))
	}

	fix.expectAction(rel, fix.idle, archive.ActionUnchanged)
}

func TestPartialLastLineWaits(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/" + sidA + ".jsonl"

	fix.write(rel, "a\nb\npart")
	fix.sync(rel, fix.idle)

	fix.wantContent(rel, 1, "a\nb\n")

	if sc := fix.sidecar(rel); sc.SrcLen != 4 {
		t.Fatalf("src_len = %d, want 4", sc.SrcLen)
	}

	fix.appendMain("ial\nnext")
	fix.sync(rel, fix.idle)

	fix.wantContent(rel, 1, "a\nb\npartial\n")

	// A file with no newline at all has nothing to archive.
	noNL := proj + "/" + sidB + ".jsonl"
	fix.write(noNL, "no newline yet")

	fix.expect(noNL, fix.idle, archive.ActionUnchanged, 0)

	if g := fix.gens(noNL); len(g) != 0 {
		t.Fatalf("generations = %v, want none", g)
	}
}

func TestTailWithoutNewlineIsNotPending(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)

	fix.write(mainRel, "a\n")
	fix.expect(mainRel, fix.idle, archive.ActionNewGeneration, 1)

	// Half a line arrives: nothing complete to archive, with or without idle.
	fix.appendMain("par")
	fix.touch(mainRel, fix.epoch.Add(time.Second))
	fix.expect(mainRel, fix.busy, archive.ActionUnchanged, 1)
	fix.expect(mainRel, fix.idle, archive.ActionUnchanged, 1)

	// The idle pass verified the prefix and recorded the new mtime, so the
	// next pass is the cheap no-op.
	if got := fix.sidecar(mainRel).SrcMtime; got != fix.epoch.Add(time.Second).UnixNano() {
		t.Fatalf("src_mtime = %d, want the touched mtime", got)
	}

	fix.wantContent(mainRel, 1, "a\n")
}

func TestThresholds(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/" + sidA + ".jsonl"

	fix.write(rel, lines("a-", 5))

	fix.expectAction(rel, fix.busy, archive.ActionDeferred)

	if files := fix.archiveFiles(); len(files) != 0 {
		t.Fatalf("archive files before idle = %v, want none", files)
	}

	fix.expectAction(rel, fix.epoch.Add(archive.IdleAfter-time.Nanosecond), archive.ActionDeferred)

	fix.expectAction(rel, fix.idle, archive.ActionNewGeneration)

	// An active file with a small tail is deferred again.
	fix.appendMain(lines("b-", 5))

	fix.expectAction(rel, fix.busy, archive.ActionDeferred)

	fix.wantContent(rel, 1, lines("a-", 5))

	// An active file whose pending range reaches the threshold is archived.
	big := strings.Repeat("x", 1023) + "\n"
	fix.appendMain(strings.Repeat(big, archive.PendingThreshold/len(big)))

	fix.expectAction(rel, fix.busy, archive.ActionAppended)
}

func TestChangedPrefixStartsNewGeneration(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/" + sidA + ".jsonl"
	first := lines("old-", 4)

	fix.write(rel, first)
	fix.sync(rel, fix.idle)

	gen1 := fix.raw(genFile(rel, 1))

	// Same length, different bytes, then more lines: only the full-prefix hash
	// can tell this from an append.
	second := strings.Replace(first, "old-0", "new-0", 1) + lines("more-", 2)
	fix.write(rel, second)

	fix.expect(rel, fix.idle, archive.ActionNewGeneration, 2)

	if !bytes.Equal(fix.raw(genFile(rel, 1)), gen1) {
		t.Fatal("generation 1 file changed")
	}

	fix.wantContent(rel, 1, first)

	fix.wantContent(rel, 2, second)

	if g := fix.gens(rel); !slices.Equal(g, []int{1, 2}) {
		t.Fatalf("generations = %v, want [1 2]", g)
	}

	if sc := fix.sidecar(rel); sc.Gen != 2 || sc.SrcLen != int64(len(second)) {
		t.Fatalf("sidecar = %+v, want generation 2 over %d bytes", sc, len(second))
	}

	// Later appends extend generation 2, not generation 1.
	fix.appendMain("tail\n")

	fix.expect(rel, fix.idle, archive.ActionAppended, 2)

	if !bytes.Equal(fix.raw(genFile(rel, 1)), gen1) {
		t.Fatal("generation 1 file changed after a later append")
	}
}

func TestShrinkStartsNewGeneration(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/" + sidA + ".jsonl"
	full := lines("l-", 6)

	fix.write(rel, full)
	fix.sync(rel, fix.idle)

	// The source now holds only a prefix of what was archived.
	short := lines("l-", 2)
	fix.write(rel, short)

	fix.expect(rel, fix.idle, archive.ActionNewGeneration, 2)

	fix.wantContent(rel, 1, full)

	fix.wantContent(rel, 2, short)
}

func TestMissingOrEmptiedSourceKeepsArchive(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/" + sidA + ".jsonl"
	full := lines("l-", 3)

	fix.write(rel, full)
	fix.sync(rel, fix.idle)

	err := os.Remove(filepath.Join(fix.srcDir, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}

	fix.expectAction(rel, fix.idle, archive.ActionUnchanged)

	fix.write(rel, "")
	fix.sync(rel, fix.idle)

	fix.wantContent(rel, 1, full)

	if g := fix.gens(rel); !slices.Equal(g, []int{1}) {
		t.Fatalf("generations = %v, want [1]", g)
	}
}

// crashed archives crashBase, then simulates a run that appended stray to the
// generation file and died before it wrote the sidecar. It returns the raw
// generation 1 file as the crash left it.
func (fix *fixture) crashed(stray []byte) []byte {
	fix.t.Helper()

	fix.write(mainRel, crashBase)
	fix.expect(mainRel, fix.idle, archive.ActionNewGeneration, 1)
	appendFile(fix.t, fix.arcPath(genFile(mainRel, 1)), stray)

	return fix.raw(genFile(mainRel, 1))
}

// wantNewGenerationKeeping syncs, expects the whole source in generation 2,
// and checks that generation 1 was left byte-identical.
func (fix *fixture) wantNewGenerationKeeping(gen1 []byte, source string) {
	fix.t.Helper()

	fix.expect(mainRel, fix.idle, archive.ActionNewGeneration, 2)

	if !bytes.Equal(fix.raw(genFile(mainRel, 1)), gen1) {
		fix.t.Fatal("generation 1 file changed")
	}

	fix.wantContent(mainRel, 2, source)
}

// A crash after an append but before the sidecar leaves a stray member after
// gz_len. The file is left alone and the source goes into a new generation.
func TestCrashStrayMemberStartsNewGeneration(t *testing.T) {
	t.Parallel()

	const ghost = "ghost-1\nghost-2\n"

	fix := newFixture(t)
	gen1 := fix.crashed(gzMember(t, ghost))
	source := crashBase + ghost + lines("b-", 2)

	fix.appendMain(ghost + lines("b-", 2))
	fix.wantNewGenerationKeeping(gen1, source)

	// Generation 1 still decodes to everything the crashed run had archived,
	// and together the generations hold every source byte.
	fix.wantContent(mainRel, 1, crashBase+ghost)

	if all := fix.content(mainRel, 1) + fix.content(mainRel, 2); !strings.Contains(all, source) {
		t.Fatalf("generations do not contain the source: %q", all)
	}
}

// A torn member after gz_len is handled like a stray one, and Open still
// returns the pre-crash bytes of the old generation without an error.
func TestCrashTornMemberStartsNewGeneration(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	gen1 := fix.crashed(gzMember(t, "ghost-1\nghost-2\n")[:12])
	source := crashBase + lines("b-", 2)

	fix.appendMain(lines("b-", 2))
	fix.wantNewGenerationKeeping(gen1, source)
	fix.wantContent(mainRel, 1, crashBase)
}

// The scenario that rules out truncating the stray tail: the crashed run
// archived a member, then the source shrank below that member's end before the
// next sync. The member's bytes exist only in the archive.
func TestCrashThenSourceShrinksKeepsLostBytes(t *testing.T) {
	t.Parallel()

	const ghost = "ghost-1\nghost-2\n"

	fix := newFixture(t)
	gen1 := fix.crashed(gzMember(t, ghost))

	// The prefix still matches, but the source ends before the ghost member's
	// range does.
	source := crashBase + "ghost-1\n"

	fix.write(mainRel, source)
	fix.wantNewGenerationKeeping(gen1, source)
	fix.wantContent(mainRel, 1, crashBase+ghost)
}

// Cuts a trailing member inside its header, its deflate stream and its trailer.
// Open returns the bytes before the member, plus whatever of the member's
// content decoded before the cut, and no error.
func TestOpenTornTailReturnsEarlierBytes(t *testing.T) {
	t.Parallel()

	ghost := lines("ghost-", 50)
	member := gzMember(t, ghost)

	for name, cut := range map[string]int{"header": 5, "deflate": 14, "trailer": len(member) - 3} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			fix := newFixture(t)

			fix.crashed(member[:cut])

			got := fix.content(mainRel, 1)
			if tail, ok := strings.CutPrefix(got, crashBase); !ok || !strings.HasPrefix(ghost, tail) {
				t.Fatalf("generation 1 = %q, want %q plus a prefix of the torn member", got, crashBase)
			}

			latest, err := fix.a.ReadLatest(mainRel)
			if err != nil || string(latest) != got {
				t.Fatalf("ReadLatest = %q, %v, want %q", latest, err, got)
			}
		})
	}
}

// A complete member with a bad checksum is corruption, not a torn tail.
func TestOpenChecksumErrorStillFails(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)

	fix.write(mainRel, lines("a-", 5))
	fix.expect(mainRel, fix.idle, archive.ActionNewGeneration, 1)

	raw := fix.raw(genFile(mainRel, 1))
	raw[len(raw)-8] ^= 0xff // first byte of the CRC-32 in the member trailer

	err := os.WriteFile(fix.arcPath(genFile(mainRel, 1)), raw, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	reader, err := fix.a.Open(mainRel, 1)
	if err != nil {
		t.Fatal(err)
	}

	_, err = io.ReadAll(reader)
	if !errors.Is(err, gzip.ErrChecksum) {
		t.Fatalf("ReadAll error = %v, want gzip.ErrChecksum", err)
	}

	err = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
}

func TestGzShorterThanSidecarStartsNewGeneration(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/" + sidA + ".jsonl"
	src := lines("a-", 50)

	fix.write(rel, src)
	fix.sync(rel, fix.idle)

	damaged := fix.raw(genFile(rel, 1))[:10]

	err := os.WriteFile(fix.arcPath(genFile(rel, 1)), damaged, 0o600)
	if err != nil {
		t.Fatal(err)
	}

	src += lines("b-", 2)
	fix.appendMain(lines("b-", 2))

	fix.expect(rel, fix.idle, archive.ActionNewGeneration, 2)

	if !bytes.Equal(fix.raw(genFile(rel, 1)), damaged) {
		t.Fatal("the short generation file was modified")
	}

	fix.wantContent(rel, 2, src)
}

func TestUntrustedSidecarStartsNewGeneration(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/" + sidA + ".jsonl"
	src := lines("a-", 3)

	fix.write(rel, src)
	fix.sync(rel, fix.idle)

	err := os.WriteFile(fix.arcPath(rel+".json"), []byte("{not json"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	fix.expect(rel, fix.idle, archive.ActionNewGeneration, 2)

	fix.wantContent(rel, 1, src)
	fix.wantContent(rel, 2, src) // the same bytes again: both generations are intact

	// A generation left by a crash before its sidecar is not reused either.
	err = os.Remove(fix.arcPath(rel + ".json"))
	if err != nil {
		t.Fatal(err)
	}

	if res := fix.sync(rel, fix.idle); res.Gen != 3 {
		t.Fatalf("missing sidecar = %+v, want generation 3", res)
	}
}

func TestNonJSONLWriteOnce(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/" + sidA + "/tool-results/out.txt"

	fix.write(rel, "first")

	// No idle or size rule: the file is copied at once.
	fix.expect(rel, fix.busy, archive.ActionNewGeneration, 1)

	gen1 := fix.raw(genFile(rel, 1))

	fix.expectAction(rel, fix.busy, archive.ActionUnchanged)

	// A new mtime with the same bytes is not a new generation.
	fix.touch(rel, fix.epoch.Add(time.Hour))

	fix.expect(rel, fix.busy, archive.ActionUnchanged, 1)

	if sc := fix.sidecar(rel); sc.SrcMtime != fix.epoch.Add(time.Hour).UnixNano() {
		t.Fatalf("src_mtime = %d, want the new mtime", sc.SrcMtime)
	}

	fix.write(rel, "second, longer")

	fix.expect(rel, fix.busy, archive.ActionNewGeneration, 2)

	if !bytes.Equal(fix.raw(genFile(rel, 1)), gen1) {
		t.Fatal("generation 1 file changed")
	}

	fix.wantContent(rel, 1, "first")
	fix.wantContent(rel, 2, "second, longer")

	latest, err := fix.a.ReadLatest(rel)
	if err != nil || string(latest) != "second, longer" {
		t.Fatalf("ReadLatest = %q, %v", latest, err)
	}

	// Set-aside copies are not append-only: copied whole.
	aside := proj + "/" + sidA + ".jsonl.superseded-1"
	fix.write(aside, "no trailing newline")
	fix.sync(aside, fix.busy)

	fix.wantContent(aside, 1, "no trailing newline")
}

func TestMemoryExcluded(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/memory/notes.md"

	fix.write(rel, "private")

	fix.expectAction(rel, fix.idle, archive.ActionSkipped)

	if files := fix.archiveFiles(); len(files) != 0 {
		t.Fatalf("archive files = %v, want none", files)
	}
}

func TestTombstoneBlocksSync(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	files := []string{
		proj + "/" + sidA + ".jsonl",
		proj + "/" + sidA + ".orphaned-1-x.jsonl",
		proj + "/" + sidA + "/tool-results/t.txt",
		proj + "/" + sidA + "/subagents/agent-1.jsonl",
	}
	other := proj + "/" + sidB + ".jsonl"

	for _, rel := range append(files, other) {
		fix.write(rel, "x\n")
	}

	if fix.purged(sidA) {
		t.Fatal("IsPurged before Purge")
	}

	_, err := fix.a.Purge(sidA)
	if err != nil {
		t.Fatal(err)
	}

	if !fix.purged(sidA) || fix.purged(sidB) {
		t.Fatalf("IsPurged(A) = %v, IsPurged(B) = %v", fix.purged(sidA), fix.purged(sidB))
	}

	for _, rel := range files {
		if res := fix.sync(rel, fix.idle); res.Action != archive.ActionSkipped {
			t.Fatalf("Sync(%s) = %+v, want skipped", rel, res)
		}
	}

	fix.expectAction(other, fix.idle, archive.ActionNewGeneration)

	if got := fix.archiveFiles(); !slices.Equal(got, []string{genFile(other, 1), other + ".json", "purged/" + sidA}) {
		t.Fatalf("archive files = %v", got)
	}
}

// seed writes and archives the files Claude Code keeps for one session in
// project dir: the transcript, both kinds of set-aside copy, a subagent and
// a tool result. It returns their source paths.
func (fix *fixture) seed(dir, sid string) []string {
	fix.t.Helper()

	rels := []string{
		dir + "/" + sid + ".jsonl",
		dir + "/" + sid + ".jsonl.superseded-1700",
		dir + "/" + sid + ".orphaned-1700-ab.jsonl",
		dir + "/" + sid + "/subagents/agent-a1.jsonl",
		dir + "/" + sid + "/subagents/agent-a1.meta.json",
		dir + "/" + sid + "/tool-results/t.txt",
	}

	for _, rel := range rels {
		fix.write(rel, lines("data-", 2))
		fix.sync(rel, fix.idle)
	}

	return rels
}

// archiveFilesOf lists archive files whose name holds sid, tombstone aside.
func (fix *fixture) archiveFilesOf(sid string) []string {
	fix.t.Helper()

	var files []string

	for _, name := range fix.archiveFiles() {
		if strings.Contains(name, sid) && !strings.HasPrefix(name, "purged/") {
			files = append(files, name)
		}
	}

	return files
}

func TestPurgeRemovesExactlyOneSession(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)

	theirs := make([]string, 0, 12)

	for _, dir := range []string{proj, "-tmp-other"} {
		fix.seed(dir, sidA)

		theirs = append(theirs, fix.seed(dir, sidB)...)
	}

	// A second generation of A's transcript, and a file that is no session's.
	fix.write(mainRel, lines("rewritten-", 2))
	fix.sync(mainRel, fix.idle)
	fix.write(proj+"/history.jsonl", lines("h-", 2))
	fix.sync(proj+"/history.jsonl", fix.idle)

	want := fix.archiveFilesOf(sidA)
	if len(want) != 2*6*2+1 { // two projects, six sources, a .gz and a .json each, plus generation 2
		t.Fatalf("setup produced %d files for session A: %v", len(want), want)
	}

	removed, err := fix.a.Purge(sidA)
	if err != nil {
		t.Fatal(err)
	}

	slices.Sort(removed)

	if !slices.Equal(removed, want) {
		t.Fatalf("removed = %v\nwant     %v", removed, want)
	}

	if left := fix.archiveFilesOf(sidA); len(left) != 0 {
		t.Fatalf("session A files survived: %v", left)
	}

	files := fix.archiveFiles()
	if !slices.Contains(files, "purged/"+sidA) || !slices.Contains(files, genFile(proj+"/history.jsonl", 1)) {
		t.Fatalf("tombstone or unrelated file missing from %v", files)
	}

	for _, rel := range theirs {
		fix.wantContent(rel, 1, lines("data-", 2))
	}

	fix.wantPurgeSettled(sidA)
}

// wantPurgeSettled checks that the emptied session directory is gone and
// that purging again finds nothing.
func (fix *fixture) wantPurgeSettled(sid string) {
	fix.t.Helper()

	_, err := os.Stat(fix.arcPath(proj + "/" + sid))
	if !errors.Is(err, fs.ErrNotExist) {
		fix.t.Fatalf("session directory survived: %v", err)
	}

	again, err := fix.a.Purge(sid)
	if err != nil || len(again) != 0 {
		fix.t.Fatalf("second Purge = %v, %v", again, err)
	}
}

func TestPurgeRejectsBadSessionIDs(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)

	for _, sid := range []string{"", "..", "../x", "a/b", "history", sidA[:35], sidA + "0"} {
		_, err := fix.a.Purge(sid)
		if !errors.Is(err, archive.ErrInvalidSession) {
			t.Errorf("Purge(%q) error = %v, want ErrInvalidSession", sid, err)
		}

		if fix.purged(sid) {
			t.Errorf("IsPurged(%q) = true", sid)
		}
	}

	if files := fix.archiveFiles(); len(files) != 0 {
		t.Fatalf("rejected Purge wrote %v", files)
	}
}

func TestPathTraversalRejected(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)

	bad := []string{"", ".", "../x", proj + "/../../x", "/etc/passwd", proj, proj + "/", proj + "//x", "purged/x"}

	for _, rel := range bad {
		_, err := fix.a.Sync(rel, fix.idle)
		if !errors.Is(err, archive.ErrInvalidPath) {
			t.Errorf("Sync(%q) error = %v, want ErrInvalidPath", rel, err)
		}

		_, err = fix.a.Open(rel, 1)
		if !errors.Is(err, archive.ErrInvalidPath) {
			t.Errorf("Open(%q) error = %v, want ErrInvalidPath", rel, err)
		}

		_, err = fix.a.ReadLatest(rel)
		if !errors.Is(err, archive.ErrInvalidPath) {
			t.Errorf("ReadLatest(%q) error = %v, want ErrInvalidPath", rel, err)
		}

		_, err = fix.a.Generations(rel)
		if !errors.Is(err, archive.ErrInvalidPath) {
			t.Errorf("Generations(%q) error = %v, want ErrInvalidPath", rel, err)
		}
	}
}

// A symlink that leaves the source root is refused by os.Root.
func TestSymlinkEscapeRejected(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)

	outside := filepath.Join(filepath.Dir(fix.srcDir), "outside.txt")

	err := os.WriteFile(outside, []byte("secret"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	err = os.MkdirAll(filepath.Join(fix.srcDir, proj), 0o700)
	if err != nil {
		t.Fatal(err)
	}

	err = os.Symlink(outside, filepath.Join(fix.srcDir, proj, "link.txt"))
	if err != nil {
		t.Fatal(err)
	}

	_, err = fix.a.Sync(proj+"/link.txt", fix.idle)
	if err == nil {
		t.Fatal("Sync followed a symlink out of the source root")
	}

	if files := fix.archiveFiles(); len(files) != 0 {
		t.Fatalf("archive files = %v, want none", files)
	}
}

func TestSourcesAndGenerations(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	transcript := proj + "/" + sidA + ".jsonl"
	toolResult := proj + "/" + sidA + "/tool-results/t.txt"
	elsewhere := "-tmp-other/" + sidB + ".jsonl"

	for _, rel := range []string{transcript, toolResult, elsewhere} {
		fix.write(rel, "x\n")
		fix.sync(rel, fix.idle)
	}

	fix.write(transcript, "yy\n")
	fix.sync(transcript, fix.idle)

	// An orphan generation (crash before its sidecar) still counts as a source.
	orphan := proj + "/" + sidB + ".jsonl"

	err := os.WriteFile(fix.arcPath(genFile(orphan, 1)), gzMember(t, "z\n"), 0o600)
	if err != nil {
		t.Fatal(err)
	}

	_, err = fix.a.Purge(sidB[:35] + "3")
	if err != nil { // writes purged/<id>, which Sources must ignore
		t.Fatal(err)
	}

	got, err := fix.a.Sources()
	if err != nil {
		t.Fatal(err)
	}

	if want := []string{elsewhere, transcript, toolResult, orphan}; !slices.Equal(got, want) {
		t.Fatalf("Sources = %v, want %v", got, want)
	}

	if g := fix.gens(transcript); !slices.Equal(g, []int{1, 2}) {
		t.Fatalf("Generations(%s) = %v, want [1 2]", transcript, g)
	}
}

func TestPermissions(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/" + sidA + "/tool-results/t.txt"

	fix.write(rel, "x")
	fix.sync(rel, fix.idle)

	_, err := fix.a.Purge(sidB)
	if err != nil {
		t.Fatal(err)
	}

	err = filepath.WalkDir(fix.arcDir, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}

		info, err := entry.Info()
		if err != nil {
			return fmt.Errorf("info: %w", err)
		}

		want := fs.FileMode(0o600)
		if entry.IsDir() {
			want = 0o700
		}

		if info.Mode().Perm() != want {
			t.Errorf("%s mode = %v, want %v", name, info.Mode().Perm(), want)
		}

		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
