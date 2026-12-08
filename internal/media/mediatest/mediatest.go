// Package mediatest is a directory-backed media.Backend for tests: tusd's file store receives the
// bytes under incoming/, and the finalizer reads and writes the same directory. No S3 is needed, so the
// default test run stays hermetic; the S3 path is covered by the opt-in test against SeaweedFS.
package mediatest

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"github.com/tus/tusd/v2/pkg/filestore"

	"github.com/gracefulinfra/relay-api/internal/media"
)

// Dir is an ObjectStore over a directory.
type Dir struct{ Root string }

func (d Dir) path(key string) string { return filepath.Join(d.Root, filepath.FromSlash(key)) }

// Open implements media.ObjectStore.
func (d Dir) Open(_ context.Context, key string) (io.ReadCloser, error) { return os.Open(d.path(key)) }

// Size implements media.ObjectStore.
func (d Dir) Size(_ context.Context, key string) (int64, bool, error) {
	fi, err := os.Stat(d.path(key))
	if errors.Is(err, fs.ErrNotExist) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return fi.Size(), true, nil
}

// Copy implements media.ObjectStore. Like S3's CopyObject it replaces an existing destination, which is
// why the finalizer checks first.
func (d Dir) Copy(_ context.Context, src, dst string) error {
	in, err := os.Open(d.path(src))
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	if err := os.MkdirAll(filepath.Dir(d.path(dst)), 0o750); err != nil {
		return err
	}
	out, err := os.Create(d.path(dst))
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

// Delete implements media.ObjectStore.
func (d Dir) Delete(_ context.Context, key string) error {
	if err := os.Remove(d.path(key)); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// NewBackend returns a Backend rooted in a temporary directory, and the directory.
func NewBackend(t testing.TB) (media.Backend, Dir) {
	t.Helper()
	d := Dir{Root: t.TempDir()}
	incoming := filepath.Join(d.Root, "incoming")
	if err := os.MkdirAll(incoming, 0o750); err != nil {
		t.Fatal(err)
	}
	return media.Backend{
		Tus:         filestore.New(incoming),
		Objects:     d,
		IncomingKey: func(id string) string { return "incoming/" + id },
	}, d
}
