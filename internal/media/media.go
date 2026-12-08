// Package media owns immutable, versioned, checksummed media assets and the resumable uploads that create
// them (P1-04); processing jobs arrive with P1-05 and P1-06.
//
// It owns the PostgreSQL schema `media` and nothing else: other modules reach its data only through the
// Go interface this package exports, never through its tables (conventions, architecture rule 3).
//
// Flow of one upload (state machine §3):
//
//  1. createUpload (M1) records an `uploading` asset version and an upload row in the request
//     transaction, and answers with the tus URL /v0/uploads/{assetId}. It makes no storage call.
//  2. The tus handler (tus.go) authorizes every request against the stored upload owner and show, creates
//     the storage multipart upload on first use, and receives the bytes. When the last byte arrives the
//     upload row moves to `finalizing`.
//  3. The Finalizer (finalize.go) streams the object through SHA-256, applies the policy, writes the
//     master once to an immutable key, moves the asset to `uploaded` (M2) and writes the
//     `media.asset.uploaded` event to the outbox in the same transaction. P1-05 turns that event into the
//     probe job (M5). Every step is idempotent, so a crash at any point is retried.
package media

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oapi-codegen/nullable"

	"github.com/gracefulinfra/relay-api/internal/media/mediadb"
	"github.com/gracefulinfra/relay-api/internal/platform/audit"
	"github.com/gracefulinfra/relay-api/internal/platform/auth"
	"github.com/gracefulinfra/relay-api/internal/platform/db"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
)

const defaultLimit, maxLimit = 25, 100

// UploadsPath is where the tus handler is mounted. It lives under /v0 so the Gateway routes it.
const UploadsPath = "/v0/uploads/"

// Config holds the upload policy. Zero values are replaced by Defaults in New.
type Config struct {
	// MaxUploadBytes caps the declared size of one upload. S3 copies objects of up to 5 GiB in one call,
	// and finalization copies, so this is also the ceiling (follow-up: multipart copy).
	MaxUploadBytes int64
	// UploadTTL is how long an incomplete upload stays resumable (M3).
	UploadTTL time.Duration
	// MaxOpenUploads caps a user's unfinished uploads.
	MaxOpenUploads int
	// MaxChunkBytes caps the body of one tus PATCH. Progress up to the cap is kept.
	MaxChunkBytes int64
	// PublicURL is the externally visible origin of this API, used to build upload URLs.
	PublicURL string
}

// Defaults returns the policy used when nothing is configured.
func Defaults() Config {
	return Config{
		MaxUploadBytes: 5 << 30,
		UploadTTL:      7 * 24 * time.Hour,
		MaxOpenUploads: 5,
		MaxChunkBytes:  128 << 20,
		PublicURL:      "http://localhost:8080",
	}
}

// Episodes resolves an episode to its show (catalog.Service implements it).
type Episodes interface {
	ShowForEpisode(ctx context.Context, id uuid.UUID) (show uuid.UUID, found bool, err error)
}

// Service implements the media operations of the contract and the read models other modules use.
type Service struct {
	Pool     *pgxpool.Pool
	Episodes Episodes
	Config   Config
	Now      func() time.Time
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) q(ctx context.Context) (*mediadb.Queries, db.Queryer) {
	dbq := db.Querier(ctx, s.Pool)
	return mediadb.New(dbq), dbq
}

func actorID(ctx context.Context) (uuid.UUID, error) {
	a, ok := auth.ActorFrom(ctx)
	if !ok {
		return uuid.Nil, problem.Err(problem.Unauthorized())
	}
	id, err := uuid.Parse(a.ID)
	if err != nil {
		return uuid.Nil, problem.Err(problem.Unauthorized())
	}
	return id, nil
}

func badRequest(format string, a ...any) error {
	return problem.Err(problem.BadRequest(fmt.Sprintf(format, a...)))
}

func notFound(what string) error { return problem.Err(problem.NotFound("No such " + what + ".")) }

var fileNameRE = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// atomic runs a mutating operation in a savepoint of the request transaction, so an operation that
// answers with a problem leaves nothing behind (the idempotency middleware commits 4xx answers).
func atomic[T any](ctx context.Context, pool *pgxpool.Pool, fn func(context.Context) (T, error)) (T, error) {
	var zero T
	var tx pgx.Tx
	var err error
	if outer, ok := db.TxFrom(ctx); ok {
		tx, err = outer.Begin(ctx)
	} else {
		tx, err = pool.Begin(ctx)
	}
	if err != nil {
		return zero, fmt.Errorf("begin: %w", err)
	}
	v, err := fn(db.WithTx(ctx, tx))
	if err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return zero, err
	}
	if err := tx.Commit(ctx); err != nil {
		return zero, fmt.Errorf("commit: %w", err)
	}
	return v, nil
}

