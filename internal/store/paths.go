package store

import (
	"errors"
	"fmt"
	"path/filepath"
)

// ErrBadName reports a version stamp or compartment id that is empty or holds
// characters that could change where the index file lands.
var ErrBadName = errors.New("store: invalid index name component")

// IndexPath returns the index file for stamp inside dir. An empty compartment
// names the shared file index.v<stamp>.db. A non-empty one names an isolated
// project's file index.v<stamp>.iso-<compartment>.db.
func IndexPath(dir, stamp, compartment string) (string, error) {
	if !validName(stamp) {
		return "", fmt.Errorf("%w: stamp %q", ErrBadName, stamp)
	}

	if compartment == "" {
		return filepath.Join(dir, "index.v"+stamp+".db"), nil
	}

	if !validName(compartment) {
		return "", fmt.Errorf("%w: compartment %q", ErrBadName, compartment)
	}

	return filepath.Join(dir, "index.v"+stamp+".iso-"+compartment+".db"), nil
}

// validName allows ASCII letters, digits, '.', '_' and '-', and rejects
// anything empty or made only of dots.
func validName(name string) bool {
	dots := 0

	for _, char := range name {
		switch {
		case char == '.':
			dots++
		case char == '_' || char == '-', isASCIIAlnum(char):
		default:
			return false
		}
	}

	return name != "" && dots < len(name)
}

func isASCIIAlnum(char rune) bool {
	return char >= '0' && char <= '9' || char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z'
}
