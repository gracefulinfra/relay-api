-- name: GetNetwork :one
SELECT * FROM catalog.network;

-- name: UpdateNetwork :one
UPDATE catalog.network
SET name = sqlc.arg(name), default_language = sqlc.arg(default_language),
    retired_version_retention_days = sqlc.arg(retired_version_retention_days),
    version = version + 1, updated_at = now()
WHERE version = sqlc.arg(expected_version)
RETURNING *;

-- name: GetShow :one
SELECT * FROM catalog.shows WHERE id = $1;

-- name: ListShows :many
SELECT * FROM catalog.shows
WHERE (sqlc.narg(after)::uuid IS NULL OR id > sqlc.narg(after)::uuid)
  AND (sqlc.narg(status)::text IS NULL OR status = sqlc.narg(status)::text)
  AND (NOT sqlc.arg(restrict_ids)::bool OR id = ANY(sqlc.arg(visible_ids)::uuid[]))
ORDER BY id
LIMIT sqlc.arg(max_rows);

-- name: InsertShow :one
INSERT INTO catalog.shows (network_id, slug, podcast_guid, title, author, description, language, explicit, categories, feed_url, copyright)
VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
RETURNING *;

-- name: UpdateShow :one
UPDATE catalog.shows
SET slug = sqlc.arg(slug), title = sqlc.arg(title), author = sqlc.arg(author), description = sqlc.arg(description),
    language = sqlc.arg(language), explicit = sqlc.arg(explicit), categories = sqlc.arg(categories),
    status = sqlc.arg(status), artwork_asset_id = sqlc.arg(artwork_asset_id), copyright = sqlc.arg(copyright),
    require_separate_approver = sqlc.arg(require_separate_approver), transcription_auto_start = sqlc.arg(transcription_auto_start),
    loudness_normalization = sqlc.arg(loudness_normalization), aac_rendition = sqlc.arg(aac_rendition),
    version = version + 1, updated_at = now()
WHERE id = sqlc.arg(id) AND version = sqlc.arg(expected_version)
RETURNING *;

-- name: ResolveSlug :one
-- The resource a retired slug used to belong to.
SELECT resource_id FROM catalog.slug_history WHERE kind = $1 AND slug = $2;

-- name: GetShowBySlug :one
SELECT * FROM catalog.shows WHERE slug = $1;

-- name: GetSeason :one
SELECT * FROM catalog.seasons WHERE id = $1;

-- name: ListSeasons :many
SELECT * FROM catalog.seasons
WHERE show_id = sqlc.arg(show_id) AND (sqlc.narg(after_number)::int IS NULL OR number > sqlc.narg(after_number)::int)
ORDER BY number
LIMIT sqlc.arg(max_rows);

-- name: InsertSeason :one
INSERT INTO catalog.seasons (show_id, number, title) VALUES ($1, $2, $3) RETURNING *;

-- name: UpdateSeason :one
UPDATE catalog.seasons
SET number = sqlc.arg(number), title = sqlc.arg(title), version = version + 1, updated_at = now()
WHERE id = sqlc.arg(id) AND version = sqlc.arg(expected_version)
RETURNING *;

-- name: DeleteSeason :execrows
DELETE FROM catalog.seasons WHERE id = sqlc.arg(id) AND version = sqlc.arg(expected_version);

-- name: ShowForSeason :one
SELECT show_id FROM catalog.seasons WHERE id = $1;

-- name: ShowForEpisode :one
SELECT show_id FROM catalog.episodes WHERE id = $1;

-- name: ShowForRevision :one
SELECT e.show_id FROM catalog.episode_revisions r JOIN catalog.episodes e ON e.id = r.episode_id WHERE r.id = $1;

-- name: GetEpisode :one
SELECT e.*, o.id AS open_revision_id, COALESCE(o.title, rel.title, '')::text AS title,
       COALESCE((SELECT array_agg(t.topic_id ORDER BY t.topic_id) FROM catalog.episode_topics t WHERE t.episode_id = e.id), '{}')::uuid[] AS topic_ids
