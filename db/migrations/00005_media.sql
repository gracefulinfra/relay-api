-- P1-04: media assets (immutable, versioned, checksummed), the tus upload records, and the domain-event
-- outbox P1-05 reads. Forward only; expand/contract compatible with replicas on the previous release
-- (docs/migrations.md).
--
-- `episode_id` and `show_id` carry no foreign key: the catalog owns those tables and a module never
-- references another module's schema (architecture rule 3). The catalog.Service resolves them.

-- +goose Up

-- One immutable file version (ADR 0006 V2). State machine §3.
CREATE TABLE media.assets (
    id               uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    show_id          uuid        NOT NULL,
    episode_id       uuid        NOT NULL,
    -- Shared by every version of one logical asset. A new lineage is a new id.
    lineage_id       uuid        NOT NULL,
    version          integer     NOT NULL CHECK (version >= 1),
    role             text        NOT NULL CHECK (role IN ('master', 'rendition', 'caption', 'thumbnail', 'transcript', 'chapters', 'artwork')),
    edition          text        NOT NULL DEFAULT 'standard' CHECK (edition IN ('standard', 'ad_free', 'bonus')),
    file_name        text        NOT NULL CHECK (file_name ~ '^[A-Za-z0-9._-]+$' AND char_length(file_name) <= 255),
    -- What the client declared. Untrusted: the probe (P1-05) identifies the real format.
    declared_mime    text        NOT NULL CHECK (char_length(declared_mime) BETWEEN 1 AND 255),
    declared_bytes   bigint      NOT NULL CHECK (declared_bytes >= 1),
    -- Set once, when the upload finishes: the stored object's size and SHA-256.
    bytes            bigint      CHECK (bytes >= 1),
    sha256           text        CHECK (sha256 ~ '^[0-9a-f]{64}$'),
    -- The immutable object key in the private media bucket. Never reused, never overwritten (V1).
    storage_key      text,
    format           text,
    media_type       text        CHECK (media_type IN ('audio', 'video', 'text', 'image')),
    duration_ms      bigint      CHECK (duration_ms >= 1),
    width            integer     CHECK (width >= 1),
    height           integer     CHECK (height >= 1),
    bitrate_kbps     integer     CHECK (bitrate_kbps >= 1),
    language         text,
    source_asset_id  uuid        REFERENCES media.assets (id),
    processing_state text        NOT NULL CHECK (processing_state IN
        ('uploading', 'uploaded', 'expired', 'probing', 'queued', 'processing', 'ready', 'rejected', 'failed', 'retired', 'purged')),
    -- problem+json fields (type, title, status, detail) when the asset was rejected or failed.
    problem          jsonb       CHECK (problem IS NULL OR jsonb_typeof(problem) = 'object'),
    retain_until     timestamptz,
    created_by       uuid        NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    UNIQUE (lineage_id, version),
    -- A finished upload has all of its facts; an unfinished one has none.
    CONSTRAINT assets_upload_facts CHECK (
        (processing_state IN ('uploading', 'expired') AND sha256 IS NULL AND storage_key IS NULL)
        OR (processing_state NOT IN ('uploading', 'expired') AND (role <> 'master' OR (sha256 IS NOT NULL AND bytes IS NOT NULL AND storage_key IS NOT NULL)) )
        OR processing_state = 'rejected'
    )
);
CREATE INDEX assets_episode ON media.assets (episode_id, created_at DESC, id DESC);
CREATE INDEX assets_state ON media.assets (processing_state) WHERE processing_state IN ('uploading', 'uploaded', 'probing');

-- Re-uploading the same bytes to the same episode returns the existing asset (P1-04): at most one live
-- row per (episode, role, sha256). A rejected duplicate keeps its row and is not counted.
CREATE UNIQUE INDEX assets_episode_sha256 ON media.assets (episode_id, role, sha256)
    WHERE sha256 IS NOT NULL AND processing_state NOT IN ('rejected', 'expired', 'purged');

