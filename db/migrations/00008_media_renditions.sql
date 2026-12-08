-- P1-06: renditions planned as media assets. Forward only; expand/contract compatible.

-- +goose Up
-- A derived file (M4) has no client declaration: only uploads do.
ALTER TABLE media.assets ALTER COLUMN declared_bytes DROP NOT NULL;
ALTER TABLE media.assets ADD CONSTRAINT assets_uploads_declare_size
    CHECK (role NOT IN ('master', 'artwork') OR declared_bytes IS NOT NULL);

-- Upload deduplication is for uploads. Two masters may well encode to identical renditions.
DROP INDEX media.assets_episode_sha256;
CREATE UNIQUE INDEX assets_episode_sha256 ON media.assets (episode_id, role, sha256)
    WHERE sha256 IS NOT NULL AND role IN ('master', 'artwork') AND processing_state NOT IN ('rejected', 'expired', 'purged');
CREATE INDEX assets_source ON media.assets (source_asset_id) WHERE source_asset_id IS NOT NULL;

-- +goose Down
DROP INDEX media.assets_source;
DROP INDEX media.assets_episode_sha256;
CREATE UNIQUE INDEX assets_episode_sha256 ON media.assets (episode_id, role, sha256)
    WHERE sha256 IS NOT NULL AND processing_state NOT IN ('rejected', 'expired', 'purged');
ALTER TABLE media.assets DROP CONSTRAINT assets_uploads_declare_size;