FROM catalog.episodes e
LEFT JOIN catalog.episode_revisions o ON o.episode_id = e.id AND o.state IN ('draft', 'in_review', 'changes_requested', 'approved', 'correction_draft')
LEFT JOIN catalog.episode_revisions rel ON rel.id = e.released_revision_id
WHERE e.id = $1;

-- name: ListEpisodes :many
SELECT e.*, o.id AS open_revision_id, COALESCE(o.title, rel.title, '')::text AS title,
       COALESCE((SELECT array_agg(t.topic_id ORDER BY t.topic_id) FROM catalog.episode_topics t WHERE t.episode_id = e.id), '{}')::uuid[] AS topic_ids
FROM catalog.episodes e
LEFT JOIN catalog.episode_revisions o ON o.episode_id = e.id AND o.state IN ('draft', 'in_review', 'changes_requested', 'approved', 'correction_draft')
LEFT JOIN catalog.episode_revisions rel ON rel.id = e.released_revision_id
WHERE e.show_id = sqlc.arg(show_id)
  AND (sqlc.narg(publication_status)::text IS NULL OR e.publication_status = sqlc.narg(publication_status)::text)
  AND (sqlc.narg(readiness)::text IS NULL OR e.readiness = sqlc.narg(readiness)::text)
  AND (sqlc.narg(season_id)::uuid IS NULL OR e.season_id = sqlc.narg(season_id)::uuid)
  AND (sqlc.narg(after_created_at)::timestamptz IS NULL OR (e.created_at, e.id) < (sqlc.narg(after_created_at)::timestamptz, sqlc.narg(after_id)::uuid))
ORDER BY e.created_at DESC, e.id DESC
LIMIT sqlc.arg(max_rows);

-- name: InsertEpisode :one
INSERT INTO catalog.episodes (show_id, season_id, guid, guid_origin) VALUES ($1, $2, $3, $4) RETURNING *;

-- name: DeleteEpisode :execrows
-- Only an episode that was never released: the tombstone trigger keeps its GUID.
DELETE FROM catalog.episodes WHERE id = $1 AND publication_status = 'unreleased' AND current_manifest_id IS NULL AND released_revision_id IS NULL;

-- name: TouchEpisode :exec
UPDATE catalog.episodes SET version = version + 1, updated_at = now() WHERE id = $1;

-- name: ListEpisodeTopicIDs :many
SELECT topic_id FROM catalog.episode_topics WHERE episode_id = $1 ORDER BY topic_id;

-- name: DeleteEpisodeTopics :exec
DELETE FROM catalog.episode_topics WHERE episode_id = $1;

-- name: InsertEpisodeTopics :exec
INSERT INTO catalog.episode_topics (episode_id, topic_id) SELECT sqlc.arg(episode_id), unnest(sqlc.arg(topic_ids)::uuid[]);

-- name: GetRevision :one
SELECT * FROM catalog.episode_revisions WHERE id = $1;

-- name: ListRevisions :many
SELECT * FROM catalog.episode_revisions
WHERE episode_id = sqlc.arg(episode_id) AND (sqlc.narg(before_number)::int IS NULL OR number < sqlc.narg(before_number)::int)
ORDER BY number DESC
LIMIT sqlc.arg(max_rows);

-- name: GetOpenRevision :one
SELECT * FROM catalog.episode_revisions
WHERE episode_id = $1 AND state IN ('draft', 'in_review', 'changes_requested', 'approved', 'correction_draft');

-- name: LatestRevision :one
SELECT * FROM catalog.episode_revisions WHERE episode_id = $1 ORDER BY number DESC LIMIT 1;

-- name: InsertRevision :one
INSERT INTO catalog.episode_revisions (
    episode_id, number, kind, state, title, subtitle, summary, notes_doc, episode_type, episode_number,
    explicit, access_class, edition, enclosure_asset_id, transcript_revision_id, chapter_set_id, based_on_revision_id)
