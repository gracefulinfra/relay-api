package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/gracefulinfra/relay-api/internal/catalog/catalogdb"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

// openStates are the states of an episode's one open revision (partial unique index in 00004_catalog.sql).
func editable(state string) bool { return state == "draft" || state == "correction_draft" }

func blankRevision(episode uuid.UUID, kind, state, title string) catalogdb.InsertRevisionParams {
	return catalogdb.InsertRevisionParams{
		EpisodeID: episode, Kind: kind, State: state, Title: title, NotesDoc: []byte(`{"type":"doc"}`),
		EpisodeType: "full", AccessClass: "public", Edition: "standard",
	}
}

func toRevision(r catalogdb.CatalogEpisodeRevision, credits []catalogdb.CatalogEpisodePerson) relayapi.EpisodeRevision {
	var notes relayapi.NotesDoc
	if err := json.Unmarshal(r.NotesDoc, &notes); err != nil {
		notes = relayapi.NotesDoc{Type: relayapi.Doc}
	}
	cs := make([]relayapi.Credit, 0, len(credits))
	for _, c := range credits {
		cs = append(cs, relayapi.Credit{PersonId: c.PersonID, Role: relayapi.CreditRole(c.Role), SortOrder: int(c.SortOrder)})
	}
	var epNum = toNullable(int(r.EpisodeNumber.Int32), r.EpisodeNumber.Valid)
	return relayapi.EpisodeRevision{
		Id: r.ID, EpisodeId: r.EpisodeID, Number: int(r.Number), Kind: relayapi.EpisodeRevisionKind(r.Kind), State: relayapi.RevisionState(r.State),
		Title: r.Title, Subtitle: nullableText(r.Subtitle), Summary: r.Summary, NotesDoc: notes, EpisodeType: relayapi.EpisodeType(r.EpisodeType),
		EpisodeNumber: epNum, Explicit: r.Explicit, AccessClass: relayapi.AccessClass(r.AccessClass), Edition: relayapi.Edition(r.Edition),
		EnclosureAssetId: nullableUUID(r.EnclosureAssetID), TranscriptRevisionId: nullableUUID(r.TranscriptRevisionID),
		ChapterSetId: nullableUUID(r.ChapterSetID), BasedOnRevisionId: nullableUUID(r.BasedOnRevisionID), Credits: cs,
		SubmittedBy: nullableUUID(r.SubmittedBy), SubmittedAt: nullableTime(r.SubmittedAt), CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func (s *Service) revisions(ctx context.Context, q *catalogdb.Queries, rows []catalogdb.CatalogEpisodeRevision) ([]relayapi.EpisodeRevision, error) {
	ids := make([]uuid.UUID, len(rows))
	for i, r := range rows {
		ids[i] = r.ID
	}
	credits, err := q.ListCredits(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("list credits: %w", err)
	}
	by := map[uuid.UUID][]catalogdb.CatalogEpisodePerson{}
	for _, c := range credits {
		by[c.RevisionID] = append(by[c.RevisionID], c)
	}
	out := make([]relayapi.EpisodeRevision, len(rows))
	for i, r := range rows {
		out[i] = toRevision(r, by[r.ID])
	}
	return out, nil
}

// ListRevisions implements listRevisions, newest first.
func (s *Service) ListRevisions(ctx context.Context, req relayapi.ListRevisionsRequestObject) (relayapi.ListRevisionsResponseObject, error) {
	var cur numberCursor
	ok, err := decodeCursor(req.Params.Cursor, &cur)
	if err != nil {
		return nil, err
	}
	limit := pageLimit(req.Params.Limit)
	q, _ := s.q(ctx)
	if _, err := found(q.GetEpisode(ctx, req.EpisodeId))("episode"); err != nil {
		return nil, err
	}
	p := catalogdb.ListRevisionsParams{EpisodeID: req.EpisodeId, MaxRows: int32(limit) + 1} //nolint:gosec // limit <= 100
	if ok {
		p.BeforeNumber = pgtype.Int4{Int32: cur.N, Valid: true}
	}
	rows, err := q.ListRevisions(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("list revisions: %w", err)
	}
	rows, next := nextCursor(rows, limit, func(r catalogdb.CatalogEpisodeRevision) any { return numberCursor{r.Number} })
	items, err := s.revisions(ctx, q, rows)
	if err != nil {
		return nil, err
	}
	return relayapi.ListRevisions200JSONResponse{Items: items, NextCursor: next}, nil
}

// createRevision implements createRevision: a correction draft once the episode has been released,
// otherwise a new initial draft. At most one revision is open at a time.
func (s *Service) createRevision(ctx context.Context, req relayapi.CreateRevisionRequestObject) (relayapi.CreateRevisionResponseObject, error) {
	q, dbq := s.q(ctx)
	ep, err := found(q.GetEpisode(ctx, req.EpisodeId))("episode")
	if err != nil {
		return nil, err
	}
	if ep.OpenRevisionID.Valid {
		return nil, problem.Err(problem.Conflict("The episode already has an open revision. Finish or discard it first."))
	}
	var baseID uuid.NullUUID
	switch {
	case req.Body != nil && req.Body.BasedOnRevisionId != nil:
		baseID = uuid.NullUUID{UUID: *req.Body.BasedOnRevisionId, Valid: true}
	case ep.ReleasedRevisionID.Valid:
		baseID = ep.ReleasedRevisionID
	}
	kind, state := "initial", "draft"
	if ep.ReleasedRevisionID.Valid || ep.CurrentManifestID.Valid {
		kind, state = "correction", "correction_draft"
	}
	p := blankRevision(ep.ID, kind, state, "")
	if baseID.Valid {
		base, err := q.GetRevision(ctx, baseID.UUID)
		if err != nil || base.EpisodeID != ep.ID {
			return nil, badRequest("basedOnRevisionId is not a revision of this episode")
		}
		p.Title, p.Subtitle, p.Summary, p.NotesDoc = base.Title, base.Subtitle, base.Summary, base.NotesDoc
		p.EpisodeType, p.EpisodeNumber, p.Explicit = base.EpisodeType, base.EpisodeNumber, base.Explicit
		p.AccessClass, p.Edition, p.EnclosureAssetID = base.AccessClass, base.Edition, base.EnclosureAssetID
		p.TranscriptRevisionID, p.ChapterSetID, p.BasedOnRevisionID = base.TranscriptRevisionID, base.ChapterSetID, baseID
	}
	rev, err := q.InsertRevision(ctx, p)
	if err != nil {
		return nil, dbErr(err, "insert revision") // a concurrent create loses on the one-open-revision index: 409
	}
	if baseID.Valid {
		if err := q.CopyCredits(ctx, catalogdb.CopyCreditsParams{ToRevision: rev.ID, FromRevision: baseID.UUID}); err != nil {
			return nil, fmt.Errorf("copy credits: %w", err)
		}
	}
	if err := q.TouchEpisode(ctx, ep.ID); err != nil {
		return nil, fmt.Errorf("touch episode: %w", err)
	}
	if err := s.audit(ctx, dbq, "revision.create", "episode_revision", rev.ID, nil, map[string]any{"episodeId": ep.ID, "number": rev.Number, "kind": kind}); err != nil {
		return nil, err
	}
	items, err := s.revisions(ctx, q, []catalogdb.CatalogEpisodeRevision{rev})
	if err != nil {
		return nil, err
	}
	loc := "/v0/revisions/" + rev.ID.String()
	return relayapi.CreateRevision201JSONResponse{Body: items[0], Headers: relayapi.CreateRevision201ResponseHeaders{ETag: etag(rev.Version), Location: &loc}}, nil
}

// GetRevision implements getRevision.
func (s *Service) GetRevision(ctx context.Context, req relayapi.GetRevisionRequestObject) (relayapi.GetRevisionResponseObject, error) {
	q, _ := s.q(ctx)
	row, err := found(q.GetRevision(ctx, req.RevisionId))("revision")
	if err != nil {
		return nil, err
	}
	items, err := s.revisions(ctx, q, []catalogdb.CatalogEpisodeRevision{row})
	if err != nil {
		return nil, err
	}
	return relayapi.GetRevision200JSONResponse{Body: items[0], Headers: relayapi.GetRevision200ResponseHeaders{ETag: etag(row.Version)}}, nil
}

// updateRevision implements updateRevision: edit a draft or correction draft. A revision is frozen once
// it is submitted (state machine R3).
func (s *Service) updateRevision(ctx context.Context, req relayapi.UpdateRevisionRequestObject) (relayapi.UpdateRevisionResponseObject, error) {
	want, err := expectedVersion(req.Params.IfMatch)
	if err != nil {
		return nil, err
	}
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	q, dbq := s.q(ctx)
	cur, err := found(q.GetRevision(ctx, req.RevisionId))("revision")
	if err != nil {
		return nil, err
	}
	if cur.Version != want {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	if !editable(cur.State) {
		return nil, problem.Err(problem.New(http.StatusConflict, "invalid-transition", "Invalid transition",
			"A revision can be edited only while it is a draft or a correction draft; this one is "+cur.State+"."))
	}
	n := cur
	if b.Title != nil {
		if err := validText("title", *b.Title, 1, 500); err != nil {
			return nil, err
		}
		n.Title = *b.Title
	}
	n.Subtitle = nullText(b.Subtitle, cur.Subtitle)
	if n.Subtitle.Valid {
		if err := validText("subtitle", n.Subtitle.String, 0, 500); err != nil {
			return nil, err
		}
	}
	if b.Summary != nil {
		if err := validText("summary", *b.Summary, 0, 4000); err != nil {
			return nil, err
		}
		n.Summary = *b.Summary
	}
	if b.NotesDoc != nil {
		if n.NotesDoc, err = marshalNotes(*b.NotesDoc); err != nil {
			return nil, err
		}
	}
	if b.EpisodeType != nil {
		if !b.EpisodeType.Valid() {
			return nil, badRequest("episodeType must be full, trailer or bonus")
		}
		n.EpisodeType = string(*b.EpisodeType)
	}
	if b.EpisodeNumber.IsSpecified() {
		n.EpisodeNumber = pgtype.Int4{}
		if v, err := b.EpisodeNumber.Get(); err == nil {
			if v < 1 || v > 1_000_000 {
				return nil, badRequest("episodeNumber must be a positive integer")
			}
			n.EpisodeNumber = pgtype.Int4{Int32: int32(v), Valid: true} //nolint:gosec // bounded above
		}
	}
	if b.Explicit != nil {
		n.Explicit = *b.Explicit
	}
	if b.AccessClass != nil {
		if !b.AccessClass.Valid() {
			return nil, badRequest("accessClass must be public, registered or paid")
		}
		n.AccessClass = string(*b.AccessClass)
	}
	if b.Edition != nil {
		if !b.Edition.Valid() {
			return nil, badRequest("edition must be standard, ad_free or bonus")
		}
		n.Edition = string(*b.Edition)
	}
	// The asset, transcript and chapter references belong to other modules. They are checked when those
	// modules can answer (docs/follow-ups.md); readiness blocks a release that points at the wrong thing.
	n.EnclosureAssetID = nullUUID(b.EnclosureAssetId, cur.EnclosureAssetID)
	n.TranscriptRevisionID = nullUUID(b.TranscriptRevisionId, cur.TranscriptRevisionID)
	n.ChapterSetID = nullUUID(b.ChapterSetId, cur.ChapterSetID)

	upd, err := q.UpdateRevision(ctx, catalogdb.UpdateRevisionParams{
		ID: cur.ID, ExpectedVersion: want, Title: n.Title, Subtitle: n.Subtitle, Summary: n.Summary, NotesDoc: n.NotesDoc,
		EpisodeType: n.EpisodeType, EpisodeNumber: n.EpisodeNumber, Explicit: n.Explicit, AccessClass: n.AccessClass, Edition: n.Edition,
		EnclosureAssetID: n.EnclosureAssetID, TranscriptRevisionID: n.TranscriptRevisionID, ChapterSetID: n.ChapterSetID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	if err != nil {
		return nil, dbErr(err, "update revision")
	}
	if b.Credits != nil {
		if err := s.replaceCredits(ctx, q, upd.ID, *b.Credits); err != nil {
			return nil, err
		}
	}
	before, after := map[string]any{}, map[string]any{}
	diff(before, after, "title", cur.Title, upd.Title)
	diff(before, after, "explicit", cur.Explicit, upd.Explicit)
	diff(before, after, "episodeType", cur.EpisodeType, upd.EpisodeType)
	diff(before, after, "edition", cur.Edition, upd.Edition)
	diff(before, after, "enclosureAssetId", cur.EnclosureAssetID, upd.EnclosureAssetID)
	if b.Credits != nil {
		after["credits"] = len(*b.Credits)
	}
	if err := s.audit(ctx, dbq, "revision.update", "episode_revision", upd.ID, before, after); err != nil {
		return nil, err
	}
	items, err := s.revisions(ctx, q, []catalogdb.CatalogEpisodeRevision{upd})
	if err != nil {
		return nil, err
	}
	return relayapi.UpdateRevision200JSONResponse{Body: items[0], Headers: relayapi.UpdateRevision200ResponseHeaders{ETag: etag(upd.Version)}}, nil
}

func (s *Service) replaceCredits(ctx context.Context, q *catalogdb.Queries, revision uuid.UUID, credits []relayapi.Credit) error {
	type key struct {
		p uuid.UUID
		r relayapi.CreditRole
	}
	seen := map[key]bool{}
	for _, c := range credits {
		if !c.Role.Valid() || c.SortOrder < 0 || c.SortOrder > 10000 {
			return badRequest("a credit needs a valid role and a sortOrder of 0 or more")
		}
		if seen[key{c.PersonId, c.Role}] {
			return badRequest("a person can hold each role once")
		}
		seen[key{c.PersonId, c.Role}] = true
	}
	if err := q.DeleteCredits(ctx, revision); err != nil {
		return fmt.Errorf("clear credits: %w", err)
	}
	for _, c := range credits {
		err := q.InsertCredit(ctx, catalogdb.InsertCreditParams{RevisionID: revision, PersonID: c.PersonId, Role: string(c.Role), SortOrder: int32(c.SortOrder)}) //nolint:gosec // bounded above
		var pe interface{ SQLState() string }
		if errors.As(err, &pe) && pe.SQLState() == "23503" {
			return badRequest("credits names a person who does not exist")
		}
		if err != nil {
			return dbErr(err, "insert credit")
		}
	}
	return nil
}
