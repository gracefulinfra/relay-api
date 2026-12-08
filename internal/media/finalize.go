package media

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/gracefulinfra/relay-api/internal/media/mediadb"
	"github.com/gracefulinfra/relay-api/internal/platform/audit"
	"github.com/gracefulinfra/relay-api/internal/platform/db"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
)

// EventAssetUploaded is the outbox event P1-05 turns into the probe job (M5). It is written in the same
// transaction that moves the asset to `uploaded` (M2).
const EventAssetUploaded = "media.asset.uploaded"

const (
	maxAttempts = 10
	lease       = 15 * time.Minute // a claimed upload is not offered again until the lease passes
	batch       = 5
)

// Finalizer completes uploads whose bytes have arrived (M2). Every step is safe to repeat, so any crash
// is recovered by the next run: the upload row is claimed with a lease, the object is verified and copied
// to its immutable key (an existing identical key is accepted, a different one refused), and one
// transaction records the result and the outbox event. Only after that commit is the incoming object deleted.
type Finalizer struct {
	Svc     *Service
	Backend Backend
	// Interval is the poll period; a Kick runs the finalizer sooner.
	Interval time.Duration
	Log      *slog.Logger

	kick chan struct{}
}

// NewFinalizer returns a finalizer polling every 5 seconds.
func NewFinalizer(svc *Service, b Backend, log *slog.Logger) *Finalizer {
	return &Finalizer{Svc: svc, Backend: b, Interval: 5 * time.Second, Log: log, kick: make(chan struct{}, 1)}
}

// Kick asks for a run now. It never blocks.
func (f *Finalizer) Kick() {
	select {
	case f.kick <- struct{}{}:
	default:
	}
}

// Run polls until ctx ends.
func (f *Finalizer) Run(ctx context.Context) error {
	t := time.NewTicker(f.Interval)
	defer t.Stop()
	for {
		if _, err := f.RunOnce(ctx); err != nil && ctx.Err() == nil {
			f.Log.ErrorContext(ctx, "media finalizer", slog.Any("error", err))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		case <-f.kick:
		}
	}
}

// RunOnce does one pass: recover idle uploads, expire abandoned ones, finalize complete ones. It returns
// how many uploads reached a final state.
func (f *Finalizer) RunOnce(ctx context.Context) (int, error) {
	var errs []error
	n := 0
	if err := f.recoverIdle(ctx); err != nil {
		errs = append(errs, err)
	}
	if c, err := f.expire(ctx); err != nil {
		errs = append(errs, err)
	} else {
		n += c
	}
	for {
		rows, err := f.claim(ctx)
		if err != nil {
			errs = append(errs, err)
			break
		}
		if len(rows) == 0 {
			break
		}
		for _, row := range rows {
			if f.finalize(ctx, row) {
				n++
			}
		}
	}
	return n, errors.Join(errs...)
}

// claim leases a batch of due uploads in a short transaction.
func (f *Finalizer) claim(ctx context.Context) ([]mediadb.MediaUpload, error) {
	var rows []mediadb.MediaUpload
	err := inTx(ctx, f.Svc.Pool, func(ctx context.Context, q db.Queryer) error {
		mq := mediadb.New(q)
		var err error
		if rows, err = mq.ClaimFinalizing(ctx, batch); err != nil {
			return err
		}
		for _, r := range rows {
			if err := mq.DeferUploadCheck(ctx, mediadb.DeferUploadCheckParams{AssetID: r.AssetID, NextAttemptAt: f.Svc.now().Add(lease)}); err != nil {
				return err
			}
		}
		return nil
	})
	return rows, err
}

