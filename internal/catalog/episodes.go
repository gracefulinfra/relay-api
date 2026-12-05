package catalog

import (
	"context"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/oapi-codegen/nullable"

	"github.com/gracefulinfra/relay-api/internal/catalog/catalogdb"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

// episodeRow is the part of GetEpisodeRow and ListEpisodesRow that toEpisode needs; sqlc generates one
// struct per query, so both are converted into this.
type episodeRow struct {
	catalogdb.CatalogEpisode
	OpenRevisionID uuid.NullUUID
	Title          string
	TopicIDs       []uuid.UUID
}

func fromGet(r catalogdb.GetEpisodeRow) episodeRow {
	return episodeRow{
		CatalogEpisode: catalogdb.CatalogEpisode{
			ID: r.ID, ShowID: r.ShowID, SeasonID: r.SeasonID, Guid: r.Guid, GuidOrigin: r.GuidOrigin, PublicationStatus: r.PublicationStatus,
			Readiness: r.Readiness, ReleasedRevisionID: r.ReleasedRevisionID, CurrentManifestID: r.CurrentManifestID,
			OriginalPublishedAt: r.OriginalPublishedAt, ScheduleGeneration: r.ScheduleGeneration, CorrectionCount: r.CorrectionCount,
			Corrected: r.Corrected, Version: r.Version, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
		},
		OpenRevisionID: r.OpenRevisionID, Title: r.Title, TopicIDs: r.TopicIds,
	}
}

func fromList(r catalogdb.ListEpisodesRow) episodeRow {
	return fromGet(catalogdb.GetEpisodeRow(r))
}

// readiness is a placeholder until the editorial workflow (P1-09) and the release pipeline (P1-10) can
// evaluate it: the cached value is 'blocked', and the one reason says why. The cache column is what
// listEpisodes filters on, so the evaluator only has to write it.
func readiness(e episodeRow) relayapi.Readiness {
	r := relayapi.Readiness{CheckedAt: e.UpdatedAt, Reasons: []relayapi.ReadinessReason{}, RevisionId: nullableUUID(e.OpenRevisionID), State: relayapi.ReadinessState(e.Readiness)}
	if e.Readiness == string(relayapi.ReadinessStateBlocked) {
		r.Reasons = append(r.Reasons, relayapi.ReadinessReason{
			Code: relayapi.RevisionNotApproved, Message: "The revision has not been approved. Readiness is not evaluated in full until the editorial workflow ships.",
			SubjectId: nullableUUID(e.OpenRevisionID),
		})
	}
	return r
}

func toEpisode(e episodeRow) relayapi.Episode {
	ids := e.TopicIDs
	if ids == nil {
		ids = []uuid.UUID{}
	}
	return relayapi.Episode{
		Id: e.ID, ShowId: e.ShowID, SeasonId: nullableUUID(e.SeasonID), Guid: e.Guid, GuidOrigin: relayapi.GuidOrigin(e.GuidOrigin),
		PublicationStatus: relayapi.PublicationStatus(e.PublicationStatus), Corrected: e.Corrected, CorrectionCount: int(e.CorrectionCount),
		Readiness: readiness(e), OpenRevisionId: nullableUUID(e.OpenRevisionID), ReleasedRevisionId: nullableUUID(e.ReleasedRevisionID),
		CurrentManifestId: nullableUUID(e.CurrentManifestID), OriginalPublishedAt: nullableTime(e.OriginalPublishedAt),
		ScheduleGeneration: int(e.ScheduleGeneration), PendingSchedule: nullable.NewNullNullable[relayapi.EpisodeSchedule](),
		TopicIds: ids, Title: e.Title, CreatedAt: e.CreatedAt, UpdatedAt: e.UpdatedAt,
	}
}

type episodeCursor struct {
	At time.Time `json:"t"`
	ID uuid.UUID `json:"id"`
}

// ListEpisodes implements listEpisodes, newest first.
func (s *Service) ListEpisodes(ctx context.Context, req relayapi.ListEpisodesRequestObject) (relayapi.ListEpisodesResponseObject, error) {
	var cur episodeCursor
	ok, err := decodeCursor(req.Params.Cursor, &cur)
	if err != nil {
		return nil, err
	}
	limit := pageLimit(req.Params.Limit)
	p := catalogdb.ListEpisodesParams{ShowID: req.ShowId, MaxRows: int32(limit) + 1} //nolint:gosec // limit <= 100
	if ok {
		p.AfterCreatedAt, p.AfterID = &cur.At, uuid.NullUUID{UUID: cur.ID, Valid: true}
	}
	if v := req.Params.PublicationStatus; v != nil {
		if !v.Valid() {
			return nil, badRequest("publicationStatus is not valid")
		}
		p.PublicationStatus = text(new(string(*v)))
	}
	if v := req.Params.Readiness; v != nil {
		if !v.Valid() {
			return nil, badRequest("readiness is not valid")
		}
		p.Readiness = text(new(string(*v)))
	}
	if v := req.Params.SeasonId; v != nil {
		p.SeasonID = uuid.NullUUID{UUID: *v, Valid: true}
	}
	q, _ := s.q(ctx)
	if _, err := found(q.GetShow(ctx, req.ShowId))("show"); err != nil {
		return nil, err
	}
	rows, err := q.ListEpisodes(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("list episodes: %w", err)
	}
	rows, next := nextCursor(rows, limit, func(r catalogdb.ListEpisodesRow) any { return episodeCursor{r.CreatedAt, r.ID} })
	out := relayapi.ListEpisodes200JSONResponse{Items: make([]relayapi.Episode, 0, len(rows)), NextCursor: next}
	for _, r := range rows {
		out.Items = append(out.Items, toEpisode(fromList(r)))
	}
	return out, nil
}

// createEpisode implements createEpisode: a new episode with a freshly generated GUID (ADR 0006 G1) and
// its first draft revision.
func (s *Service) createEpisode(ctx context.Context, req relayapi.CreateEpisodeRequestObject) (relayapi.CreateEpisodeResponseObject, error) {
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	if err := validText("title", b.Title, 1, 500); err != nil {
		return nil, err
	}
	q, dbq := s.q(ctx)
	if _, err := found(q.GetShow(ctx, req.ShowId))("show"); err != nil {
		return nil, err
	}
	season := uuid.NullUUID{}
	if b.SeasonId != nil {
		sn, err := q.GetSeason(ctx, *b.SeasonId)
		if err != nil || sn.ShowID != req.ShowId {
			return nil, badRequest("seasonId is not a season of this show")
		}
		season = uuid.NullUUID{UUID: sn.ID, Valid: true}
	}
	ep, err := q.InsertEpisode(ctx, catalogdb.InsertEpisodeParams{ShowID: req.ShowId, SeasonID: season, Guid: uuid.NewString(), GuidOrigin: string(relayapi.Generated)})
	if err != nil {
		return nil, dbErr(err, "insert episode")
	}
	rev, err := q.InsertRevision(ctx, blankRevision(ep.ID, "initial", "draft", b.Title))
	if err != nil {
		return nil, dbErr(err, "insert first revision")
	}
	if err := s.audit(ctx, dbq, "episode.create", "episode", ep.ID, nil, map[string]any{"showId": ep.ShowID, "guid": ep.Guid, "revisionId": rev.ID}); err != nil {
		return nil, err
	}
	row, err := found(q.GetEpisode(ctx, ep.ID))("episode")
	if err != nil {
		return nil, err
	}
	loc := "/v0/episodes/" + ep.ID.String()
	return relayapi.CreateEpisode201JSONResponse{Body: toEpisode(fromGet(row)), Headers: relayapi.CreateEpisode201ResponseHeaders{Location: &loc}}, nil
}

// GetEpisode implements getEpisode.
func (s *Service) GetEpisode(ctx context.Context, req relayapi.GetEpisodeRequestObject) (relayapi.GetEpisodeResponseObject, error) {
	q, _ := s.q(ctx)
	row, err := found(q.GetEpisode(ctx, req.EpisodeId))("episode")
	if err != nil {
		return nil, err
	}
	return relayapi.GetEpisode200JSONResponse(toEpisode(fromGet(row))), nil
}

// deleteEpisode implements deleteEpisode: only an episode that was never released. The database writes
// the GUID tombstone.
func (s *Service) deleteEpisode(ctx context.Context, req relayapi.DeleteEpisodeRequestObject) (relayapi.DeleteEpisodeResponseObject, error) {
	q, dbq := s.q(ctx)
	ep, err := found(q.GetEpisode(ctx, req.EpisodeId))("episode")
	if err != nil {
		return nil, err
	}
	n, err := q.DeleteEpisode(ctx, ep.ID)
	if err != nil {
		return nil, dbErr(err, "delete episode")
	}
	if n == 0 {
		return nil, problem.Err(problem.Conflict("The episode has been released. Unpublish it instead."))
	}
	if err := s.audit(ctx, dbq, "episode.delete", "episode", ep.ID, map[string]any{"showId": ep.ShowID, "guid": ep.Guid}, nil); err != nil {
		return nil, err
	}
	return relayapi.DeleteEpisode204Response{}, nil
}
