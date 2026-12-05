-- P1-03: the catalog (network, shows, seasons, episodes, revisions, people, topics). Forward only; every
-- change is expand/contract compatible with the replicas still running the previous release
-- (docs/migrations.md).
--
-- Every mutable row carries `version`, bumped on each update. The API's ETag is derived from it, and a
-- write names the version it read (If-Match), so a stale write matches no row.

-- +goose Up

-- One network (tenant). The CHECK pins the table to a single row; P1-15 and relay-infra set the real
-- name and site URL through PATCH /network.
CREATE TABLE catalog.network (
    singleton                      boolean     PRIMARY KEY DEFAULT true CHECK (singleton),
    id                             uuid        NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    slug                           text        NOT NULL CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(slug) <= 100),
    name                           text        NOT NULL CHECK (char_length(name) BETWEEN 1 AND 200),
    default_language               text        NOT NULL CHECK (default_language <> ''),
    site_url                       text        NOT NULL CHECK (site_url ~ '^https://'),
    retired_version_retention_days integer     NOT NULL DEFAULT 90 CHECK (retired_version_retention_days >= 30),
    version                        bigint      NOT NULL DEFAULT 1,
    updated_at                     timestamptz NOT NULL DEFAULT now()
);
INSERT INTO catalog.network (slug, name, default_language, site_url)
VALUES ('relay', 'Relay', 'en', 'https://relay.localtest.me');

CREATE TABLE catalog.shows (
    id                        uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    network_id                uuid        NOT NULL REFERENCES catalog.network (id),
    slug                      text        NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(slug) <= 100),
    -- ADR 0006 G8: computed once at creation (UUIDv5 of the first feed URL) or kept from an import.
    podcast_guid              uuid        NOT NULL UNIQUE,
    title                     text        NOT NULL CHECK (char_length(title) BETWEEN 1 AND 500),
    author                    text        NOT NULL CHECK (char_length(author) BETWEEN 1 AND 500),
    description               text        NOT NULL DEFAULT '' CHECK (char_length(description) <= 4000),
    language                  text        NOT NULL CHECK (language <> ''),
    explicit                  boolean     NOT NULL DEFAULT false,
    categories                jsonb       NOT NULL CHECK (jsonb_typeof(categories) = 'array' AND jsonb_array_length(categories) BETWEEN 1 AND 3),
    status                    text        NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'archived')),
    feed_url                  text        NOT NULL CHECK (feed_url ~ '^https://'),
    new_feed_url              text,
    -- A media asset version (media module); validated through its interface, so no foreign key.
    artwork_asset_id          uuid,
    copyright                 text        CHECK (char_length(copyright) <= 1000),
    require_separate_approver boolean     NOT NULL DEFAULT true,
    transcription_auto_start  boolean     NOT NULL DEFAULT false,
    version                   bigint      NOT NULL DEFAULT 1,
    created_at                timestamptz NOT NULL DEFAULT now(),
    updated_at                timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE catalog.seasons (
    id         uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    show_id    uuid        NOT NULL REFERENCES catalog.shows (id),
    number     integer     NOT NULL CHECK (number >= 1),
    title      text        CHECK (char_length(title) <= 500),
    version    bigint      NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now(),
    UNIQUE (show_id, number),
    UNIQUE (show_id, id)
);

-- ADR 0006: the GUID is permanent. guid_origin records how it came to be; imports (P1-16) keep the
-- source value byte for byte.
CREATE TABLE catalog.episodes (
    id                    uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    show_id               uuid        NOT NULL REFERENCES catalog.shows (id),
    season_id             uuid,
    guid                  text        NOT NULL CHECK (char_length(guid) BETWEEN 1 AND 2048 AND guid = btrim(guid)),
    guid_origin           text        NOT NULL DEFAULT 'generated' CHECK (guid_origin IN ('generated', 'imported', 'reconciled')),
    publication_status    text        NOT NULL DEFAULT 'unreleased'
                                      CHECK (publication_status IN ('unreleased', 'scheduled', 'publishing', 'published', 'unpublished')),
    -- Cached result of the readiness evaluation (P1-09 writes it); 'blocked' until something says otherwise.
    readiness             text        NOT NULL DEFAULT 'blocked' CHECK (readiness IN ('ready', 'blocked')),
    released_revision_id  uuid,
    current_manifest_id   uuid,
    original_published_at timestamptz,
    schedule_generation   integer     NOT NULL DEFAULT 0 CHECK (schedule_generation >= 0),
    correction_count      integer     NOT NULL DEFAULT 0 CHECK (correction_count >= 0),
    corrected             boolean     NOT NULL DEFAULT false,
    version               bigint      NOT NULL DEFAULT 1,
    created_at            timestamptz NOT NULL DEFAULT now(),
    updated_at            timestamptz NOT NULL DEFAULT now(),
    UNIQUE (show_id, guid),
    UNIQUE (show_id, id),
    -- A season must belong to the episode's own show. MATCH SIMPLE: a NULL season_id is not checked.
    FOREIGN KEY (show_id, season_id) REFERENCES catalog.seasons (show_id, id)
);
CREATE INDEX episodes_show_created ON catalog.episodes (show_id, created_at DESC, id DESC);
CREATE INDEX episodes_season ON catalog.episodes (season_id) WHERE season_id IS NOT NULL;

