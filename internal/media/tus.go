package media

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/tus/tusd/v2/pkg/handler"
	expslog "golang.org/x/exp/slog"

	"github.com/gracefulinfra/relay-api/internal/media/mediadb"
	"github.com/gracefulinfra/relay-api/internal/platform/auth"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
)

// UploadAccess answers whether a staff user may upload to a show right now (producer or above). It is
// asked on every tus request, with the show stored on the upload, so a revoked grant stops an upload
// that was already started.
type UploadAccess interface {
	CanUpload(ctx context.Context, actor auth.Actor, show uuid.UUID) bool
}

// Uploads is the tus endpoint at UploadsPath. It is not an OpenAPI operation, so it does its own
// authorization: every request (HEAD, PATCH, OPTIONS) is checked against the stored upload's owner and
// show, never against client-supplied metadata. Creation is not offered here: createUpload makes the
// upload, so the declared size, the type and the show come from an authorized API call.
type Uploads struct {
	svc     *Service
	access  UploadAccess
	store   *tusStore
	handler *handler.Handler
	log     *slog.Logger
}

// NewUploads builds the tus handler. kick is called (without blocking) when an upload's bytes are
// complete, so the finalizer can run at once instead of at its next tick.
func NewUploads(svc *Service, b Backend, access UploadAccess, kick func(), log *slog.Logger) (*Uploads, error) {
	store := &tusStore{pool: svc.Pool, backend: b, kick: kick, now: svc.now}
	composer := handler.NewStoreComposer()
	composer.UseCore(store)
	composer.UseLocker(&pgLocker{pool: svc.Pool})
	h, err := handler.NewHandler(handler.Config{
		BasePath:             UploadsPath,
		StoreComposer:        composer,
		MaxSize:              svc.Config.MaxUploadBytes,
		DisableDownload:      true,
		DisableTermination:   true,
		DisableConcatenation: true,
		// CORS is answered by the API's own middleware, which knows the allowed origins.
		Cors:   &handler.CorsConfig{Disable: true},
		Logger: expslog.New(expslog.NewJSONHandler(os.Stderr, &expslog.HandlerOptions{Level: expslog.LevelWarn})),
	})
	if err != nil {
		return nil, fmt.Errorf("media: tus handler: %w", err)
	}
	return &Uploads{svc: svc, access: access, store: store, handler: h, log: log}, nil
}

// ServeHTTP implements http.Handler.
func (u *Uploads) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, UploadsPath)
	switch r.Method {
	case http.MethodHead, http.MethodPatch, http.MethodOptions:
	default:
		w.Header().Set("Allow", "HEAD, PATCH, OPTIONS")
		problem.Write(w, r, problem.New(http.StatusMethodNotAllowed, "method-not-allowed", "Method not allowed",
			"Start an upload with POST /v0/episodes/{episodeId}/uploads, then send HEAD and PATCH to the returned URL."))
		return
	}
	assetID, err := uuid.Parse(id)
	if err != nil {
		problem.Write(w, r, problem.NotFound("No such upload."))
		return
	}
	actor, ok := auth.ActorFrom(r.Context())
	if !ok || actor.Anonymous {
		problem.Write(w, r, problem.Unauthorized())
		return
	}
	row, err := mediadb.New(u.svc.Pool).GetUpload(r.Context(), assetID)
	if errors.Is(err, pgx.ErrNoRows) {
		problem.Write(w, r, problem.NotFound("No such upload."))
		return
	}
	if err != nil {
		u.log.ErrorContext(r.Context(), "load upload", slog.Any("error", err))
		problem.Write(w, r, problem.Internal())
		return
	}
	if !u.allowed(r.Context(), actor, row) {
		problem.Write(w, r, problem.Forbidden())
		return
	}
	if r.Method == http.MethodPatch {
		r.Body = http.MaxBytesReader(w, r.Body, u.svc.Config.MaxChunkBytes)
	}
	// tusd identifies an upload by the whole request path, so the mount prefix is removed first.
	http.StripPrefix(UploadsPath, u.handler).ServeHTTP(w, r)
}

// allowed: the upload's owner (or a network admin), who must still hold at least producer on the stored show.
func (u *Uploads) allowed(ctx context.Context, actor auth.Actor, row mediadb.MediaUpload) bool {
	if !actor.Enabled {
		return false
	}
	if !actor.NetworkAdmin {
		uid, err := uuid.Parse(actor.ID)
		if err != nil || uid != row.OwnerID {
			return false
		}
	}
	return u.access.CanUpload(ctx, actor, row.ShowID)
}

