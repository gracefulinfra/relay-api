-- P1-06: facts a workflow reports beside its outputs. Forward only; expand/contract compatible.

-- +goose Up
-- What the workflow learned (a probe's facts, each rendition's duration), beside the output inventory.
ALTER TABLE platform.jobs ADD COLUMN detail jsonb;

-- +goose Down
ALTER TABLE platform.jobs DROP COLUMN detail;