CREATE TABLE catalog.episode_revisions (
    id                     uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    episode_id             uuid        NOT NULL REFERENCES catalog.episodes (id) ON DELETE CASCADE,
    number                 integer     NOT NULL CHECK (number >= 1),
    kind                   text        NOT NULL CHECK (kind IN ('initial', 'correction')),
    state                  text        NOT NULL CHECK (state IN
                                       ('draft', 'in_review', 'changes_requested', 'approved', 'correction_draft', 'released', 'superseded', 'discarded')),
    title                  text        NOT NULL DEFAULT '' CHECK (char_length(title) <= 500),
    subtitle               text        CHECK (char_length(subtitle) <= 500),
    summary                text        NOT NULL DEFAULT '' CHECK (char_length(summary) <= 4000),
    notes_doc              jsonb       NOT NULL DEFAULT '{"type": "doc"}',
    episode_type           text        NOT NULL DEFAULT 'full' CHECK (episode_type IN ('full', 'trailer', 'bonus')),
    episode_number         integer     CHECK (episode_number >= 1),
    explicit               boolean     NOT NULL DEFAULT false,
    access_class           text        NOT NULL DEFAULT 'public' CHECK (access_class IN ('public', 'registered', 'paid')),
    edition                text        NOT NULL DEFAULT 'standard' CHECK (edition IN ('standard', 'ad_free', 'bonus')),
    -- Owned by the media, transcripts and chapters modules; validated through their interfaces.
    enclosure_asset_id     uuid,
    transcript_revision_id uuid,
    chapter_set_id         uuid,
    based_on_revision_id   uuid        REFERENCES catalog.episode_revisions (id),
    submitted_by           uuid,
    submitted_at           timestamptz,
    version                bigint      NOT NULL DEFAULT 1,
    created_at             timestamptz NOT NULL DEFAULT now(),
    updated_at             timestamptz NOT NULL DEFAULT now(),
    UNIQUE (episode_id, number),
    CHECK ((state IN ('draft', 'correction_draft')) OR title <> '')
);
-- At most one open revision per episode (OpenAPI Episode.openRevisionId).
CREATE UNIQUE INDEX episode_revisions_one_open ON catalog.episode_revisions (episode_id)
    WHERE state IN ('draft', 'in_review', 'changes_requested', 'approved', 'correction_draft');

ALTER TABLE catalog.episodes
    ADD CONSTRAINT episodes_released_revision FOREIGN KEY (released_revision_id) REFERENCES catalog.episode_revisions (id) DEFERRABLE INITIALLY DEFERRED;

CREATE TABLE catalog.people (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    slug           text        NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(slug) <= 100),
    display_name   text        NOT NULL CHECK (char_length(display_name) BETWEEN 1 AND 200),
    bio_doc        jsonb,
    href           text        CHECK (href ~ '^https://' AND char_length(href) <= 2048),
    image_asset_id uuid,
    version        bigint      NOT NULL DEFAULT 1,
    created_at     timestamptz NOT NULL DEFAULT now(),
    updated_at     timestamptz NOT NULL DEFAULT now()
);

-- Credits belong to a revision, so a correction can change who is credited without rewriting history.
CREATE TABLE catalog.episode_people (
    revision_id uuid    NOT NULL REFERENCES catalog.episode_revisions (id) ON DELETE CASCADE,
    person_id   uuid    NOT NULL REFERENCES catalog.people (id),
    role        text    NOT NULL CHECK (role IN ('host', 'guest', 'producer', 'other')),
    sort_order  integer NOT NULL DEFAULT 0 CHECK (sort_order >= 0),
    PRIMARY KEY (revision_id, person_id, role)
);
CREATE INDEX episode_people_person ON catalog.episode_people (person_id);

CREATE TABLE catalog.topics (
    id         uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    slug       text        NOT NULL UNIQUE CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(slug) <= 100),
    label      text        NOT NULL CHECK (char_length(label) BETWEEN 1 AND 100),
    version    bigint      NOT NULL DEFAULT 1,
    created_at timestamptz NOT NULL DEFAULT now(),
    updated_at timestamptz NOT NULL DEFAULT now()
);

CREATE TABLE catalog.episode_topics (
    episode_id uuid NOT NULL REFERENCES catalog.episodes (id) ON DELETE CASCADE,
    topic_id   uuid NOT NULL REFERENCES catalog.topics (id),
    PRIMARY KEY (episode_id, topic_id)
);
CREATE INDEX episode_topics_topic ON catalog.episode_topics (topic_id);

