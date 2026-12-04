package archive

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"os"
	"time"
)

// lastLineChunk is how many bytes lastLineEnd reads per step.
const lastLineChunk = 32 << 10

// syncAppendOnly archives a .jsonl source.
//
// Only complete lines are archived. Claude Code writes a line in several
// writes, so the bytes after the last '\n' may be half a record. A gzip
// member is never rewritten, so a torn line archived now would stay torn in
// the archive, and the completed line would then be split across two members
// and two sidecar states. The partial tail waits until its newline arrives.
//
// The work is gated on the source being idle for [IdleAfter] or having
// [PendingThreshold] unarchived bytes. Appending a member per few lines
// would cost a gzip header, a fsync and a sidecar rewrite per tiny write, and
// a worse compression ratio, for data that is still changing.
//
// An unchanged file is recognised by the end of its last complete line and
// its mtime, so an idle file costs one tail read per sync, not a hash of the
// whole file. A same-length in-place rewrite that also preserves the mtime
// goes unseen until the file next grows or its mtime moves.
func (a *Archive) syncAppendOnly(
	rel string, src *os.File, info fs.FileInfo, prior sidecar, now time.Time,
) (Result, error) {
	end, err := lastLineEnd(src, info.Size())
	if err != nil {
		return Result{}, fmt.Errorf("scan %s: %w", rel, err)
	}

	mtime := info.ModTime().UnixNano()

	wait, done := archivingWaits(end, mtime, prior, info, now)
	if done {
		return wait, nil
	}

	digest, ok, err := a.verifyPrefix(rel, src, end, prior)
	if err != nil {
		return Result{}, err
	}

	if ok {
		return a.appendMember(rel, src, digest, end, mtime, prior)
	}

	_, err = src.Seek(0, io.SeekStart)
	if err != nil {
		return Result{}, fmt.Errorf("rewind %s: %w", rel, err)
	}

	return a.commitGeneration(rel, io.LimitReader(src, end), end, mtime, prior)
}

// archivingWaits reports whether there is nothing to archive yet, and the
// result to return if so: nothing new, or new data that is still gated by the
// idle and size rules.
func archivingWaits(end, mtime int64, prior sidecar, info fs.FileInfo, now time.Time) (Result, bool) {
	unchanged := Result{Action: ActionUnchanged, Gen: prior.Gen}
	if end == 0 || end == prior.SrcLen && mtime == prior.SrcMtime {
		return unchanged, true
	}

	pending := end - prior.SrcLen

	switch {
	case now.Sub(info.ModTime()) >= IdleAfter || pending >= PendingThreshold:
		return unchanged, false
	case pending == 0:
		return unchanged, true
	default:
		return Result{Action: ActionDeferred, Gen: prior.Gen}, true
	}
}

// lastLineEnd returns the offset just past the last '\n' in the first size
// bytes of file, or 0 if there is none. It reads backwards from the end, so
// in the common case it touches only the partial line plus one chunk.
func lastLineEnd(file *os.File, size int64) (int64, error) {
	buf := make([]byte, lastLineChunk)

	for end := size; end > 0; {
		start := max(end-lastLineChunk, 0)
		chunk := buf[:end-start]

		_, err := io.ReadFull(io.NewSectionReader(file, start, end-start), chunk)
		if err != nil {
			return 0, fmt.Errorf("read tail: %w", err)
		}

		if i := bytes.LastIndexByte(chunk, '\n'); i >= 0 {
			return start + int64(i) + 1, nil
		}

		end = start
	}

	return 0, nil
}

// verifyPrefix decides whether src may be appended to the current generation.
// It reads src from offset 0 and, on success, leaves it positioned at
// prior.SrcLen with the returned hasher already holding the digest of
// [0, SrcLen), so the caller continues the same read and the same hash.
//
// The rule behind generations: the archive holds bytes that the source may
// later stop having, because Claude Code rewrites and truncates session
// files. Appending [SrcLen, end) onto a generation is only correct if the
// source's first SrcLen bytes are still the ones that generation holds, and
// neither length nor mtime can show that. So the whole prefix is hashed and
// compared with the digest stored when it was archived. Any doubt (no usable
// sidecar, a generation file that is not the committed size, a prefix that
// differs, a source that got shorter) answers "no", and the caller writes a
// new generation instead of touching the old one. A generation file is never
// rewritten or truncated; only the current one grows, and only by verified
// appends.
func (a *Archive) verifyPrefix(rel string, src *os.File, end int64, prior sidecar) (hash.Hash, bool, error) {
	if prior.Gen == 0 || end < prior.SrcLen {
		return nil, false, nil
	}

	sum := sha256.New()

	_, err := io.CopyN(sum, src, prior.SrcLen)
	if errors.Is(err, io.EOF) {
		return nil, false, nil
	}

	if err != nil {
		return nil, false, fmt.Errorf("hash prefix of %s: %w", rel, err)
	}

	return sum, hex.EncodeToString(sum.Sum(nil)) == prior.PrefixSHA256, nil
}

// appendMember adds src[SrcLen, end) to the current generation as one new
// gzip member, then commits it with the sidecar. src must be positioned at
// SrcLen and sum must hold the digest of [0, SrcLen).
func (a *Archive) appendMember(
	rel string, src io.Reader, sum hash.Hash, end, mtime int64, prior sidecar,
) (Result, error) {
	next := sidecar{Gen: prior.Gen, SrcLen: end, GzLen: prior.GzLen, PrefixSHA256: prior.PrefixSHA256, SrcMtime: mtime}

	if end > prior.SrcLen {
		gzLen, err := a.appendBytes(rel, src, end-prior.SrcLen, sum, prior)
		if err != nil {
			return Result{}, err
		}

		next.GzLen = gzLen
		next.PrefixSHA256 = hex.EncodeToString(sum.Sum(nil))
	}

	err := a.storeSidecar(rel, next)
	if err != nil {
		return Result{}, err
	}

	if end == prior.SrcLen {
		return Result{Action: ActionUnchanged, Gen: prior.Gen}, nil
	}

	return Result{Action: ActionAppended, Gen: prior.Gen}, nil
}

// appendBytes compresses the next want bytes of src onto the end of the
// current generation file as one member, feeds the same bytes to sum, makes
// the file durable and returns its new length.
//
// The file's size equals the sidecar's GzLen here: loadSidecar trusts no
// sidecar whose generation file has any other size. If this call fails midway it leaves a torn member
// after GzLen, and the next sync starts a new generation instead of
// repairing it.
func (a *Archive) appendBytes(rel string, src io.Reader, want int64, sum hash.Hash, prior sidecar) (int64, error) {
	name := genName(rel, prior.Gen)

	file, err := a.arc.OpenFile(name, os.O_WRONLY|os.O_APPEND, filePerm)
	if err != nil {
		return 0, fmt.Errorf("open generation of %s: %w", rel, err)
	}

	gzw := gzip.NewWriter(file)

	n, err := io.Copy(io.MultiWriter(sum, gzw), io.LimitReader(src, want))
	if err == nil && n != want {
		err = io.ErrUnexpectedEOF // the source shrank while it was read
	}

	if err != nil {
		return 0, errors.Join(fmt.Errorf("append to %s: %w", name, err), file.Close())
	}

	gzLen, err := finishMember(gzw, file)
	if err != nil {
		return 0, fmt.Errorf("finish %s: %w", name, err)
	}

	return gzLen, nil
}