// CreateUpload implements createUpload (M1).
func (s *Service) CreateUpload(ctx context.Context, req relayapi.CreateUploadRequestObject) (relayapi.CreateUploadResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.CreateUploadResponseObject, error) {
		return s.createUpload(ctx, req)
	})
}

func (s *Service) createUpload(ctx context.Context, req relayapi.CreateUploadRequestObject) (relayapi.CreateUploadResponseObject, error) {
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	role := string(b.Role)
	if role != "master" && role != "artwork" {
		return nil, badRequest("role must be master or artwork")
	}
	if !fileNameRE.MatchString(b.FileName) || len(b.FileName) > 255 {
		return nil, badRequest("fileName must be 1-255 characters of letters, digits, '.', '_' and '-'")
	}
	edition := "standard"
	if b.Edition != nil {
		if !b.Edition.Valid() {
			return nil, badRequest("edition is not valid")
		}
		edition = string(*b.Edition)
	}
	if b.Bytes < 1 {
		return nil, badRequest("bytes must be at least 1")
	}
	if b.Bytes > s.Config.MaxUploadBytes {
		return nil, problem.Err(problem.New(http.StatusRequestEntityTooLarge, "upload-too-large", "Upload too large",
			fmt.Sprintf("The declared size %d bytes is above the limit of %d bytes.", b.Bytes, s.Config.MaxUploadBytes)))
	}
	mime, ok := allowedMIME(role, b.Mime)
	if !ok {
		return nil, problem.Err(problem.New(http.StatusUnsupportedMediaType, "unsupported-media-type", "Unsupported media type",
			fmt.Sprintf("%q is not accepted for the %s role.", b.Mime, role)))
	}
	owner, err := actorID(ctx)
	if err != nil {
		return nil, err
	}
	show, found, err := s.Episodes.ShowForEpisode(ctx, req.EpisodeId)
	if err != nil {
		return nil, fmt.Errorf("resolve episode: %w", err)
	}
	if !found {
		return nil, notFound("episode")
	}

	q, dbq := s.q(ctx)
	open, err := q.CountOpenUploads(ctx, owner)
	if err != nil {
		return nil, fmt.Errorf("count uploads: %w", err)
	}
	if open >= int64(s.Config.MaxOpenUploads) {
		return nil, problem.Err(problem.New(http.StatusTooManyRequests, "too-many-uploads", "Too many open uploads",
			fmt.Sprintf("You have %d unfinished uploads. Finish or abandon one first.", open)))
	}

	lineage, version := uuid.New(), int32(1)
	if b.LineageId != nil {
		li, err := q.LineageInfo(ctx, *b.LineageId)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, notFound("lineage")
		}
		if err != nil {
			return nil, fmt.Errorf("lineage: %w", err)
		}
		if li.EpisodeID != req.EpisodeId || li.Role != role {
			return nil, problem.Err(problem.Conflict("The lineage belongs to a different episode or role."))
		}
		lineage, version = *b.LineageId, li.LatestVersion+1
	}

	asset, err := q.InsertAsset(ctx, mediadb.InsertAssetParams{
		ShowID: show, EpisodeID: req.EpisodeId, LineageID: lineage, Version: version, Role: role, Edition: edition,
		FileName: b.FileName, DeclaredMime: mime, DeclaredBytes: &b.Bytes, CreatedBy: owner,
	})
	if err != nil {
		var pe *pgconn.PgError
		if errors.As(err, &pe) && pe.Code == "23505" {
			return nil, problem.Err(problem.Conflict("Another upload of this lineage is in progress. Retry."))
		}
		return nil, fmt.Errorf("insert asset: %w", err)
	}
	expires := s.now().Add(s.Config.UploadTTL)
	if _, err := q.InsertUpload(ctx, mediadb.InsertUploadParams{
		AssetID: asset.ID, OwnerID: owner, ShowID: show, EpisodeID: req.EpisodeId, DeclaredBytes: b.Bytes, ExpiresAt: expires,
	}); err != nil {
		return nil, fmt.Errorf("insert upload: %w", err)
	}
	if err := audit.Write(ctx, dbq, audit.Event{Actor: owner, Action: "media.upload.create", ResourceType: "asset", ResourceID: asset.ID.String(),
		After: map[string]any{"episodeId": req.EpisodeId, "showId": show, "lineageId": lineage, "version": version, "role": role, "bytes": b.Bytes}}); err != nil {
		return nil, err
	}

	url := strings.TrimRight(s.Config.PublicURL, "/") + UploadsPath + asset.ID.String()
	return relayapi.CreateUpload201JSONResponse{
		Body: relayapi.UploadSession{
			AssetId:       nullable.NewNullableWithValue(asset.ID),
			UploadUrl:     url,
			TusVersion:    relayapi.UploadSessionTusVersion("1.0.0"),
			ExpiresAt:     expires,
			MaxChunkBytes: int(s.Config.MaxChunkBytes),
		},
		Headers: relayapi.CreateUpload201ResponseHeaders{Location: &url},
	}, nil
}

