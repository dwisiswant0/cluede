package archive

import (
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
)

// anyLength tells writeGeneration not to check how many bytes src yields.
const anyLength = -1

// errNameCollision reports an archive path that is taken by a directory.
var errNameCollision = errors.New("archive path is a directory")

// written describes a generation file that writeGeneration just created.
type written struct {
	srcLen int64
	gzLen  int64
	digest string
}

// commitGeneration writes src as a new generation of rel and points the
// sidecar at it. It is the only way a generation file comes into being, so
// every rule about new generations lives here: the number never reuses a
// name, nothing is replaced, and the sidecar is written last.
//
// wantLen is the number of bytes src must yield, or [anyLength]. mtime is the
// source's modification time as seen before reading.
func (a *Archive) commitGeneration(rel string, src io.Reader, wantLen, mtime int64, prior sidecar) (Result, error) {
	// A source file p/x and a source directory p/x.json/ cannot both be
	// archived: the sidecar of p/x is the path of the directory. Finding that
	// out only when the sidecar is renamed would leave a generation file
	// behind, and a new one on every sync.
	err := a.rejectDir(sidecarName(rel))
	if err != nil {
		return Result{}, err
	}

	gen, err := a.nextGen(rel, prior)
	if err != nil {
		return Result{}, err
	}

	wrote, err := a.writeGeneration(rel, gen, src, wantLen)
	if err != nil {
		return Result{}, err
	}

	next := sidecar{Gen: gen, SrcLen: wrote.srcLen, GzLen: wrote.gzLen, PrefixSHA256: wrote.digest, SrcMtime: mtime}

	err = a.storeSidecar(rel, next)
	if err != nil {
		return Result{}, err
	}

	return Result{Action: ActionNewGeneration, Gen: gen}, nil
}

// rejectDir fails if name is an existing directory.
func (a *Archive) rejectDir(name string) error {
	info, err := a.arc.Lstat(name)
	if err == nil && info.IsDir() {
		return fmt.Errorf("%w: %s", errNameCollision, name)
	}

	return nil
}

// writeGeneration stores everything src yields as generation gen of rel, as
// one gzip member. The member is built under a temp name and linked to its
// final name, so a generation file under its final name is always complete,
// and linking fails instead of replacing a file that is already there.
// Only the append path in appendBytes modifies a file in place.
//
// If the temp file cannot be turned into the generation it is removed. That
// is the one delete outside [Archive.Purge], and it only removes a name this
// call made.
func (a *Archive) writeGeneration(rel string, gen int, src io.Reader, wantLen int64) (written, error) {
	name := genName(rel, gen)
	tmp := name + tmpExt

	err := a.mkdirParent(name)
	if err != nil {
		return written{}, err
	}

	wrote, err := a.fillTemp(tmp, src)
	if err == nil && wantLen != anyLength && wrote.srcLen != wantLen {
		// Checked before the link: a generation that stops short of the
		// sidecar's SrcLen must never get its final name.
		err = fmt.Errorf("archive %s: source shrank while reading: %w", rel, io.ErrUnexpectedEOF)
	}

	if err == nil {
		err = a.arc.Link(tmp, name)
		if err != nil {
			err = fmt.Errorf("commit %s: %w", name, err)
		}
	}

	// After a successful link the data lives on under name; either way tmp
	// has nothing left to do. A failed remove only leaves a stray name.
	rmErr := a.arc.Remove(tmp)
	if err != nil {
		return written{}, errors.Join(err, ignoreNotExist(rmErr))
	}

	err = a.syncDir(path.Dir(name))
	if err != nil {
		return written{}, err
	}

	return wrote, nil
}

