-- P1-04: media assets, tus uploads, outbox. Only internal/media uses these queries.

-- name: LineageInfo :one
-- The lineage's identity and its newest version, or no row for a lineage that does not exist.
SELECT show_id, episode_id, role, max(version)::integer AS latest_version
FROM media.assets
WHERE lineage_id = $1
GROUP BY show_id, episode_id, role;

-- name: InsertAsset :one
INSERT INTO media.assets (show_id, episode_id, lineage_id, version, role, edition, file_name, declared_mime, declared_bytes, processing_state, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, 'uploading', $10)
RETURNING *;

-- name: GetAsset :one
SELECT * FROM media.assets WHERE id = $1;

-- name: GetAssetForUpdate :one
SELECT * FROM media.assets WHERE id = $1 FOR UPDATE;

-- name: ListEpisodeAssets :many
SELECT * FROM media.assets
WHERE episode_id = @episode_id
  AND (sqlc.narg('role')::text IS NULL OR role = sqlc.narg('role'))
  AND (sqlc.narg('lineage_id')::uuid IS NULL OR lineage_id = sqlc.narg('lineage_id'))
  AND (sqlc.narg('processing_state')::text IS NULL OR processing_state = sqlc.narg('processing_state'))
  AND (sqlc.narg('after_created_at')::timestamptz IS NULL OR (created_at, id) < (sqlc.narg('after_created_at')::timestamptz, sqlc.narg('after_id')::uuid))
ORDER BY created_at DESC, id DESC
LIMIT @max_rows;

-- name: DuplicateAsset :one
-- The live asset with the same bytes in the same episode and role, other than $4.
SELECT id FROM media.assets
WHERE episode_id = $1 AND role = $2 AND sha256 = $3 AND id <> $4
  AND processing_state NOT IN ('rejected', 'expired', 'purged')
LIMIT 1;

-- name: SetAssetUploaded :one
-- M2: the object is stored under its immutable key and checksummed. Only an `uploading` asset moves.
UPDATE media.assets
SET processing_state = 'uploaded', bytes = $2, sha256 = $3, storage_key = $4
WHERE id = $1 AND processing_state = 'uploading'
RETURNING *;

-- name: SetAssetRejected :one
UPDATE media.assets
SET processing_state = 'rejected', problem = $2, bytes = $3, sha256 = $4
WHERE id = $1 AND processing_state = 'uploading'
RETURNING *;

-- name: SetAssetExpired :execrows
UPDATE media.assets SET processing_state = 'expired' WHERE id = $1 AND processing_state = 'uploading';

-- name: InsertUpload :one
INSERT INTO media.uploads (asset_id, owner_id, show_id, episode_id, declared_bytes, expires_at)
VALUES ($1, $2, $3, $4, $5, $6)
RETURNING *;

-- name: GetUpload :one
SELECT * FROM media.uploads WHERE asset_id = $1;

-- name: GetUploadForUpdate :one
SELECT * FROM media.uploads WHERE asset_id = $1 FOR UPDATE;

-- name: CountOpenUploads :one
SELECT count(*) FROM media.uploads WHERE owner_id = $1 AND state = 'open' AND expires_at > now();

-- name: SetUploadStoreID :execrows
UPDATE media.uploads SET store_id = $2, updated_at = now() WHERE asset_id = $1 AND store_id IS NULL AND state = 'open';

-- name: MarkUploadFinalizing :execrows
-- Idempotent: tus reports completion once per upload, but a retry of the report must not undo progress.
UPDATE media.uploads SET state = 'finalizing', next_attempt_at = now(), updated_at = now()
WHERE asset_id = $1 AND state = 'open';

-- name: ClaimFinalizing :many
-- Uploads whose bytes are complete and whose finalization is due. SKIP LOCKED lets replicas share the work.
SELECT * FROM media.uploads
WHERE state = 'finalizing' AND next_attempt_at <= now()
ORDER BY next_attempt_at
LIMIT $1
FOR UPDATE SKIP LOCKED;

-- name: ClaimExpiredUploads :many
SELECT * FROM media.uploads
WHERE state = 'open' AND expires_at <= now()
ORDER BY expires_at
LIMIT $1
FOR UPDATE SKIP LOCKED;

