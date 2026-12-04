package archive_test

import (
	"bytes"
	"compress/gzip"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"go.dw1.io/cluede/internal/archive" //nolint:depguard // own package; depguard has no allow-list configured and the repo adds no golangci config
)

// outRel is the file most tests write generations for.
const outRel = proj + "/out.txt"

const sidHex = "abcdef01-2345-6789-abcd-ef0123456789"

// writeGen puts raw bytes at the archive path of generation gen of outRel,
// without a sidecar.
func (fix *fixture) writeGen(gen int, data []byte) {
	fix.t.Helper()

	name := fix.arcPath(genFile(outRel, gen))

	err := os.MkdirAll(filepath.Dir(name), 0o700)
	if err != nil {
		fix.t.Fatal(err)
	}

	err = os.WriteFile(name, data, 0o600)
	if err != nil {
		fix.t.Fatal(err)
	}
}

// readGen decompresses generation 1 of outRel and returns what Open yielded
// together with the error.
func (fix *fixture) readGen() (string, error) {
	fix.t.Helper()

	reader, err := fix.a.Open(outRel, 1)
	if err != nil {
		return "", err //nolint:wrapcheck // test helper; the caller inspects the error
	}

	data, err := io.ReadAll(reader)

	return string(data), errors.Join(err, reader.Close())
}

// damage replaces generation gen of rel by its first n bytes.
func (fix *fixture) damage(rel string, gen, keep int) {
	fix.t.Helper()

	err := os.Truncate(fix.arcPath(genFile(rel, gen)), int64(keep))
	if err != nil {
		fix.t.Fatal(err)
	}
}

// Source p/x.g2 generation 1 and source p/x generation 2 must not share a
// file name.
func TestGenerationNamesDoNotCollide(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	odd := proj + "/x.g2"
	plain := proj + "/x"

	fix.write(odd, "one")
	fix.expect(odd, fix.busy, archive.ActionNewGeneration, 1)
	fix.write(plain, "A")
	fix.expect(plain, fix.busy, archive.ActionNewGeneration, 1)
	fix.write(plain, "BB")
	fix.expect(plain, fix.busy, archive.ActionNewGeneration, 2)

	fix.wantContent(odd, 1, "one")
	fix.wantContent(plain, 1, "A")
	fix.wantContent(plain, 2, "BB")

	if got := fix.gens(odd); !slices.Equal(got, []int{1}) {
		t.Fatalf("Generations(%s) = %v, want [1]", odd, got)
	}

	if got := fix.gens(plain); !slices.Equal(got, []int{1, 2}) {
		t.Fatalf("Generations(%s) = %v, want [1 2]", plain, got)
	}

	sources, err := fix.a.Sources()
	if err != nil || !slices.Equal(sources, []string{plain, odd}) {
		t.Fatalf("Sources = %v, %v, want [%s %s]", sources, err, plain, odd)
	}
}

// A generation file that appeared since the sidecar was written is never
// replaced.
func TestExistingGenerationFileIsNeverReplaced(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	rel := proj + "/out.txt"

	fix.write(rel, "one")
	fix.expect(rel, fix.busy, archive.ActionNewGeneration, 1)
	fix.writeGen(2, gzMember(t, "orphan"))
	fix.write(rel, "changed")
	fix.expect(rel, fix.busy, archive.ActionNewGeneration, 3)

	fix.wantContent(rel, 2, "orphan")
	fix.wantContent(rel, 3, "changed")
}

// A source file p/x next to a source directory p/x.json/ cannot be archived:
// the sidecar of p/x is the directory. That is reported, and no generation
// is written for it.
func TestDirectoryCollisionIsAnErrorNotOrphans(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	nested := proj + "/x.json/y"

	fix.write(nested, "y")
	fix.expect(nested, fix.busy, archive.ActionNewGeneration, 1)
	fix.write(proj+"/x", "data")

	for range 2 {
		_, err := fix.a.Sync(proj+"/x", fix.busy)
		if err == nil {
			t.Fatal("Sync of a file whose sidecar path is a directory succeeded")
		}
	}

	for _, name := range fix.archiveFiles() {
		if strings.HasPrefix(name, proj+"/x.g") {
			t.Fatalf("orphan generation %s", name)
		}
	}
}

func TestUppercaseSessionIDRejected(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)
	upper := strings.ToUpper(sidHex)

	_, err := fix.a.Purge(upper)
	if !errors.Is(err, archive.ErrInvalidSession) {
		t.Fatalf("Purge(%q) error = %v, want ErrInvalidSession", upper, err)
	}

	purged, err := fix.a.IsPurged(upper)
	if purged || err != nil {
		t.Fatalf("IsPurged(%q) = %v, %v", upper, purged, err)
	}

	if files := fix.archiveFiles(); len(files) != 0 {
		t.Fatalf("rejected Purge wrote %v", files)
	}
}

// A damaged header in the middle of a file, with an intact member after it,
// is corruption, not a torn tail.
func TestOpenMidFileCorruptionIsAnError(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)

	// FEXTRA with a 65535-byte extra field: the reader runs out of file
	// before the field ends, which looks like truncation.
	second := gzMember(t, "second\n")
	second[3] |= 0x04
	broken := append(append(slices.Clone(second[:10]), 0xff, 0xff), second[10:]...)

	fix.writeGen(1, slices.Concat(gzMember(t, "first\n"), broken, gzMember(t, "third\n")))

	got, err := fix.readGen()
	if !errors.Is(err, archive.ErrCorrupt) {
		t.Fatalf("error = %v, want ErrCorrupt", err)
	}

	if got != "first\n" {
		t.Fatalf("bytes before the corruption = %q, want %q", got, "first\n")
	}
}

