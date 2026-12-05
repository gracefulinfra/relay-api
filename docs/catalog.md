# Catalog

The `catalog` module (`internal/catalog`, schema `catalog`) owns the network, shows, seasons, episodes and
their revisions, people, and topics. Staff users and show grants are `platform/access`; the catalog asks it
which shows a user may see through the `Grants` interface.

## Rules the database enforces

These hold for every code path and every SQL client (`internal/catalog/schema_test.go`):

| Rule | Mechanism |
| --- | --- |
| An episode's GUID and show never change (ADR 0006 G2) | `BEFORE UPDATE` trigger `episodes_guid_immutable` |
| A GUID is unique per show, never reused after the episode is deleted (G3) | `UNIQUE (show_id, guid)`, tombstone written by a `BEFORE DELETE` trigger, checked by a `BEFORE INSERT` trigger; tombstones are append-only |
| Imported GUIDs are opaque: 1-2048 characters, no surrounding whitespace (G4) | `CHECK` on `guid` |
| A season belongs to the episode's own show | composite foreign key `(show_id, season_id)` |
| An episode has at most one open revision | partial unique index `episode_revisions_one_open` |
| A retired slug is never given to another resource, and the old URL keeps resolving | `slug_history` and the `slug_history_track` trigger (advisory lock per slug) |
| Retention is at least 30 days (V8); there is one network | `CHECK` constraints |

## Concurrency

Every mutable row has a `version`; the `ETag` is that version in quotes. `PATCH` and `DELETE` need
`If-Match` (`428` without, `412` when stale or malformed). The write is `UPDATE ... WHERE version = $n`, so
two writers holding one ETag cannot both win, whatever order they arrive in.

## Errors leave nothing behind

The idempotency middleware commits the request transaction for any `4xx` so that the answer can be
replayed. Each mutating operation therefore runs in a savepoint (`atomic`, `operations.go`): an operation
that answers with a problem has changed nothing, including its audit event.

## What other modules use

`readmodel.go`: `ShowByID`, `ShowExists`, `ResolveShowSlug`, `EpisodeByID`, `RevisionByID`, and the
`ShowFor*` resolvers that `staffauth` uses to check a grant against the show a path parameter belongs to.
They return plain Go values. No other module reads `catalog.*` tables.

## Not here yet

Workflow transitions, readiness evaluation, the release pointers, and cross-module reference checks are
listed in `follow-ups.md` with their owners (P1-04, P1-07 to P1-10, P1-16).
