-- P1-05: Relay's own record of one unit of background work (decision A7). River dispatches it and Argo
-- Workflows runs it, but this row is the durable job ID, the state operators see, and the idempotency key
-- for its outputs. Forward only; expand/contract compatible (docs/migrations.md).

-- +goose Up
CREATE TABLE platform.jobs (
    -- A UUIDv7: time-ordered like the ULID the design asks for, and the contract's Id type.
    id             uuid        PRIMARY KEY,
    kind           text        NOT NULL CHECK (kind IN
        ('probe', 'encode_audio', 'encode_video', 'transcribe', 'package', 'render_feed', 'submit_destination', 'export')),
    -- The authorization subject: listJobs and retryJob are scoped by show.
    show_id        uuid        NOT NULL,
    subject_type   text        NOT NULL CHECK (subject_type ~ '^[a-z_]+$'),
    subject_id     uuid        NOT NULL,
    input_hash     text        NOT NULL CHECK (input_hash <> ''),
    -- Workflow parameters and the output keys the job is allowed to produce. Fixed at creation.
    spec           jsonb       NOT NULL CHECK (jsonb_typeof(spec) = 'object'),
    state          text        NOT NULL DEFAULT 'queued' CHECK (state IN ('queued', 'running', 'succeeded', 'failed', 'cancelled')),
    -- Starts at 1; an operator retry adds one. Anything reported for an older attempt is ignored.
    attempt        integer     NOT NULL DEFAULT 1 CHECK (attempt >= 1),
    -- The Argo workflow of the current attempt, once it has been submitted.
    workflow_name  text,
    -- The output inventory reported for the current attempt, held until its hashes are verified.
    result         jsonb,
    problem        jsonb       CHECK (problem IS NULL OR jsonb_typeof(problem) = 'object'),
    last_error     text,
    -- Null for jobs the system created from a domain event.
    created_by     uuid,
    created_at     timestamptz NOT NULL DEFAULT now(),
    -- When the current attempt was submitted and when the job reached a final state.
    started_at     timestamptz,
    finished_at    timestamptz,
    updated_at     timestamptz NOT NULL DEFAULT now()
);

-- At most one active job per (subject, kind, input): the database decides, whatever River does.
CREATE UNIQUE INDEX jobs_one_active ON platform.jobs (subject_id, kind, input_hash) WHERE state IN ('queued', 'running');
CREATE INDEX jobs_list ON platform.jobs (created_at DESC, id DESC);
CREATE INDEX jobs_show ON platform.jobs (show_id, created_at DESC);
CREATE INDEX jobs_subject ON platform.jobs (subject_id, created_at DESC);
CREATE INDEX jobs_active ON platform.jobs (updated_at) WHERE state IN ('queued', 'running');

-- +goose Down
DROP TABLE platform.jobs;
