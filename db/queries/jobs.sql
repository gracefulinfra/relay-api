-- name: InsertJob :one
-- Returns no row when an active job already exists for the same subject, kind and input.
INSERT INTO platform.jobs (id, kind, show_id, subject_type, subject_id, input_hash, spec, created_by)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
ON CONFLICT (subject_id, kind, input_hash) WHERE state IN ('queued', 'running') DO NOTHING
RETURNING *;

-- name: GetActiveJob :one
SELECT * FROM platform.jobs WHERE subject_id = $1 AND kind = $2 AND input_hash = $3 AND state IN ('queued', 'running');

-- name: GetJob :one
SELECT * FROM platform.jobs WHERE id = $1;

-- name: GetJobForUpdate :one
SELECT * FROM platform.jobs WHERE id = $1 FOR UPDATE;

-- name: ListJobs :many
SELECT * FROM platform.jobs
WHERE (sqlc.arg(all_shows)::boolean OR show_id = ANY(sqlc.arg(show_ids)::uuid[]))
  AND (sqlc.narg(show_id)::uuid IS NULL OR show_id = sqlc.narg(show_id))
  AND (sqlc.narg(subject_id)::uuid IS NULL OR subject_id = sqlc.narg(subject_id))
  AND (sqlc.narg(kind)::text IS NULL OR kind = sqlc.narg(kind))
  AND (sqlc.narg(state)::text IS NULL OR state = sqlc.narg(state))
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL
       OR (created_at, id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg(max_rows);

-- name: MarkSubmitted :execrows
-- Only the attempt that was submitted moves, and only from queued: a callback may already have finished it.
UPDATE platform.jobs
SET state = 'running', workflow_name = sqlc.arg(workflow_name), started_at = now(), last_error = NULL, updated_at = now()
WHERE id = sqlc.arg(id) AND attempt = sqlc.arg(attempt) AND state = 'queued';

-- name: NoteJobError :exec
UPDATE platform.jobs SET last_error = $3, updated_at = now() WHERE id = $1 AND attempt = $2 AND state IN ('queued', 'running');

-- name: SetJobResult :exec
-- Records the reported inventory; the job stays running until the outputs are verified.
UPDATE platform.jobs
SET result = $2, detail = $4, state = 'running', workflow_name = coalesce(workflow_name, $3), started_at = coalesce(started_at, now()), updated_at = now()
WHERE id = $1;

-- name: FinishJob :one
UPDATE platform.jobs
SET state = sqlc.arg(state), problem = sqlc.narg(problem), last_error = sqlc.narg(last_error),
    workflow_name = coalesce(workflow_name, sqlc.narg(workflow_name)), finished_at = now(), updated_at = now()
WHERE id = sqlc.arg(id) AND state IN ('queued', 'running')
RETURNING *;

-- name: RetryJob :one
UPDATE platform.jobs
SET state = 'queued', attempt = attempt + 1, workflow_name = NULL, result = NULL, detail = NULL, problem = NULL, last_error = NULL,
    started_at = NULL, finished_at = NULL, updated_at = now()
WHERE id = $1 AND state IN ('failed', 'cancelled')
RETURNING *;

-- name: StaleActiveJobs :many
-- Jobs the reconciler should look at: active and untouched since the cut-off, least recently touched first.
SELECT * FROM platform.jobs WHERE state IN ('queued', 'running') AND updated_at < $1 ORDER BY updated_at LIMIT $2;

-- name: TouchJob :exec
UPDATE platform.jobs SET updated_at = now() WHERE id = $1;

-- name: CountJobs :many
SELECT kind, state, count(*) AS total FROM platform.jobs WHERE state IN ('queued', 'running', 'failed') GROUP BY kind, state;