// fillTemp compresses src into a new file at tmp, makes it durable and closes
// it.
func (a *Archive) fillTemp(tmp string, src io.Reader) (written, error) {
	// A stale tmp from a crash is removed, not truncated: removing a name
	// never touches data that another name still holds.
	err := ignoreNotExist(a.arc.Remove(tmp))
	if err != nil {
		return written{}, fmt.Errorf("remove stale %s: %w", tmp, err)
	}

	file, err := a.arc.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, filePerm)
	if err != nil {
		return written{}, fmt.Errorf("create generation temp: %w", err)
	}

	sum := sha256.New()
	gzw := gzip.NewWriter(file)

	srcLen, err := io.Copy(io.MultiWriter(sum, gzw), src)
	if err != nil {
		return written{}, errors.Join(fmt.Errorf("compress into %s: %w", tmp, err), file.Close())
	}

	gzLen, err := finishMember(gzw, file)
	if err != nil {
		return written{}, fmt.Errorf("finish %s: %w", tmp, err)
	}

	return written{srcLen: srcLen, gzLen: gzLen, digest: hex.EncodeToString(sum.Sum(nil))}, nil
}

func ignoreNotExist(err error) error {
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}

	return err
}

// finishMember closes the gzip member, makes file durable, closes it and
// returns its size.
func finishMember(gzw *gzip.Writer, file *os.File) (int64, error) {
	err := gzw.Close()
	if err == nil {
		err = file.Sync()
	}

	var size int64

	if err == nil {
		var info fs.FileInfo

		info, err = file.Stat()
		if err == nil {
			size = info.Size()
		}
	}

	return size, errors.Join(err, file.Close())
}

// generations lists the generation numbers present on disk for rel, ascending.
func (a *Archive) generations(rel string) ([]int, error) {
	entries, err := fs.ReadDir(a.arc.FS(), path.Dir(rel))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}

	if err != nil {
		return nil, fmt.Errorf("list generations of %s: %w", rel, err)
	}

	var gens []int

	for _, entry := range entries {
		stem, isData := strings.CutSuffix(entry.Name(), gzExt)
		if !isData {
			continue
		}

		if src, gen, ok := splitStem(stem); ok && src == path.Base(rel) {
			gens = append(gens, gen)
		}
	}

	slices.Sort(gens)

	return gens, nil
}

// splitStem splits a generation file name, minus its .gz suffix, into the
// source name and the generation. Every generation file is <rel>.g<N>.gz, so
// the last ".g<digits>" is always the generation, even when the source name
// itself ends in ".g2".
func splitStem(stem string) (string, int, bool) {
	before, digits, found := strings.CutLast(stem, ".g")
	gen, err := strconv.Atoi(digits)

	if !found || before == "" || err != nil || gen < 1 || strconv.Itoa(gen) != digits {
		return "", 0, false
	}

	return before, gen, true
}

// nextGen is the number for a new generation of rel. It exceeds both the
// sidecar's generation and every generation file on disk, including an
// orphan left by a crash before the sidecar was written, and it skips any
// number whose name is taken, whatever kind of file holds it.
func (a *Archive) nextGen(rel string, prior sidecar) (int, error) {
	gens, err := a.generations(rel)
	if err != nil {
		return 0, err
	}

	gen := prior.Gen
	if len(gens) > 0 {
		gen = max(gen, gens[len(gens)-1])
	}

	for gen++; ; gen++ {
		_, err = a.arc.Lstat(genName(rel, gen))
		if errors.Is(err, fs.ErrNotExist) {
			return gen, nil
		}

		if err != nil {
			return 0, fmt.Errorf("check %s: %w", genName(rel, gen), err)
		}
	}
}

// Generations lists the generation numbers archived for rel, ascending.
func (a *Archive) Generations(rel string) ([]int, error) {
	_, err := splitRel(rel)
	if err != nil {
		return nil, err
	}

	return a.generations(rel)
}