// GetAsset implements getAsset.
func (s *Service) GetAsset(ctx context.Context, req relayapi.GetAssetRequestObject) (relayapi.GetAssetResponseObject, error) {
	q, _ := s.q(ctx)
	a, err := q.GetAsset(ctx, req.AssetId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, notFound("asset")
	}
	if err != nil {
		return nil, fmt.Errorf("get asset: %w", err)
	}
	return relayapi.GetAsset200JSONResponse(toAsset(a)), nil
}

type assetCursor struct {
	At time.Time `json:"t"`
	ID uuid.UUID `json:"id"`
}

// ListEpisodeAssets implements listEpisodeAssets, newest first.
func (s *Service) ListEpisodeAssets(ctx context.Context, req relayapi.ListEpisodeAssetsRequestObject) (relayapi.ListEpisodeAssetsResponseObject, error) {
	p := mediadb.ListEpisodeAssetsParams{EpisodeID: req.EpisodeId}
	limit := defaultLimit
	if l := req.Params.Limit; l != nil {
		limit = min(max(int(*l), 1), maxLimit)
	}
	p.MaxRows = int32(limit) + 1 //nolint:gosec // limit <= 100
	if c := req.Params.Cursor; c != nil && *c != "" {
		raw, err := base64.RawURLEncoding.DecodeString(*c)
		var cur assetCursor
		if err != nil || json.Unmarshal(raw, &cur) != nil {
			return nil, badRequest("cursor is not valid")
		}
		p.AfterCreatedAt, p.AfterID = &cur.At, uuid.NullUUID{UUID: cur.ID, Valid: true}
	}
	if v := req.Params.Role; v != nil {
		if !v.Valid() {
			return nil, badRequest("role is not valid")
		}
		p.Role = new(string(*v))
	}
	if v := req.Params.ProcessingState; v != nil {
		if !v.Valid() {
			return nil, badRequest("processingState is not valid")
		}
		p.ProcessingState = new(string(*v))
	}
	if v := req.Params.LineageId; v != nil {
		p.LineageID = uuid.NullUUID{UUID: *v, Valid: true}
	}
	if _, found, err := s.Episodes.ShowForEpisode(ctx, req.EpisodeId); err != nil {
		return nil, fmt.Errorf("resolve episode: %w", err)
	} else if !found {
		return nil, notFound("episode")
	}
	q, _ := s.q(ctx)
	rows, err := q.ListEpisodeAssets(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("list assets: %w", err)
	}
	next := nullable.NewNullNullable[string]()
	if len(rows) > limit {
		last := rows[limit-1]
		raw, _ := json.Marshal(assetCursor{At: last.CreatedAt, ID: last.ID})
		next = nullable.NewNullableWithValue(base64.RawURLEncoding.EncodeToString(raw))
		rows = rows[:limit]
	}
	out := relayapi.ListEpisodeAssets200JSONResponse{Items: make([]relayapi.MediaAsset, 0, len(rows)), NextCursor: next}
	for _, r := range rows {
		out.Items = append(out.Items, toAsset(r))
	}
	return out, nil
}