-- Masters are immutable (V1): what identifies and locates a version never changes once written, and a
-- fact that has been recorded cannot be replaced. Only the processing state, problem, probe results and
-- retention may change.
-- +goose StatementBegin
CREATE FUNCTION media.assets_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.id IS DISTINCT FROM OLD.id
        OR NEW.show_id IS DISTINCT FROM OLD.show_id
        OR NEW.episode_id IS DISTINCT FROM OLD.episode_id
        OR NEW.lineage_id IS DISTINCT FROM OLD.lineage_id
        OR NEW.version IS DISTINCT FROM OLD.version
        OR NEW.role IS DISTINCT FROM OLD.role
        OR NEW.edition IS DISTINCT FROM OLD.edition
        OR NEW.file_name IS DISTINCT FROM OLD.file_name
        OR NEW.declared_bytes IS DISTINCT FROM OLD.declared_bytes
        OR NEW.created_by IS DISTINCT FROM OLD.created_by
        OR NEW.created_at IS DISTINCT FROM OLD.created_at
        OR (OLD.bytes IS NOT NULL AND NEW.bytes IS DISTINCT FROM OLD.bytes)
        OR (OLD.sha256 IS NOT NULL AND NEW.sha256 IS DISTINCT FROM OLD.sha256)
        OR (OLD.storage_key IS NOT NULL AND NEW.storage_key IS DISTINCT FROM OLD.storage_key)
    THEN
        RAISE EXCEPTION 'media asset % is immutable', OLD.id USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    NEW.updated_at := now();
    RETURN NEW;
END $$;
-- +goose StatementEnd
CREATE TRIGGER assets_immutable BEFORE UPDATE ON media.assets
    FOR EACH ROW EXECUTE FUNCTION media.assets_immutable();

-- +goose StatementBegin
CREATE FUNCTION media.assets_no_delete() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION 'media assets are never deleted (they are purged)' USING ERRCODE = 'integrity_constraint_violation';
END $$;
-- +goose StatementEnd
CREATE TRIGGER assets_no_delete BEFORE DELETE ON media.assets
    FOR EACH ROW EXECUTE FUNCTION media.assets_no_delete();

-- One tus upload per new asset version. The tus URL is /v0/uploads/{asset_id}; the store's own upload
-- id (object key plus S3 multipart id) is created on first use and kept here so the API owns the mapping.
CREATE TABLE media.uploads (
    asset_id       uuid        PRIMARY KEY REFERENCES media.assets (id),
    -- The authorization subject for every tus operation: never read from client metadata.
    owner_id       uuid        NOT NULL,
    show_id        uuid        NOT NULL,
    episode_id     uuid        NOT NULL,
    declared_bytes bigint      NOT NULL CHECK (declared_bytes >= 1),
    -- The S3 store's upload id ("{object}+{multipartId}"); null until the first tus request.
    store_id       text        UNIQUE,
    -- open: accepting bytes; finalizing: bytes complete, the finalizer owns it; done; abandoned.
    state          text        NOT NULL DEFAULT 'open' CHECK (state IN ('open', 'finalizing', 'done', 'abandoned')),
    expires_at     timestamptz NOT NULL,
    attempts       integer     NOT NULL DEFAULT 0,
    last_error     text,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);
CREATE INDEX uploads_owner_open ON media.uploads (owner_id) WHERE state = 'open';
CREATE INDEX uploads_work ON media.uploads (next_attempt_at) WHERE state IN ('open', 'finalizing');

-- Domain events for other modules (P1-05 dispatches the probe from `media.asset.uploaded`). Written in the
-- same transaction as the state change; consumed with FOR UPDATE SKIP LOCKED.
CREATE TABLE media.outbox (
    id           bigint      GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    event_type   text        NOT NULL CHECK (event_type <> ''),
    aggregate_id uuid        NOT NULL,
    payload      jsonb       NOT NULL,
    created_at   timestamptz NOT NULL DEFAULT now(),
    published_at timestamptz
);
CREATE INDEX outbox_unpublished ON media.outbox (id) WHERE published_at IS NULL;

-- +goose Down
DROP TABLE media.outbox;
DROP TABLE media.uploads;
DROP TABLE media.assets;
DROP FUNCTION media.assets_no_delete();
DROP FUNCTION media.assets_immutable();
