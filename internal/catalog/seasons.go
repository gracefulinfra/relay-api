package catalog

import (
	"context"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"

	"github.com/gracefulinfra/relay-api/internal/catalog/catalogdb"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

func toSeason(s catalogdb.CatalogSeason) relayapi.Season {
	return relayapi.Season{Id: s.ID, ShowId: s.ShowID, Number: int(s.Number), Title: nullableText(s.Title), CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt}
}

type numberCursor struct {
	N int32 `json:"n"`
}

func validSeasonNumber(n int) error {
	if n < 1 || n > 100000 {
		return badRequest("number must be a positive integer")
	}
	return nil
}

// ListSeasons implements listSeasons.
func (s *Service) ListSeasons(ctx context.Context, req relayapi.ListSeasonsRequestObject) (relayapi.ListSeasonsResponseObject, error) {
	var cur numberCursor
	ok, err := decodeCursor(req.Params.Cursor, &cur)
	if err != nil {
		return nil, err
	}
	limit := pageLimit(req.Params.Limit)
	q, _ := s.q(ctx)
	if _, err := found(q.GetShow(ctx, req.ShowId))("show"); err != nil {
		return nil, err
	}
	p := catalogdb.ListSeasonsParams{ShowID: req.ShowId, MaxRows: int32(limit) + 1} //nolint:gosec // limit <= 100
	if ok {
		p.AfterNumber.Int32, p.AfterNumber.Valid = cur.N, true
	}
	rows, err := q.ListSeasons(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("list seasons: %w", err)
	}
	rows, next := nextCursor(rows, limit, func(r catalogdb.CatalogSeason) any { return numberCursor{r.Number} })
	out := relayapi.ListSeasons200JSONResponse{Items: make([]relayapi.Season, 0, len(rows)), NextCursor: next}
	for _, r := range rows {
		out.Items = append(out.Items, toSeason(r))
	}
	return out, nil
}

// createSeason implements createSeason.
func (s *Service) createSeason(ctx context.Context, req relayapi.CreateSeasonRequestObject) (relayapi.CreateSeasonResponseObject, error) {
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	if err := validSeasonNumber(b.Number); err != nil {
		return nil, err
	}
	if b.Title != nil {
		if err := validText("title", *b.Title, 0, 500); err != nil {
			return nil, err
		}
	}
	q, dbq := s.q(ctx)
	if _, err := found(q.GetShow(ctx, req.ShowId))("show"); err != nil {
		return nil, err
	}
	row, err := q.InsertSeason(ctx, catalogdb.InsertSeasonParams{ShowID: req.ShowId, Number: int32(b.Number), Title: text(b.Title)}) //nolint:gosec // bounded by validSeasonNumber
	if err != nil {
		return nil, dbErr(err, "insert season")
	}
	if err := s.audit(ctx, dbq, "season.create", "season", row.ID, nil, map[string]any{"showId": row.ShowID, "number": row.Number}); err != nil {
		return nil, err
	}
	loc := "/v0/seasons/" + row.ID.String()
	return relayapi.CreateSeason201JSONResponse{Body: toSeason(row), Headers: relayapi.CreateSeason201ResponseHeaders{ETag: etag(row.Version), Location: &loc}}, nil
}

// GetSeason implements getSeason.
func (s *Service) GetSeason(ctx context.Context, req relayapi.GetSeasonRequestObject) (relayapi.GetSeasonResponseObject, error) {
	q, _ := s.q(ctx)
	row, err := found(q.GetSeason(ctx, req.SeasonId))("season")
	if err != nil {
		return nil, err
	}
	return relayapi.GetSeason200JSONResponse{Body: toSeason(row), Headers: relayapi.GetSeason200ResponseHeaders{ETag: etag(row.Version)}}, nil
}

// updateSeason implements updateSeason.
func (s *Service) updateSeason(ctx context.Context, req relayapi.UpdateSeasonRequestObject) (relayapi.UpdateSeasonResponseObject, error) {
	want, err := expectedVersion(req.Params.IfMatch)
	if err != nil {
		return nil, err
	}
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	q, dbq := s.q(ctx)
	cur, err := found(q.GetSeason(ctx, req.SeasonId))("season")
	if err != nil {
		return nil, err
	}
	if cur.Version != want {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	n := cur
	if b.Number != nil {
		if err := validSeasonNumber(*b.Number); err != nil {
			return nil, err
		}
		n.Number = int32(*b.Number) //nolint:gosec // bounded by validSeasonNumber
	}
	n.Title = nullText(b.Title, cur.Title)
	if n.Title.Valid {
		if err := validText("title", n.Title.String, 0, 500); err != nil {
			return nil, err
		}
	}
	upd, err := q.UpdateSeason(ctx, catalogdb.UpdateSeasonParams{ID: cur.ID, ExpectedVersion: want, Number: n.Number, Title: n.Title})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	if err != nil {
		return nil, dbErr(err, "update season")
	}
	before, after := map[string]any{}, map[string]any{}
	diff(before, after, "number", cur.Number, upd.Number)
	diff(before, after, "title", cur.Title.String, upd.Title.String)
	if err := s.audit(ctx, dbq, "season.update", "season", upd.ID, before, after); err != nil {
		return nil, err
	}
	return relayapi.UpdateSeason200JSONResponse{Body: toSeason(upd), Headers: relayapi.UpdateSeason200ResponseHeaders{ETag: etag(upd.Version)}}, nil
}

// deleteSeason implements deleteSeason. A season that still has episodes is refused by the foreign key.
func (s *Service) deleteSeason(ctx context.Context, req relayapi.DeleteSeasonRequestObject) (relayapi.DeleteSeasonResponseObject, error) {
	want, err := expectedVersion(req.Params.IfMatch)
	if err != nil {
		return nil, err
	}
	q, dbq := s.q(ctx)
	cur, err := found(q.GetSeason(ctx, req.SeasonId))("season")
	if err != nil {
		return nil, err
	}
	if cur.Version != want {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	n, err := q.DeleteSeason(ctx, catalogdb.DeleteSeasonParams{ID: cur.ID, ExpectedVersion: want})
	if err != nil {
		var pe interface{ SQLState() string }
		if errors.As(err, &pe) && pe.SQLState() == "23503" {
			return nil, problem.Err(problem.Conflict("The season still has episodes. Move or delete them first."))
		}
		return nil, dbErr(err, "delete season")
	}
	if n == 0 {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	if err := s.audit(ctx, dbq, "season.delete", "season", cur.ID, map[string]any{"showId": cur.ShowID, "number": cur.Number}, nil); err != nil {
		return nil, err
	}
	return relayapi.DeleteSeason204Response{}, nil
}