// ShowForAsset resolves an asset to its show: the authorization resolver for the {assetId} path parameter.
func (s *Service) ShowForAsset(ctx context.Context, id uuid.UUID) (uuid.UUID, bool, error) {
	q, _ := s.q(ctx)
	a, err := q.GetAsset(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	return a.ShowID, err == nil, err
}

// Asset is the read model other modules use (the pipeline, the feed builder).
type Asset struct {
	ID, ShowID, EpisodeID, LineageID uuid.UUID
	Version                          int
	Role, Edition, FileName          string
	Bytes                            int64
	SHA256, StorageKey               string
	ProcessingState                  string
}

// AssetByID returns one asset version, or found=false.
func (s *Service) AssetByID(ctx context.Context, id uuid.UUID) (Asset, bool, error) {
	q, _ := s.q(ctx)
	a, err := q.GetAsset(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Asset{}, false, nil
	}
	if err != nil {
		return Asset{}, false, err
	}
	out := Asset{ID: a.ID, ShowID: a.ShowID, EpisodeID: a.EpisodeID, LineageID: a.LineageID, Version: int(a.Version),
		Role: a.Role, Edition: a.Edition, FileName: a.FileName, ProcessingState: a.ProcessingState}
	if a.Bytes != nil {
		out.Bytes = *a.Bytes
	}
	if a.Sha256 != nil {
		out.SHA256 = *a.Sha256
	}
	if a.StorageKey != nil {
		out.StorageKey = *a.StorageKey
	}
	return out, true, nil
}

func toAsset(a mediadb.MediaAsset) relayapi.MediaAsset {
	out := relayapi.MediaAsset{
		Id: a.ID, EpisodeId: nullable.NewNullableWithValue(a.EpisodeID), LineageId: a.LineageID, Version: int(a.Version),
		Role: relayapi.AssetRole(a.Role), Edition: relayapi.Edition(a.Edition), FileName: a.FileName, Mime: a.DeclaredMime,
		Format: nullable.NewNullNullable[relayapi.AssetFormat](), MediaType: nullable.NewNullNullable[relayapi.MediaType](),
		Bytes: nullable.NewNullNullable[int64](), Sha256: nullable.NewNullNullable[string](),
		DurationMs: nullable.NewNullNullable[int](), Width: nullable.NewNullNullable[int](), Height: nullable.NewNullNullable[int](),
		BitrateKbps: nullable.NewNullNullable[int](), Language: nullable.NewNullNullable[string](),
		SourceAssetId: nullable.NewNullNullable[uuid.UUID](), Problem: nullable.NewNullNullable[relayapi.Problem](),
		PublicUrl: nullable.NewNullNullable[string](), RetainUntil: nullable.NewNullNullable[time.Time](),
		ProcessingState: relayapi.ProcessingState(a.ProcessingState), CreatedAt: a.CreatedAt, UpdatedAt: a.UpdatedAt,
	}
	if a.Bytes != nil {
		out.Bytes = nullable.NewNullableWithValue(*a.Bytes)
	}
	if a.Sha256 != nil {
		out.Sha256 = nullable.NewNullableWithValue(*a.Sha256)
	}
	if a.Format != nil {
		out.Format = nullable.NewNullableWithValue(relayapi.AssetFormat(*a.Format))
	}
	if a.MediaType != nil {
		out.MediaType = nullable.NewNullableWithValue(relayapi.MediaType(*a.MediaType))
	}
	if a.DurationMs != nil {
		out.DurationMs = nullable.NewNullableWithValue(int(*a.DurationMs))
	}
	if a.Width != nil {
		out.Width = nullable.NewNullableWithValue(int(*a.Width))
	}
	if a.Height != nil {
		out.Height = nullable.NewNullableWithValue(int(*a.Height))
	}
	if a.BitrateKbps != nil {
		out.BitrateKbps = nullable.NewNullableWithValue(int(*a.BitrateKbps))
	}
	if a.Language != nil {
		out.Language = nullable.NewNullableWithValue(*a.Language)
	}
	if a.SourceAssetID.Valid {
		out.SourceAssetId = nullable.NewNullableWithValue(a.SourceAssetID.UUID)
	}
	if a.RetainUntil != nil {
		out.RetainUntil = nullable.NewNullableWithValue(*a.RetainUntil)
	}
	if len(a.Problem) > 0 {
		var p relayapi.Problem
		if json.Unmarshal(a.Problem, &p) == nil {
			out.Problem = nullable.NewNullableWithValue(p)
		}
	}
	return out
}

// inTx runs fn in its own transaction (background work has no request transaction).
func inTx(ctx context.Context, pool *pgxpool.Pool, fn func(context.Context, db.Queryer) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if err := fn(ctx, tx); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}
