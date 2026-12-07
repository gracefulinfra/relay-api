package media

import (
	"context"
	"errors"
	"io"
	"strings"

	"github.com/tus/tusd/v2/pkg/handler"
)

// ErrMasterExists is returned when a write would replace an existing master object. Masters are
// immutable (ADR 0006 V1, conventions rule 5): the code path refuses, whoever asks.
var ErrMasterExists = errors.New("media: object already exists with different content")

// ObjectStore is the part of object storage the finalizer uses. Production is S3 (SeaweedFS in the dev
// stack); tests use a directory.
type ObjectStore interface {
	// Open streams the object.
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	// Size reports the object's size, or ok=false when the key is absent.
	Size(ctx context.Context, key string) (size int64, ok bool, err error)
	// Copy writes dst from src. Callers check that dst is absent first (see Finalizer.publish).
	Copy(ctx context.Context, src, dst string) error
	// Delete removes the object. A missing key is not an error.
	Delete(ctx context.Context, key string) error
}

// Backend ties the tus data store (where incoming bytes go) to the object store (where the finalizer reads
// them and writes the immutable key).
type Backend struct {
	// Tus is the tusd store: S3 in production.
	Tus handler.DataStore
	// Objects reads incoming objects and writes masters.
	Objects ObjectStore
	// IncomingKey maps a tus store upload ID to the incoming object's key.
	IncomingKey func(storeID string) string
}

// terminate aborts a store upload and removes whatever it holds (a multipart upload, its parts).
func (b Backend) terminate(ctx context.Context, storeID string) error {
	up, err := b.Tus.GetUpload(ctx, storeID)
	if errors.Is(err, handler.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if t, ok := b.Tus.(handler.TerminaterDataStore); ok {
		err = t.AsTerminatableUpload(up).Terminate(ctx)
		if errors.Is(err, handler.ErrNotFound) {
			return nil
		}
		return err
	}
	return nil
}

// s3IncomingKey is the object key the tusd S3 store uses: prefix plus the part of the store ID before '+'
// (the rest is the multipart upload ID).
func s3IncomingKey(prefix string) func(string) string {
	return func(storeID string) string {
		obj, _, _ := strings.Cut(storeID, "+")
		return prefix + obj
	}
}
