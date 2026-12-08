-- P1-06: per-show audio settings. Forward only; expand/contract compatible (docs/migrations.md).

-- +goose Up
ALTER TABLE catalog.shows
    ADD COLUMN loudness_normalization boolean NOT NULL DEFAULT false,
    ADD COLUMN aac_rendition          boolean NOT NULL DEFAULT false;

-- +goose Down
ALTER TABLE catalog.shows DROP COLUMN aac_rendition, DROP COLUMN loudness_normalization;