VALUES (
    sqlc.arg(episode_id), (SELECT COALESCE(max(number), 0) + 1 FROM catalog.episode_revisions WHERE episode_id = sqlc.arg(episode_id)),
    sqlc.arg(kind), sqlc.arg(state), sqlc.arg(title), sqlc.arg(subtitle), sqlc.arg(summary), sqlc.arg(notes_doc), sqlc.arg(episode_type), sqlc.arg(episode_number),
    sqlc.arg(explicit), sqlc.arg(access_class), sqlc.arg(edition), sqlc.arg(enclosure_asset_id), sqlc.arg(transcript_revision_id), sqlc.arg(chapter_set_id), sqlc.arg(based_on_revision_id))
RETURNING *;

-- name: UpdateRevision :one
UPDATE catalog.episode_revisions
SET title = sqlc.arg(title), subtitle = sqlc.arg(subtitle), summary = sqlc.arg(summary), notes_doc = sqlc.arg(notes_doc),
    episode_type = sqlc.arg(episode_type), episode_number = sqlc.arg(episode_number), explicit = sqlc.arg(explicit),
    access_class = sqlc.arg(access_class), edition = sqlc.arg(edition), enclosure_asset_id = sqlc.arg(enclosure_asset_id),
    transcript_revision_id = sqlc.arg(transcript_revision_id), chapter_set_id = sqlc.arg(chapter_set_id),
    version = version + 1, updated_at = now()
WHERE id = sqlc.arg(id) AND version = sqlc.arg(expected_version) AND state IN ('draft', 'correction_draft')
RETURNING *;

-- name: ListCredits :many
SELECT * FROM catalog.episode_people WHERE revision_id = ANY(sqlc.arg(revision_ids)::uuid[]) ORDER BY revision_id, sort_order, person_id, role;

-- name: DeleteCredits :exec
DELETE FROM catalog.episode_people WHERE revision_id = $1;

-- name: InsertCredit :exec
INSERT INTO catalog.episode_people (revision_id, person_id, role, sort_order) VALUES ($1, $2, $3, $4);

-- name: CopyCredits :exec
INSERT INTO catalog.episode_people (revision_id, person_id, role, sort_order)
SELECT sqlc.arg(to_revision)::uuid, ep.person_id, ep.role, ep.sort_order FROM catalog.episode_people ep WHERE ep.revision_id = sqlc.arg(from_revision)::uuid;

-- name: GetPerson :one
SELECT * FROM catalog.people WHERE id = $1;

-- name: ListPeople :many
SELECT * FROM catalog.people
WHERE (sqlc.narg(after)::uuid IS NULL OR id > sqlc.narg(after)::uuid)
  AND (sqlc.narg(q)::text IS NULL OR display_name ILIKE '%' || sqlc.narg(q)::text || '%' OR slug ILIKE '%' || sqlc.narg(q)::text || '%')
ORDER BY id
LIMIT sqlc.arg(max_rows);

-- name: InsertPerson :one
INSERT INTO catalog.people (slug, display_name, bio_doc, href) VALUES ($1, $2, $3, $4) RETURNING *;

-- name: UpdatePerson :one
UPDATE catalog.people
SET slug = sqlc.arg(slug), display_name = sqlc.arg(display_name), bio_doc = sqlc.arg(bio_doc), href = sqlc.arg(href),
    image_asset_id = sqlc.arg(image_asset_id), version = version + 1, updated_at = now()
WHERE id = sqlc.arg(id) AND version = sqlc.arg(expected_version)
RETURNING *;

-- name: GetTopic :one
SELECT * FROM catalog.topics WHERE id = $1;

-- name: ListTopics :many
SELECT * FROM catalog.topics WHERE (sqlc.narg(after)::uuid IS NULL OR id > sqlc.narg(after)::uuid) ORDER BY id LIMIT sqlc.arg(max_rows);

-- name: InsertTopic :one
INSERT INTO catalog.topics (slug, label) VALUES ($1, $2) RETURNING *;

-- name: UpdateTopic :one
UPDATE catalog.topics SET slug = sqlc.arg(slug), label = sqlc.arg(label), version = version + 1, updated_at = now()
WHERE id = sqlc.arg(id) AND version = sqlc.arg(expected_version)
RETURNING *;

-- name: CountTopics :one
SELECT count(*) FROM catalog.topics WHERE id = ANY(sqlc.arg(ids)::uuid[]);