// recoverIdle finds open uploads that went quiet with their last byte stored but the completion never
// recorded (a crash between the storage write and the row update) and moves them to finalizing.
func (f *Finalizer) recoverIdle(ctx context.Context) error {
	return inTx(ctx, f.Svc.Pool, func(ctx context.Context, tx db.Queryer) error {
		q := mediadb.New(tx)
		rows, err := q.ClaimIdleOpenUploads(ctx, 20)
		if err != nil {
			return err
		}
		for _, r := range rows {
			size, ok, err := f.Backend.Objects.Size(ctx, f.Backend.IncomingKey(*r.StoreID))
			if err != nil {
				f.Log.WarnContext(ctx, "media: check idle upload", slog.String("asset", r.AssetID.String()), slog.Any("error", err))
			}
			if err == nil && ok && size == r.DeclaredBytes {
				if _, err := q.MarkUploadFinalizing(ctx, r.AssetID); err != nil {
					return err
				}
				continue
			}
			if err := q.DeferUploadCheck(ctx, mediadb.DeferUploadCheckParams{AssetID: r.AssetID, NextAttemptAt: f.Svc.now().Add(10 * time.Minute)}); err != nil {
				return err
			}
		}
		return nil
	})
}

// expire abandons uploads past their expiry (M3) and removes their partial storage.
func (f *Finalizer) expire(ctx context.Context) (int, error) {
	var stores []string
	n := 0
	err := inTx(ctx, f.Svc.Pool, func(ctx context.Context, tx db.Queryer) error {
		q := mediadb.New(tx)
		rows, err := q.ClaimExpiredUploads(ctx, 50)
		if err != nil {
			return err
		}
		for _, r := range rows {
			if _, err := q.SetAssetExpired(ctx, r.AssetID); err != nil {
				return err
			}
			if err := q.FinishUpload(ctx, mediadb.FinishUploadParams{AssetID: r.AssetID, State: "abandoned"}); err != nil {
				return err
			}
			if r.StoreID != nil {
				stores = append(stores, *r.StoreID)
			}
			n++
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	for _, id := range stores { // after the commit; the bucket lifecycle rule catches any that fail
		if err := f.Backend.terminate(ctx, id); err != nil {
			f.Log.WarnContext(ctx, "media: abort expired upload", slog.String("store_id", id), slog.Any("error", err))
		}
	}
	return n, nil
}

// finalize handles one claimed upload and reports whether it reached a final state.
func (f *Finalizer) finalize(ctx context.Context, row mediadb.MediaUpload) bool {
	err := f.finalizeOnce(ctx, row)
	if err == nil {
		return true
	}
	var rej *rejection
	if errors.As(err, &rej) {
		if err := f.reject(ctx, row, rej); err != nil {
			f.Log.ErrorContext(ctx, "media: reject upload", slog.String("asset", row.AssetID.String()), slog.Any("error", err))
			return false
		}
		return true
	}
	f.Log.ErrorContext(ctx, "media: finalize upload", slog.String("asset", row.AssetID.String()), slog.Int("attempt", int(row.Attempts)+1), slog.Any("error", err))
	if int(row.Attempts)+1 >= maxAttempts {
		rej := &rejection{status: http.StatusInternalServerError, slug: "finalize-failed", title: "Upload could not be finalized",
			detail: "The stored file could not be verified and saved. Upload it again."}
		if err := f.reject(ctx, row, rej); err != nil {
			f.Log.ErrorContext(ctx, "media: reject upload", slog.String("asset", row.AssetID.String()), slog.Any("error", err))
		}
		return false
	}
	delay := min(5*time.Second<<min(row.Attempts, 10), time.Hour)
	msg := err.Error()
	if err := mediadb.New(f.Svc.Pool).RetryUploadLater(ctx, mediadb.RetryUploadLaterParams{AssetID: row.AssetID, LastError: &msg, NextAttemptAt: f.Svc.now().Add(delay)}); err != nil {
		f.Log.ErrorContext(ctx, "media: schedule retry", slog.Any("error", err))
	}
	return false
}

// rejection is a policy failure: the asset is rejected, not retried.
type rejection struct {
	status              int
	slug, title, detail string
	bytes               int64
	sha256              string
}

func (r *rejection) Error() string { return r.slug + ": " + r.detail }

func (f *Finalizer) finalizeOnce(ctx context.Context, row mediadb.MediaUpload) error {
	if row.StoreID == nil {
		return errors.New("upload has no storage")
	}
	q := mediadb.New(f.Svc.Pool)
	asset, err := q.GetAsset(ctx, row.AssetID)
	if err != nil {
		return fmt.Errorf("load asset: %w", err)
	}
	if asset.ProcessingState != "uploading" {
		// Finalized by an earlier run whose lease we inherited: nothing left but the bookkeeping.
		return q.FinishUpload(ctx, mediadb.FinishUploadParams{AssetID: row.AssetID, State: "done"})
	}
	src := f.Backend.IncomingKey(*row.StoreID)

	declared := *asset.DeclaredBytes // uploads always declare a size (a table constraint)
	sum, size, head, err := f.digest(ctx, src, declared)
	if err != nil {
		return err
	}
	if size != declared {
		return &rejection{status: http.StatusBadRequest, slug: "upload-size-mismatch", title: "Upload size mismatch", bytes: size, sha256: sum,
			detail: fmt.Sprintf("%d bytes were declared and the stored file has %d.", declared, size)}
	}
	if !sniffOK(asset.Role, head) {
		return &rejection{status: http.StatusUnsupportedMediaType, slug: "unsupported-media-type", title: "Unsupported media type", bytes: size, sha256: sum,
			detail: "The file's content does not look like an accepted " + asset.Role + " format."}
	}
	if dup, err := q.DuplicateAsset(ctx, mediadb.DuplicateAssetParams{EpisodeID: asset.EpisodeID, Role: asset.Role, Sha256: &sum, ID: asset.ID}); err == nil {
		return duplicate(dup, size, sum)
	} else if !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("check duplicate: %w", err)
	}

	key := masterKey(asset.Role, asset.ShowID.String(), asset.EpisodeID.String(), asset.ID.String(), int(asset.Version), sum, asset.FileName)
	if err := f.publish(ctx, src, key, sum, size); err != nil {
		return err
	}
	err = inTx(ctx, f.Svc.Pool, func(ctx context.Context, tx db.Queryer) error {
		tq := mediadb.New(tx)
		cur, err := tq.GetAssetForUpdate(ctx, asset.ID)
		if err != nil {
			return err
		}
		if cur.ProcessingState != "uploading" {
			return nil
		}
		if _, err := tq.SetAssetUploaded(ctx, mediadb.SetAssetUploadedParams{ID: asset.ID, Bytes: &size, Sha256: &sum, StorageKey: &key}); err != nil {
			return err
		}
		payload, _ := json.Marshal(map[string]any{"assetId": asset.ID, "episodeId": asset.EpisodeID, "showId": asset.ShowID,
			"role": asset.Role, "version": asset.Version, "bytes": size, "sha256": sum, "storageKey": key})
		if err := tq.InsertOutbox(ctx, mediadb.InsertOutboxParams{EventType: EventAssetUploaded, AggregateID: asset.ID, Payload: payload}); err != nil {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Event{Action: "media.asset.uploaded", ResourceType: "asset", ResourceID: asset.ID.String(),
			After: map[string]any{"sha256": sum, "bytes": size, "storageKey": key}}); err != nil {
			return err
		}
		return tq.FinishUpload(ctx, mediadb.FinishUploadParams{AssetID: asset.ID, State: "done"})
	})
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		// Another upload of the same bytes won the race for the unique (episode, role, sha256) row.
		if dup, derr := q.DuplicateAsset(ctx, mediadb.DuplicateAssetParams{EpisodeID: asset.EpisodeID, Role: asset.Role, Sha256: &sum, ID: asset.ID}); derr == nil {
			return duplicate(dup, size, sum)
		}
	}
	if err != nil {
		return fmt.Errorf("record upload: %w", err)
	}
	// Only now is the incoming copy redundant. A failure here leaves a stray object that the bucket
	// lifecycle rule expires; it can never delete a master (different prefix).
	f.deleteIncoming(ctx, src)
	return nil
}

// deleteIncoming removes the incoming object and tusd's metadata object next to it. Failures are logged:
// the bucket lifecycle rule expires strays, and the prefix never holds a master.
func (f *Finalizer) deleteIncoming(ctx context.Context, key string) {
	for _, k := range []string{key, key + ".info"} {
		if err := f.Backend.Objects.Delete(ctx, k); err != nil {
			f.Log.WarnContext(ctx, "media: delete incoming object", slog.String("key", k), slog.Any("error", err))
		}
	}
}

func duplicate(existing uuid.UUID, size int64, sum string) *rejection {
	return &rejection{status: http.StatusConflict, slug: "duplicate-upload", title: "Duplicate upload", bytes: size, sha256: sum,
		detail: "The same file is already uploaded as asset " + existing.String() + ". Use that asset."}
}

// digest streams the object through SHA-256 and returns the hex digest, the byte count and the first
// bytes. It reads at most limit+1 bytes, so an oversized object cannot make the hash run unbounded.
func (f *Finalizer) digest(ctx context.Context, key string, limit int64) (string, int64, []byte, error) {
	rc, err := f.Backend.Objects.Open(ctx, key)
	if err != nil {
		return "", 0, nil, fmt.Errorf("open incoming object: %w", err)
	}
	defer func() { _ = rc.Close() }()
	h := sha256.New()
	hw := &headWriter{max: 512}
	n, err := io.Copy(io.MultiWriter(h, hw), io.LimitReader(rc, limit+1))
	if err != nil {
		return "", 0, nil, fmt.Errorf("read incoming object: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), n, hw.buf, nil
}

type headWriter struct {
	buf []byte
	max int
}

func (w *headWriter) Write(p []byte) (int, error) {
	if room := w.max - len(w.buf); room > 0 {
		w.buf = append(w.buf, p[:min(room, len(p))]...)
	}
	return len(p), nil
}

// PublishMaster is publish for callers outside the package (tests): it exposes the refusal to replace an
// existing master.
func (f *Finalizer) PublishMaster(ctx context.Context, src, dst, sum string, size int64) error {
	return f.publish(ctx, src, dst, sum, size)
}

// publish writes the master to its immutable key once. If the key already holds the same bytes (a retry
// after a crash) that is success; if it holds anything else the write is refused (V1).
func (f *Finalizer) publish(ctx context.Context, src, dst, sum string, size int64) error {
	have, exists, err := f.Backend.Objects.Size(ctx, dst)
	if err != nil {
		return fmt.Errorf("check master key: %w", err)
	}
	if exists {
		if have != size {
			return fmt.Errorf("%w: %s", ErrMasterExists, dst)
		}
		got, _, _, err := f.digest(ctx, dst, size)
		if err != nil {
			return err
		}
		if got != sum {
			return fmt.Errorf("%w: %s", ErrMasterExists, dst)
		}
		return nil
	}
	if err := f.Backend.Objects.Copy(ctx, src, dst); err != nil {
		return fmt.Errorf("copy to master key: %w", err)
	}
	return nil
}

// reject records a policy failure: the asset becomes `rejected` with a problem, the upload is done, and
// the incoming object is deleted.
func (f *Finalizer) reject(ctx context.Context, row mediadb.MediaUpload, rej *rejection) error {
	p := problem.New(rej.status, rej.slug, rej.title, rej.detail)
	raw, _ := json.Marshal(p)
	var bytes *int64
	if rej.bytes > 0 {
		bytes = &rej.bytes
	}
	var sum *string
	if rej.sha256 != "" {
		sum = &rej.sha256
	}
	err := inTx(ctx, f.Svc.Pool, func(ctx context.Context, tx db.Queryer) error {
		q := mediadb.New(tx)
		if _, err := q.SetAssetRejected(ctx, mediadb.SetAssetRejectedParams{ID: row.AssetID, Problem: raw, Bytes: bytes, Sha256: sum}); err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		if err := audit.Write(ctx, tx, audit.Event{Action: "media.upload.reject", ResourceType: "asset", ResourceID: row.AssetID.String(),
			After: map[string]any{"reason": rej.slug}}); err != nil {
			return err
		}
		return q.FinishUpload(ctx, mediadb.FinishUploadParams{AssetID: row.AssetID, State: "done"})
	})
	if err != nil {
		return err
	}
	if row.StoreID != nil {
		f.deleteIncoming(ctx, f.Backend.IncomingKey(*row.StoreID))
	}
	return nil
}
