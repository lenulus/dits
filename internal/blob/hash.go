package blob

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
)

// HashPrefix is the prefix for content hashes.
const HashPrefix = "sha256:"

// ComputeHash computes the sha256 hash of the data from the reader.
func ComputeHash(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return HashPrefix + hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeFileHash computes the sha256 hash of a file.
func ComputeFileHash(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return "", 0, err
	}

	if info.Size() > MaxBlobSize {
		return "", 0, fmt.Errorf("file too large: %d bytes (max %d)", info.Size(), MaxBlobSize)
	}

	hash, err := ComputeHash(f)
	if err != nil {
		return "", 0, err
	}
	return hash, info.Size(), nil
}

// ErrInvalidHash means that a string is not the hash of any blob.
var ErrInvalidHash = errors.New("not a content hash: want sha256: and 64 lowercase hex digits")

var hashPattern = regexp.MustCompile(`\A` + HashPrefix + `[0-9a-f]{64}\z`)

// ValidHash reports whether a string looks like what ComputeHash returns. Any
// other must not become part of a file's path.
func ValidHash(hash string) bool { return hashPattern.MatchString(hash) }
