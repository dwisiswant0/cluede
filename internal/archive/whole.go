package archive

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
)

// syncWhole archives a file that is not append-only (tool-results, meta.json,
// workflow files, set-aside copies) as a single gzip member per generation.
// Idle and size thresholds do not apply: such a file is written once, so
// there is nothing to wait for.
//
// A changed size or mtime is only a hint that the content may have changed;
// the content hash decides, so a touched file does not grow the archive.
func (a *Archive) syncWhole(rel string, src *os.File, info fs.FileInfo, prior sidecar) (Result, error) {
	mtime := info.ModTime().UnixNano()
	unchanged := Result{Action: ActionUnchanged, Gen: prior.Gen}

	if prior.Gen > 0 {
		if info.Size() == prior.SrcLen && mtime == prior.SrcMtime {
			return unchanged, nil
		}

		same, err := sameContent(src, prior)
		if err != nil {
			return Result{}, fmt.Errorf("compare %s: %w", rel, err)
		}

		if same {
			prior.SrcMtime = mtime

			return unchanged, a.storeSidecar(rel, prior)
		}
	}

	return a.commitGeneration(rel, src, anyLength, mtime, prior)
}

// sameContent hashes src from its start and compares with the sidecar, then
// rewinds src so the caller can read it again.
func sameContent(src *os.File, prior sidecar) (bool, error) {
	sum := sha256.New()

	size, err := io.Copy(sum, src)
	if err != nil {
		return false, fmt.Errorf("hash: %w", err)
	}

	_, err = src.Seek(0, io.SeekStart)
	if err != nil {
		return false, fmt.Errorf("rewind: %w", err)
	}

	return size == prior.SrcLen && hex.EncodeToString(sum.Sum(nil)) == prior.PrefixSHA256, nil
}
