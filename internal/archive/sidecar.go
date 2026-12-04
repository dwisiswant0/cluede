package archive

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path"
)

// sidecar is <rel>.json: what the archive holds for the current generation
// of one source file. It is the commit point of every write, because it is
// replaced atomically and only after the generation file is durable.
//
// PrefixSHA256 is the hex SHA-256 of the first SrcLen source bytes. For a
// whole-file copy, SrcLen is the file size and the digest covers all of it.
//
//nolint:tagliatelle // the on-disk sidecar format is frozen at v1 and uses snake_case
type sidecar struct {
	Gen          int    `json:"gen"`
	SrcLen       int64  `json:"src_len"`
	GzLen        int64  `json:"gz_len"`
	PrefixSHA256 string `json:"prefix_sha256"`
	SrcMtime     int64  `json:"src_mtime"` // Unix nanoseconds
}

// loadSidecar returns the sidecar for rel, or the zero value (Gen 0) when it
// is missing, unreadable or malformed, or when its generation file is not the
// size the sidecar committed. Every caller treats Gen 0 as "nothing I can
// trust": it writes a new generation and never edits an existing one, so a
// damaged sidecar or generation costs duplicate bytes, never lost ones.
func (a *Archive) loadSidecar(rel string) sidecar {
	var current sidecar

	data, err := a.arc.ReadFile(sidecarName(rel))
	if err != nil {
		return current
	}

	err = json.Unmarshal(data, &current)
	if err != nil || current.Gen < 1 || current.SrcLen < 0 || current.GzLen < 0 || !a.genSizeMatches(rel, current) {
		return sidecar{Gen: 0, SrcLen: 0, GzLen: 0, PrefixSHA256: "", SrcMtime: 0}
	}

	return current
}

// genSizeMatches reports whether the generation file the sidecar points at is
// a regular file of exactly the length the sidecar committed.
//
// A different size, longer or shorter, means the file is not what the sidecar
// describes: a crash left a stray or torn member after GzLen, or the file was
// damaged. It is never truncated or extended to fit. The stray tail may hold
// bytes the source no longer has (the source can shrink between the crash and
// the next sync, and the prefix hash cannot see that), so destroying it could
// lose data. The file stays as it is, possibly ending in a torn member (see
// [Archive.Open]), and the source goes into a new generation. The cost is some
// duplicate bytes after a crash; the cost of truncating would be lost ones.
func (a *Archive) genSizeMatches(rel string, sc sidecar) bool {
	info, err := a.arc.Lstat(genName(rel, sc.Gen))

	return err == nil && info.Mode().IsRegular() && info.Size() == sc.GzLen
}

// storeSidecar replaces the sidecar atomically: write a temp file, fsync it,
// rename it over the old one, then fsync the directory so the rename is
// durable. A crash leaves either the old sidecar or the new one.
func (a *Archive) storeSidecar(rel string, sc sidecar) error {
	data, err := json.Marshal(sc)
	if err != nil {
		return fmt.Errorf("encode sidecar: %w", err)
	}

	name := sidecarName(rel)
	tmp := name + tmpExt

	err = a.mkdirParent(name)
	if err != nil {
		return err
	}

	file, err := a.arc.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, filePerm)
	if err != nil {
		return fmt.Errorf("create sidecar temp: %w", err)
	}

	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}

	err = errors.Join(err, file.Close())
	if err != nil {
		return fmt.Errorf("write sidecar: %w", err)
	}

	err = a.arc.Rename(tmp, name)
	if err != nil {
		return fmt.Errorf("commit sidecar: %w", err)
	}

	return a.syncDir(path.Dir(name))
}