// tusStore adapts the tusd store to the upload rows. The tus ID is the asset ID; the underlying store's own
// ID is created on first use and recorded on the row.
type tusStore struct {
	pool    *pgxpool.Pool
	backend Backend
	kick    func()
	now     func() time.Time
}

func (s *tusStore) NewUpload(context.Context, handler.FileInfo) (handler.Upload, error) {
	return nil, handler.NewError("ERR_CREATION_DISABLED", "uploads are created with the API, not by tus POST", http.StatusMethodNotAllowed)
}

func (s *tusStore) GetUpload(ctx context.Context, id string) (handler.Upload, error) {
	assetID, err := uuid.Parse(id)
	if err != nil {
		return nil, handler.ErrNotFound
	}
	q := mediadb.New(s.pool)
	row, err := q.GetUpload(ctx, assetID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, handler.ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if row.State == "done" || row.State == "abandoned" || (row.State == "open" && !row.ExpiresAt.After(s.now())) {
		return nil, handler.ErrNotFound
	}
	if row.StoreID == nil {
		if row.State != "open" {
			return nil, handler.ErrNotFound
		}
		if row, err = s.create(ctx, q, row); err != nil {
			return nil, err
		}
	}
	inner, err := s.backend.Tus.GetUpload(ctx, *row.StoreID)
	if err != nil {
		return nil, err
	}
	return &tusUpload{Upload: inner, store: s, assetID: assetID}, nil
}

// create makes the storage upload on first use. Two first requests may race; the row update decides the
// winner and the loser throws its storage upload away.
func (s *tusStore) create(ctx context.Context, q *mediadb.Queries, row mediadb.MediaUpload) (mediadb.MediaUpload, error) {
	up, err := s.backend.Tus.NewUpload(ctx, handler.FileInfo{Size: row.DeclaredBytes, MetaData: handler.MetaData{"assetId": row.AssetID.String()}})
	if err != nil {
		return row, err
	}
	info, err := up.GetInfo(ctx)
	if err != nil {
		return row, err
	}
	n, err := q.SetUploadStoreID(ctx, mediadb.SetUploadStoreIDParams{AssetID: row.AssetID, StoreID: &info.ID})
	if err != nil {
		_ = s.backend.terminate(context.WithoutCancel(ctx), info.ID)
		return row, err
	}
	if n == 0 {
		_ = s.backend.terminate(context.WithoutCancel(ctx), info.ID)
	}
	return q.GetUpload(ctx, row.AssetID)
}

// tusUpload presents the store's upload under the asset ID and records completion.
type tusUpload struct {
	handler.Upload
	store   *tusStore
	assetID uuid.UUID
}

func (u *tusUpload) GetInfo(ctx context.Context) (handler.FileInfo, error) {
	info, err := u.Upload.GetInfo(ctx)
	info.ID = u.assetID.String()
	info.Storage = nil // bucket and key are not for clients
	return info, err
}

// WriteChunk stores bytes and records activity, which is how the finalizer's sweep tells an idle upload
// from a busy one.
func (u *tusUpload) WriteChunk(ctx context.Context, offset int64, src io.Reader) (int64, error) {
	n, err := u.Upload.WriteChunk(ctx, offset, src)
	if n > 0 {
		_ = mediadb.New(u.store.pool).TouchUpload(context.WithoutCancel(ctx), u.assetID)
	}
	return n, err
}

// FinishUpload runs once the last byte is stored. It completes the storage upload, then hands the
// upload to the finalizer. If the process dies in between, the finalizer's sweep finds the complete
// object through the open upload's expiry and the offset check (see Finalizer.sweepOpen).
func (u *tusUpload) FinishUpload(ctx context.Context) error {
	if err := u.Upload.FinishUpload(ctx); err != nil {
		return err
	}
	if _, err := mediadb.New(u.store.pool).MarkUploadFinalizing(ctx, u.assetID); err != nil {
		return err
	}
	if u.store.kick != nil {
		u.store.kick()
	}
	return nil
}

func (u *tusUpload) GetReader(context.Context) (io.ReadCloser, error) {
	return nil, handler.NewError("ERR_DOWNLOAD_DISABLED", "uploads cannot be downloaded", http.StatusMethodNotAllowed)
}
