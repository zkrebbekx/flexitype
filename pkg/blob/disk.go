package blob

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/zkrebbekx/flexitype/internal/xerr"
)

// Error kinds that this file returns. Test for them with errors.Is.
var (
	errInvalidObjectKey = errors.New("invalid object key")
)

// diskStore is a local-filesystem Store. Each object is a file under root;
// its MIME type is written to a sibling ".mime" file. It is intended for
// single-node deployments and development; the hosted tier uses object
// storage behind the same interface.
//
// Every file operation goes through an os.Root opened on the root directory,
// so a key cannot reach a file outside it, not even through a symlink.
type diskStore struct {
	root *os.Root
}

// NewDiskStore builds a disk-backed blob store rooted at dir, creating it if
// necessary.
//
// It also PROVES the root is writable, by creating a temporary file under it
// and removing it again. MkdirAll succeeds for a directory that already
// exists whatever its ownership, so a root the process cannot write to used to
// build a store that reported itself ready and failed on the first upload —
// which is a container-orchestrated deployment's normal shape: a named volume
// mounts owned by root, and the image runs as a non-root user. The service
// then came up healthy and lost the first image somebody uploaded, hours
// later. A configuration error must stop the service at start-up instead.
func NewDiskStore(dir string) (Store, error) {
	// 0o755 and 0o644 below let an operator's backup or file server read the
	// store under another uid; the process umask still applies.
	if err := os.MkdirAll(dir, 0o755); err != nil { //nolint:gosec // G301: see the comment above.
		return nil, fmt.Errorf("create blob root %q: %w", dir, err)
	}
	probe, err := os.CreateTemp(dir, ".writable-*")
	if err != nil {
		return nil, fmt.Errorf(
			"blob root %q is not writable by this process (uid %d): %w",
			dir, os.Getuid(), err)
	}
	name := probe.Name()
	if err = probe.Close(); err != nil {
		_ = os.Remove(name)
		return nil, fmt.Errorf("blob root %q is not writable: %w", dir, err)
	}
	if err = os.Remove(name); err != nil {
		return nil, fmt.Errorf("blob root %q does not allow a file to be removed: %w", dir, err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open blob root %q: %w", dir, err)
	}
	return &diskStore{root: root}, nil
}

func (s *diskStore) Put(_ context.Context, key string, r io.Reader, mime string) error {
	p, err := s.path(key)
	if err != nil {
		return err
	}
	if err = s.root.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("create object dir: %w", err)
	}
	f, err := s.root.Create(p)
	if err != nil {
		return fmt.Errorf("create object: %w", err)
	}
	if _, err := io.Copy(f, r); err != nil {
		_ = f.Close()
		return fmt.Errorf("write object: %w", err)
	}
	if err := f.Close(); err != nil {
		return fmt.Errorf("close object: %w", err)
	}
	if err := s.root.WriteFile(p+".mime", []byte(mime), 0o644); err != nil {
		return fmt.Errorf("write object mime: %w", err)
	}
	return nil
}

func (s *diskStore) Open(_ context.Context, key string) (io.ReadCloser, string, error) {
	p, err := s.path(key)
	if err != nil {
		return nil, "", err
	}
	f, err := s.root.Open(p)
	if err != nil {
		return nil, "", fmt.Errorf("open object: %w", err)
	}
	mime, _ := s.root.ReadFile(p + ".mime")
	return f, string(mime), nil
}

func (s *diskStore) Delete(_ context.Context, key string) error {
	p, err := s.path(key)
	if err != nil {
		return err
	}
	if err := s.root.Remove(p); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete object: %w", err)
	}
	if err := s.root.Remove(p + ".mime"); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("delete object mime: %w", err)
	}
	return nil
}

// path resolves a key to a path relative to the root, rejecting traversal.
// The root itself is ".", which is not a regular file, so Put fails on it.
func (s *diskStore) path(key string) (string, error) {
	clean := filepath.Clean("/" + key) // anchor so ".." cannot escape
	if strings.Contains(clean, "..") {
		return "", xerr.New(errInvalidObjectKey, "invalid object key %q", key)
	}
	rel := strings.TrimPrefix(clean, string(filepath.Separator))
	if rel == "" {
		rel = "."
	}
	return rel, nil
}
