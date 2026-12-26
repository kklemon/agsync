package server

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

var (
	ErrBlobTooLarge = errors.New("blob exceeds maximum allowed upload size")
	ErrHashMismatch = errors.New("uploaded blob sha256 does not match declared digest")
)

// BlobStore stores content-addressed session archives on local disk.
type BlobStore struct {
	root string
}

// NewBlobStore initializes a disk-backed content-addressed store under root.
func NewBlobStore(root string) (*BlobStore, error) {
	if err := os.MkdirAll(filepath.Join(root, ".tmp"), 0o700); err != nil {
		return nil, fmt.Errorf("create blob store directory: %w", err)
	}
	return &BlobStore{root: root}, nil
}

func (b *BlobStore) pathFor(digest string) (string, error) {
	if !validSHA256Re.MatchString(digest) {
		return "", fmt.Errorf("%w: invalid sha256 digest", ErrInvalidInput)
	}
	return filepath.Join(b.root, digest[:2], digest), nil
}

// Has reports whether a blob with the given SHA-256 digest already exists on disk.
func (b *BlobStore) Has(digest string) bool {
	p, err := b.pathFor(digest)
	if err != nil {
		return false
	}
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

// Put streams r to a temporary file, verifies its SHA-256 matches expectedDigest,
// enforces maxBytes, and atomically moves it into place.
func (b *BlobStore) Put(expectedDigest string, r io.Reader, maxBytes int64) (int64, error) {
	finalPath, err := b.pathFor(expectedDigest)
	if err != nil {
		return 0, err
	}
	if err := os.MkdirAll(filepath.Dir(finalPath), 0o700); err != nil {
		return 0, err
	}

	tmp, err := os.CreateTemp(filepath.Join(b.root, ".tmp"), "upload-*")
	if err != nil {
		return 0, err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		tmp.Close()
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	h := sha256.New()
	limited := io.LimitReader(r, maxBytes+1)
	n, err := io.Copy(io.MultiWriter(tmp, h), limited)
	if err != nil {
		return 0, err
	}
	if n > maxBytes {
		return 0, ErrBlobTooLarge
	}
	if err := tmp.Sync(); err != nil {
		return 0, err
	}
	if err := tmp.Close(); err != nil {
		return 0, err
	}

	got := hex.EncodeToString(h.Sum(nil))
	if got != expectedDigest {
		return 0, fmt.Errorf("%w: expected %s, got %s", ErrHashMismatch, expectedDigest, got)
	}

	if err := os.Rename(tmpPath, finalPath); err != nil {
		return 0, err
	}
	cleanup = false
	return n, nil
}

// Open opens a stored blob for streaming reads.
func (b *BlobStore) Open(digest string) (*os.File, error) {
	p, err := b.pathFor(digest)
	if err != nil {
		return nil, err
	}
	f, err := os.Open(p)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotFound
	}
	return f, err
}