-- name: FinishUpload :exec
UPDATE media.uploads SET state = $2, last_error = NULL, updated_at = now() WHERE asset_id = $1;

-- name: RetryUploadLater :exec
UPDATE media.uploads
SET attempts = attempts + 1, last_error = $2, next_attempt_at = $3, updated_at = now()
WHERE asset_id = $1;

-- name: InsertOutbox :exec
INSERT INTO media.outbox (event_type, aggregate_id, payload) VALUES ($1, $2, $3);

-- name: ClaimOutbox :many
-- For the consumer (P1-05): unpublished events, oldest first.
SELECT * FROM media.outbox WHERE published_at IS NULL ORDER BY id LIMIT $1 FOR UPDATE SKIP LOCKED;

-- name: MarkOutboxPublished :exec
UPDATE media.outbox SET published_at = now() WHERE id = ANY($1::bigint[]);

-- name: TouchUpload :exec
UPDATE media.uploads SET updated_at = now() WHERE asset_id = $1;

-- name: ClaimIdleOpenUploads :many
-- Open uploads with storage that have gone quiet: the last byte may have arrived without the completion
-- being recorded (a crash between the two). The finalizer checks the object and recovers them.
SELECT * FROM media.uploads
WHERE state = 'open' AND store_id IS NOT NULL AND expires_at > now()
  AND updated_at < now() - interval '2 minutes' AND next_attempt_at <= now()
ORDER BY updated_at
LIMIT $1
FOR UPDATE SKIP LOCKED;

-- name: DeferUploadCheck :exec
UPDATE media.uploads SET next_attempt_at = $2 WHERE asset_id = $1;

-- name: SetAssetProbing :one
-- M5. Returns no row unless the asset is still `uploaded`.
UPDATE media.assets SET processing_state = 'probing' WHERE id = $1 AND processing_state = 'uploaded' RETURNING id;

-- name: SetAssetReady :execrows
-- M6: the probe accepted the master.
UPDATE media.assets
SET processing_state = 'ready', format = $2, media_type = 'audio', duration_ms = $3, bitrate_kbps = $4
WHERE id = $1 AND processing_state = 'probing';

-- name: SetAssetInvalid :execrows
-- M7: terminal.
UPDATE media.assets SET processing_state = 'rejected', problem = $2 WHERE id = $1 AND processing_state = 'probing';

-- name: RenditionLineage :one
-- The lineage that earlier versions of this master already gave this format, and its newest version.
SELECT r.lineage_id, max(r.version)::integer AS latest_version
FROM media.assets r
JOIN media.assets m ON m.id = r.source_asset_id
WHERE r.role = 'rendition' AND r.format = $1 AND m.lineage_id = $2
GROUP BY r.lineage_id;

-- name: InsertRendition :exec
-- M4: planned from a ready master. The key is fixed now, so every retry writes the same object.
INSERT INTO media.assets (id, show_id, episode_id, lineage_id, version, role, edition, file_name, declared_mime,
    format, media_type, source_asset_id, storage_key, processing_state, created_by)
VALUES ($1, $2, $3, $4, $5, 'rendition', $6, $7, $8, $9, $10, $11, $12, 'queued', $13);

-- name: SetRenditionsProcessing :exec
-- M8.
UPDATE media.assets SET processing_state = 'processing'
WHERE source_asset_id = $1 AND storage_key = ANY(@keys::text[]) AND processing_state = 'queued';

-- name: SetRenditionReady :execrows
-- M9: the stored object was re-read and matches.
UPDATE media.assets
SET processing_state = 'ready', bytes = $3, sha256 = $4, duration_ms = $5, bitrate_kbps = $6, problem = NULL
WHERE source_asset_id = $1 AND storage_key = $2 AND processing_state IN ('queued', 'processing');

-- name: SetRenditionsFailed :exec
-- M10.
UPDATE media.assets SET processing_state = 'failed', problem = $2
WHERE source_asset_id = $1 AND storage_key = ANY(@keys::text[]) AND processing_state IN ('queued', 'processing');

-- name: SetRenditionsQueued :exec
-- M11: a retry of the same job.
UPDATE media.assets SET processing_state = 'queued', problem = NULL
WHERE source_asset_id = $1 AND storage_key = ANY(@keys::text[]) AND processing_state = 'failed';