func TestOpenAllZeroTailIsTolerated(t *testing.T) {
	t.Parallel()

	for _, zeros := range []int{4, 24, 4096} {
		fix := newFixture(t)

		fix.writeGen(1, slices.Concat(gzMember(t, "first\n"), make([]byte, zeros)))

		got, err := fix.readGen()
		if err != nil || got != "first\n" {
			t.Fatalf("%d zero bytes: got %q, %v, want %q", zeros, got, err, "first\n")
		}
	}

	// A single non-zero byte in the tail is not tolerated.
	fix := newFixture(t)

	fix.writeGen(1, slices.Concat(gzMember(t, "first\n"), make([]byte, 24), []byte{1}))

	_, err := fix.readGen()
	if err == nil {
		t.Fatal("tail of zeros and a stray byte was accepted")
	}
}

// Compressed data can contain the gzip magic by chance, and a torn member can
// hold one. That alone must not turn the torn tail into an error.
func TestOpenTornTailWithMagicNoiseIsTolerated(t *testing.T) {
	t.Parallel()

	var buf bytes.Buffer

	gzw, err := gzip.NewWriterLevel(&buf, gzip.NoCompression)
	if err != nil {
		t.Fatal(err)
	}

	_, err = gzw.Write(bytes.Repeat([]byte("xx\x1f\x8b\x08yy"), 40))
	if err != nil {
		t.Fatal(err)
	}

	err = gzw.Close()
	if err != nil {
		t.Fatal(err)
	}

	stored := buf.Bytes()
	if bytes.Count(stored, []byte{0x1f, 0x8b, 0x08}) < 10 {
		t.Fatal("test data does not carry magic noise")
	}

	fix := newFixture(t)

	fix.writeGen(1, slices.Concat(gzMember(t, "first\n"), stored[:len(stored)/2]))

	got, err := fix.readGen()
	if err != nil || !strings.HasPrefix(got, "first\n") {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A generation file whose size is not the sidecar's gz_len is not trusted,
// even when the source looks unchanged.
func TestDamagedGenerationIsRewritten(t *testing.T) {
	t.Parallel()

	t.Run("whole file, unchanged stat", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)
		rel := proj + "/out.txt"

		fix.write(rel, "content that compresses a little")
		fix.expect(rel, fix.busy, archive.ActionNewGeneration, 1)
		fix.damage(rel, 1, 10)
		fix.expect(rel, fix.busy, archive.ActionNewGeneration, 2)
		fix.wantContent(rel, 2, "content that compresses a little")
	})

	t.Run("whole file, touched", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)
		rel := proj + "/out.txt"

		fix.write(rel, "content that compresses a little")
		fix.expect(rel, fix.busy, archive.ActionNewGeneration, 1)
		fix.damage(rel, 1, 10)
		fix.touch(rel, fix.epoch.Add(1e9))
		fix.expect(rel, fix.busy, archive.ActionNewGeneration, 2)
	})

	t.Run("transcript, nothing new", func(t *testing.T) {
		t.Parallel()

		fix := newFixture(t)

		fix.write(mainRel, lines("a-", 20))
		fix.expect(mainRel, fix.idle, archive.ActionNewGeneration, 1)
		fix.damage(mainRel, 1, 10)
		fix.expect(mainRel, fix.idle, archive.ActionNewGeneration, 2)
		fix.wantContent(mainRel, 2, lines("a-", 20))
	})
}

// A purged/ directory that cannot be read must stop the sync, not let the
// session be archived again.
func TestUnreadableTombstoneDirStopsSync(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("permissions do not bind root")
	}

	fix := newFixture(t)

	fix.write(mainRel, lines("a-", 3))

	_, err := fix.a.Purge(sidB)
	if err != nil {
		t.Fatal(err)
	}

	purged := fix.arcPath("purged")

	err = os.Chmod(purged, 0)
	if err != nil {
		t.Fatal(err)
	}

	t.Cleanup(func() { _ = os.Chmod(purged, 0o700) }) //nolint:gosec // a directory needs the execute bit

	_, err = fix.a.Sync(mainRel, fix.idle)
	if err == nil {
		t.Fatal("Sync archived a session whose tombstone state could not be read")
	}

	err = os.Chmod(purged, 0o700) //nolint:gosec // a directory needs the execute bit
	if err != nil {
		t.Fatal(err)
	}

	if files := fix.archiveFiles(); !slices.Equal(files, []string{"purged/" + sidB}) {
		t.Fatalf("archive files = %v, want only the tombstone", files)
	}
}

func TestSessionFilesMatchesPurge(t *testing.T) {
	t.Parallel()

	fix := newFixture(t)

	for _, dir := range []string{proj, "-tmp-other"} {
		fix.seed(dir, sidA)
		fix.seed(dir, sidB)
	}

	before := fix.archiveFiles()

	listed, err := fix.a.SessionFiles(sidA)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(fix.archiveFiles(), before) {
		t.Fatal("SessionFiles changed the archive")
	}

	if len(listed) == 0 {
		t.Fatal("SessionFiles found nothing")
	}

	for _, name := range listed {
		if !strings.Contains(name, sidA) {
			t.Fatalf("SessionFiles listed %s", name)
		}
	}

	removed, err := fix.a.Purge(sidA)
	if err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(listed, removed) {
		t.Fatalf("SessionFiles = %v\nPurge removed %v", listed, removed)
	}

	_, err = fix.a.SessionFiles("not-a-session")
	if !errors.Is(err, archive.ErrInvalidSession) {
		t.Fatalf("SessionFiles(bad id) error = %v", err)
	}
}
