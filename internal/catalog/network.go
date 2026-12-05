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

func toNetwork(n catalogdb.CatalogNetwork) relayapi.Network {
	return relayapi.Network{
		Id: n.ID, Slug: n.Slug, Name: n.Name, DefaultLanguage: n.DefaultLanguage, SiteUrl: n.SiteUrl,
		RetiredVersionRetentionDays: int(n.RetiredVersionRetentionDays), UpdatedAt: n.UpdatedAt,
	}
}

// GetNetwork implements getNetwork.
func (s *Service) GetNetwork(ctx context.Context, _ relayapi.GetNetworkRequestObject) (relayapi.GetNetworkResponseObject, error) {
	q, _ := s.q(ctx)
	n, err := q.GetNetwork(ctx)
	if err != nil {
		return nil, fmt.Errorf("get network: %w", err)
	}
	return relayapi.GetNetwork200JSONResponse{Body: toNetwork(n), Headers: relayapi.GetNetwork200ResponseHeaders{ETag: etag(n.Version)}}, nil
}

// updateNetwork implements updateNetwork.
func (s *Service) updateNetwork(ctx context.Context, req relayapi.UpdateNetworkRequestObject) (relayapi.UpdateNetworkResponseObject, error) {
	want, err := expectedVersion(req.Params.IfMatch)
	if err != nil {
		return nil, err
	}
	if req.Body == nil {
		return nil, badRequest("a body is required")
	}
	q, dbq := s.q(ctx)
	cur, err := q.GetNetwork(ctx)
	if err != nil {
		return nil, fmt.Errorf("get network: %w", err)
	}
	if cur.Version != want {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	next := cur
	if b := req.Body; b.Name != nil {
		if err := validText("name", *b.Name, 1, 200); err != nil {
			return nil, err
		}
		next.Name = *b.Name
	}
	if b := req.Body; b.DefaultLanguage != nil {
		if err := validLanguage(*b.DefaultLanguage); err != nil {
			return nil, err
		}
		next.DefaultLanguage = *b.DefaultLanguage
	}
	if b := req.Body; b.RetiredVersionRetentionDays != nil {
		if *b.RetiredVersionRetentionDays < 30 || *b.RetiredVersionRetentionDays > 36500 {
			return nil, badRequest("retiredVersionRetentionDays must be at least 30 (ADR 0006 V8)")
		}
		next.RetiredVersionRetentionDays = int32(*b.RetiredVersionRetentionDays) //nolint:gosec // bounded above
	}
	upd, err := q.UpdateNetwork(ctx, catalogdb.UpdateNetworkParams{
		Name: next.Name, DefaultLanguage: next.DefaultLanguage, RetiredVersionRetentionDays: next.RetiredVersionRetentionDays, ExpectedVersion: want,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	if err != nil {
		return nil, dbErr(err, "update network")
	}
	if err := s.audit(ctx, dbq, "network.update", "network", upd.ID,
		map[string]any{"name": cur.Name, "defaultLanguage": cur.DefaultLanguage, "retiredVersionRetentionDays": cur.RetiredVersionRetentionDays},
		map[string]any{"name": upd.Name, "defaultLanguage": upd.DefaultLanguage, "retiredVersionRetentionDays": upd.RetiredVersionRetentionDays}); err != nil {
		return nil, err
	}
	return relayapi.UpdateNetwork200JSONResponse{Body: toNetwork(upd), Headers: relayapi.UpdateNetwork200ResponseHeaders{ETag: etag(upd.Version)}}, nil
}