-- Slugs that used to be a resource's own. An old public URL keeps resolving (the site redirects it), and
-- nobody else can take the slug, because the redirect would then point at the wrong thing.
CREATE TABLE catalog.slug_history (
    kind        text        NOT NULL CHECK (kind IN ('show', 'person', 'topic')),
    slug        text        NOT NULL,
    resource_id uuid        NOT NULL,
    retired_at  timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (kind, slug)
);
CREATE INDEX slug_history_resource ON catalog.slug_history (kind, resource_id);

-- A deleted episode leaves its GUID here, so the GUID is never reused (ADR 0006 G3).
CREATE TABLE catalog.episode_tombstones (
    show_id    uuid        NOT NULL,
    guid       text        NOT NULL,
    episode_id uuid        NOT NULL,
    deleted_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (show_id, guid)
);

-- +goose StatementBegin

-- The GUID never changes (ADR 0006 G2), whatever the code path or the SQL client. Everything else about
-- an episode may.
CREATE FUNCTION catalog.episodes_guid_immutable() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF NEW.guid IS DISTINCT FROM OLD.guid OR NEW.show_id IS DISTINCT FROM OLD.show_id THEN
        RAISE EXCEPTION 'episode guid and show are immutable (ADR 0006)' USING ERRCODE = 'integrity_constraint_violation';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER episodes_guid_immutable BEFORE UPDATE ON catalog.episodes
    FOR EACH ROW EXECUTE FUNCTION catalog.episodes_guid_immutable();

-- A GUID that was used (and deleted) is never handed out again (ADR 0006 G3).
CREATE FUNCTION catalog.episodes_guid_unused() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    IF EXISTS (SELECT 1 FROM catalog.episode_tombstones WHERE show_id = NEW.show_id AND guid = NEW.guid) THEN
        RAISE EXCEPTION 'episode guid was used by a deleted episode and is never reused (ADR 0006 G3)' USING ERRCODE = 'unique_violation';
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER episodes_guid_unused BEFORE INSERT ON catalog.episodes
    FOR EACH ROW EXECUTE FUNCTION catalog.episodes_guid_unused();

-- Deleting an episode, by any means, writes its tombstone first.
CREATE FUNCTION catalog.episodes_tombstone() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    INSERT INTO catalog.episode_tombstones (show_id, guid, episode_id) VALUES (OLD.show_id, OLD.guid, OLD.id);
    RETURN OLD;
END $$;

CREATE TRIGGER episodes_tombstone BEFORE DELETE ON catalog.episodes
    FOR EACH ROW EXECUTE FUNCTION catalog.episodes_tombstone();

-- Tombstones are permanent.
CREATE FUNCTION catalog.append_only() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
    RAISE EXCEPTION '% is append-only', TG_TABLE_NAME USING ERRCODE = 'integrity_constraint_violation';
END $$;

CREATE TRIGGER episode_tombstones_append_only BEFORE UPDATE OR DELETE ON catalog.episode_tombstones
    FOR EACH ROW EXECUTE FUNCTION catalog.append_only();

-- Slug history. TG_ARGV[0] is the kind. Taking a new slug retires the old one into slug_history; a retired
-- slug cannot be taken by another resource; the same resource may take its own old slug back. The
-- advisory lock serializes claims on one slug, which the unique indexes alone cannot, because the two
-- tables hold the claims.
CREATE FUNCTION catalog.slug_history_track() RETURNS trigger LANGUAGE plpgsql AS $$
DECLARE
    k text := TG_ARGV[0];
BEGIN
    IF TG_OP = 'UPDATE' AND NEW.slug = OLD.slug THEN
        RETURN NEW;
    END IF;
    PERFORM pg_advisory_xact_lock(hashtextextended('catalog.slug:' || k || ':' || NEW.slug, 0));
    IF EXISTS (SELECT 1 FROM catalog.slug_history WHERE kind = k AND slug = NEW.slug AND resource_id <> NEW.id) THEN
        RAISE EXCEPTION 'slug % was used by another % and cannot be reused', NEW.slug, k USING ERRCODE = 'unique_violation';
    END IF;
    DELETE FROM catalog.slug_history WHERE kind = k AND slug = NEW.slug AND resource_id = NEW.id;
    IF TG_OP = 'UPDATE' THEN
        INSERT INTO catalog.slug_history (kind, slug, resource_id) VALUES (k, OLD.slug, NEW.id)
        ON CONFLICT (kind, slug) DO NOTHING;
    END IF;
    RETURN NEW;
END $$;

CREATE TRIGGER shows_slug BEFORE INSERT OR UPDATE OF slug ON catalog.shows
    FOR EACH ROW EXECUTE FUNCTION catalog.slug_history_track('show');
CREATE TRIGGER people_slug BEFORE INSERT OR UPDATE OF slug ON catalog.people
    FOR EACH ROW EXECUTE FUNCTION catalog.slug_history_track('person');
CREATE TRIGGER topics_slug BEFORE INSERT OR UPDATE OF slug ON catalog.topics
    FOR EACH ROW EXECUTE FUNCTION catalog.slug_history_track('topic');

-- +goose StatementEnd