// Sources lists every source path that has archived data, sorted. It is the
// reindex entry point: pair it with [Archive.Generations] and [Archive.Open].
func (a *Archive) Sources() ([]string, error) {
	sources := map[string]bool{}

	err := fs.WalkDir(a.arc.FS(), ".", func(name string, entry fs.DirEntry, err error) error {
		switch {
		case err != nil:
			return err
		case entry.IsDir() && name == purgedDir:
			return fs.SkipDir
		case entry.IsDir() || !strings.Contains(name, "/"):
			return nil
		}

		// Sidecars end in .json and generation files in .g<N>.gz, so a file
		// names its source without ambiguity. A generation file with no
		// sidecar (a crash orphan) still counts.
		if stem, ok := strings.CutSuffix(name, sidecarExt); ok {
			sources[stem] = true
		} else if stem, ok := strings.CutSuffix(name, gzExt); ok {
			if src, _, ok := splitStem(stem); ok {
				sources[src] = true
			}
		}

		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("walk archive: %w", err)
	}

	return slices.Sorted(maps.Keys(sources)), nil
}

// Open returns the decompressed bytes of generation gen of rel, all members
// concatenated.
//
// An older generation can end in a torn gzip member, left by a crash during an
// append. Open returns every byte decoded before it and then io.EOF, with no
// error, so the bytes can end in a partial line: callers must stop at the
// last '\n'. A trailing tail of zero bytes is treated the same way.
//
// Nothing else is softened. If anything that decodes follows a damaged
// member, or a complete member fails its checksum or is malformed, Read
// returns an error that wraps [ErrCorrupt] (or, for a checksum, also
// [gzip.ErrChecksum]), after the bytes of the members before it.
func (a *Archive) Open(rel string, gen int) (io.ReadCloser, error) {
	_, err := splitRel(rel)
	if err != nil {
		return nil, err
	}

	if gen < 1 {
		return nil, fmt.Errorf("%w: generation %d", ErrInvalidPath, gen)
	}

	file, err := a.arc.Open(genName(rel, gen))
	if err != nil {
		return nil, fmt.Errorf("open archived %s: %w", rel, err)
	}

	reader, err := newMemberReader(file)
	if err != nil {
		return nil, errors.Join(fmt.Errorf("read archived %s: %w", rel, err), file.Close())
	}

	return reader, nil
}

// ReadLatest returns the whole current generation of rel, with the same
// torn-tail behavior as [Archive.Open]. It is meant for small files such as
// tool-results/*.txt that reindex resolves after the source is gone.
func (a *Archive) ReadLatest(rel string) ([]byte, error) {
	_, err := splitRel(rel)
	if err != nil {
		return nil, err
	}

	gen := a.loadSidecar(rel).Gen
	if gen == 0 {
		gens, err := a.generations(rel)
		if err != nil {
			return nil, err
		}

		if len(gens) == 0 {
			return nil, fmt.Errorf("read archived %s: %w", rel, fs.ErrNotExist)
		}

		gen = gens[len(gens)-1]
	}

	reader, err := a.Open(rel, gen)
	if err != nil {
		return nil, err
	}

	data, err := io.ReadAll(reader)

	return data, errors.Join(err, reader.Close())
}

// Covers reports whether the source rel still begins with exactly the bytes
// of its latest generation, so that reading the source gives everything that
// generation holds.
//
// It is true when the source is a regular file, the sidecar is usable (its
// generation file passes the size check, and it names the highest generation
// on disk), and the SHA-256 of the source's first src_len bytes equals the
// sidecar's prefix_sha256. It is false when the source is missing, shorter,
// or rewritten, when nothing trustworthy is archived, and when a generation
// newer than the sidecar's exists (a crash orphan whose bytes nothing vouches
// for). Older generations are never covered: they hold bytes the source has
// already lost.
//
// Reindex uses it to skip replaying the latest generation of a source it is
// about to read anyway. It reads src_len bytes of the source to decide.
func (a *Archive) Covers(rel string) (bool, error) {
	_, err := splitRel(rel)
	if err != nil {
		return false, err
	}

	prior := a.loadSidecar(rel)
	if prior.Gen == 0 {
		return false, nil
	}

	gens, err := a.generations(rel)
	if err != nil {
		return false, err
	}

	if len(gens) == 0 || gens[len(gens)-1] != prior.Gen {
		return false, nil
	}

	src, _, err := a.openRegular(rel)
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, ErrNotRegular) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	defer func() { _ = src.Close() }() // read-only; nothing to lose on a failed close

	_, matches, err := a.verifyPrefix(rel, src, prior.SrcLen, prior)

	return matches, err
}
