package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/gracefulinfra/relay-api/internal/catalog/catalogdb"
	"github.com/gracefulinfra/relay-api/internal/platform/auth"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

// podcastNamespace is the UUIDv5 namespace the podcast namespace spec defines for podcast:guid (ADR 0006 G8).
var podcastNamespace = uuid.MustParse("ead4c236-bf58-58c6-a2c6-a6b28d128cb6")

// PodcastGUID is the podcast:guid for a feed URL: a UUIDv5 of the URL without its scheme and trailing slashes.
func PodcastGUID(feedURL string) uuid.UUID {
	u := strings.TrimPrefix(strings.TrimPrefix(feedURL, "https://"), "http://")
	return uuid.NewSHA1(podcastNamespace, []byte(strings.TrimRight(u, "/")))
}

func toShow(s catalogdb.CatalogShow) relayapi.Show {
	var cats []relayapi.ShowCategory
	_ = json.Unmarshal(s.Categories, &cats)
	if cats == nil {
		cats = []relayapi.ShowCategory{}
	}
	return relayapi.Show{
		Id: s.ID, NetworkId: s.NetworkID, Slug: s.Slug, PodcastGuid: s.PodcastGuid, Title: s.Title, Author: s.Author,
		Description: s.Description, Language: s.Language, Explicit: s.Explicit, Categories: cats, Status: relayapi.ShowStatus(s.Status),
		FeedUrl: s.FeedUrl, NewFeedUrl: nullableText(s.NewFeedUrl), ArtworkAssetId: nullableUUID(s.ArtworkAssetID), Copyright: nullableText(s.Copyright),
		RequireSeparateApprover: s.RequireSeparateApprover, TranscriptionAutoStart: s.TranscriptionAutoStart,
		LoudnessNormalization: s.LoudnessNormalization, AacRendition: s.AacRendition,
		CreatedAt: s.CreatedAt, UpdatedAt: s.UpdatedAt,
	}
}

func validCategories(cats []relayapi.ShowCategory) error {
	if len(cats) < 1 || len(cats) > 3 {
		return badRequest("categories must list 1-3 Apple Podcasts categories")
	}
	for _, c := range cats {
		if err := validText("category name", c.Name, 1, 100); err != nil {
			return err
		}
		if v, err := c.Subcategory.Get(); err == nil {
			if err := validText("subcategory", v, 1, 100); err != nil {
				return err
			}
		}
	}
	return nil
}

// ListShows implements listShows: admins see every show, other staff the shows they hold a grant on.
func (s *Service) ListShows(ctx context.Context, req relayapi.ListShowsRequestObject) (relayapi.ListShowsResponseObject, error) {
	after, err := afterID(req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	limit := pageLimit(req.Params.Limit)
	p := catalogdb.ListShowsParams{After: after, MaxRows: int32(limit) + 1} //nolint:gosec // limit <= 100
	if req.Params.Status != nil {
		p.Status = text(new(string(*req.Params.Status)))
	}
	if a, _ := auth.ActorFrom(ctx); !a.NetworkAdmin {
		uid, err := actorID(ctx)
		if err != nil {
			return nil, err
		}
		ids, err := s.Grants.GrantedShowIDs(ctx, uid)
		if err != nil {
			return nil, fmt.Errorf("granted shows: %w", err)
		}
		p.RestrictIds, p.VisibleIds = true, ids
	}
	q, _ := s.q(ctx)
	rows, err := q.ListShows(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("list shows: %w", err)
	}
	rows, next := nextCursor(rows, limit, func(r catalogdb.CatalogShow) any { return idCursor{r.ID} })
	out := relayapi.ListShows200JSONResponse{Items: make([]relayapi.Show, 0, len(rows)), NextCursor: next}
	for _, r := range rows {
		out.Items = append(out.Items, toShow(r))
	}
	return out, nil
}

// createShow implements createShow.
func (s *Service) createShow(ctx context.Context, req relayapi.CreateShowRequestObject) (relayapi.CreateShowResponseObject, error) {
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	for _, err := range []error{
		validSlug(b.Slug), validText("title", b.Title, 1, 500), validText("author", b.Author, 1, 500),
		validLanguage(b.Language), validCategories(b.Categories),
	} {
		if err != nil {
			return nil, err
		}
	}
	if b.Description != nil {
		if err := validText("description", *b.Description, 0, 4000); err != nil {
			return nil, err
		}
	}
	if b.Copyright != nil {
		if err := validText("copyright", *b.Copyright, 0, 1000); err != nil {
			return nil, err
		}
	}
	q, dbq := s.q(ctx)
	net, err := q.GetNetwork(ctx)
	if err != nil {
		return nil, fmt.Errorf("get network: %w", err)
	}
	cats, _ := json.Marshal(b.Categories)
	// The first canonical feed URL fixes podcast:guid for good (ADR 0006 G8); P1-10 serves it.
	feed := strings.TrimRight(net.SiteUrl, "/") + "/feeds/" + b.Slug + ".xml"
	row, err := q.InsertShow(ctx, catalogdb.InsertShowParams{
		NetworkID: net.ID, Slug: b.Slug, PodcastGuid: PodcastGUID(feed), Title: b.Title, Author: b.Author,
		Description: derefOr(b.Description, ""), Language: b.Language, Explicit: derefOr(b.Explicit, false),
		Categories: cats, FeedUrl: feed, Copyright: text(b.Copyright),
	})
	if err != nil {
		return nil, dbErr(err, "insert show")
	}
	if err := s.audit(ctx, dbq, "show.create", "show", row.ID, nil, map[string]any{"slug": row.Slug, "title": row.Title}); err != nil {
		return nil, err
	}
	loc := "/v0/shows/" + row.ID.String()
	return relayapi.CreateShow201JSONResponse{Body: toShow(row), Headers: relayapi.CreateShow201ResponseHeaders{ETag: etag(row.Version), Location: &loc}}, nil
}

func derefOr[T any](p *T, d T) T {
	if p == nil {
		return d
	}
	return *p
}

// GetShow implements getShow.
func (s *Service) GetShow(ctx context.Context, req relayapi.GetShowRequestObject) (relayapi.GetShowResponseObject, error) {
	q, _ := s.q(ctx)
	row, err := found(q.GetShow(ctx, req.ShowId))("show")
	if err != nil {
		return nil, err
	}
	return relayapi.GetShow200JSONResponse{Body: toShow(row), Headers: relayapi.GetShow200ResponseHeaders{ETag: etag(row.Version)}}, nil
}

// updateShow implements updateShow. Changing requireSeparateApprover needs a network admin.
func (s *Service) updateShow(ctx context.Context, req relayapi.UpdateShowRequestObject) (relayapi.UpdateShowResponseObject, error) {
	want, err := expectedVersion(req.Params.IfMatch)
	if err != nil {
		return nil, err
	}
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	q, dbq := s.q(ctx)
	cur, err := found(q.GetShow(ctx, req.ShowId))("show")
	if err != nil {
		return nil, err
	}
	if cur.Version != want {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	n := cur
	if b.RequireSeparateApprover != nil && *b.RequireSeparateApprover != cur.RequireSeparateApprover {
		if a, _ := auth.ActorFrom(ctx); !a.NetworkAdmin {
			return nil, problem.Err(problem.Forbidden())
		}
		n.RequireSeparateApprover = *b.RequireSeparateApprover
	}
	if b.Slug != nil {
		if err := validSlug(*b.Slug); err != nil {
			return nil, err
		}
		n.Slug = *b.Slug
	}
	if b.Title != nil {
		if err := validText("title", *b.Title, 1, 500); err != nil {
			return nil, err
		}
		n.Title = *b.Title
	}
	if b.Author != nil {
		if err := validText("author", *b.Author, 1, 500); err != nil {
			return nil, err
		}
		n.Author = *b.Author
	}
	if b.Description != nil {
		if err := validText("description", *b.Description, 0, 4000); err != nil {
			return nil, err
		}
		n.Description = *b.Description
	}
	if b.Language != nil {
		if err := validLanguage(*b.Language); err != nil {
			return nil, err
		}
		n.Language = *b.Language
	}
	if b.Explicit != nil {
		n.Explicit = *b.Explicit
	}
	if b.Categories != nil {
		if err := validCategories(*b.Categories); err != nil {
			return nil, err
		}
		n.Categories, _ = json.Marshal(*b.Categories)
	}
	if b.Status != nil {
		if !b.Status.Valid() {
			return nil, badRequest("status must be active or archived")
		}
		n.Status = string(*b.Status)
	}
	n.ArtworkAssetID = nullUUID(b.ArtworkAssetId, cur.ArtworkAssetID)
	n.Copyright = nullText(b.Copyright, cur.Copyright)
	if n.Copyright.Valid {
		if err := validText("copyright", n.Copyright.String, 0, 1000); err != nil {
			return nil, err
		}
	}
	if b.TranscriptionAutoStart != nil {
		n.TranscriptionAutoStart = *b.TranscriptionAutoStart
	}
	if b.LoudnessNormalization != nil {
		n.LoudnessNormalization = *b.LoudnessNormalization
	}
	if b.AacRendition != nil {
		n.AacRendition = *b.AacRendition
	}

	upd, err := q.UpdateShow(ctx, catalogdb.UpdateShowParams{
		ID: cur.ID, ExpectedVersion: want, Slug: n.Slug, Title: n.Title, Author: n.Author, Description: n.Description,
		Language: n.Language, Explicit: n.Explicit, Categories: n.Categories, Status: n.Status, ArtworkAssetID: n.ArtworkAssetID,
		Copyright: n.Copyright, RequireSeparateApprover: n.RequireSeparateApprover, TranscriptionAutoStart: n.TranscriptionAutoStart,
		LoudnessNormalization: n.LoudnessNormalization, AacRendition: n.AacRendition,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	if err != nil {
		return nil, dbErr(err, "update show")
	}
	before, after := map[string]any{}, map[string]any{}
	diff(before, after, "slug", cur.Slug, upd.Slug)
	diff(before, after, "title", cur.Title, upd.Title)
	diff(before, after, "status", cur.Status, upd.Status)
	diff(before, after, "requireSeparateApprover", cur.RequireSeparateApprover, upd.RequireSeparateApprover)
	diff(before, after, "transcriptionAutoStart", cur.TranscriptionAutoStart, upd.TranscriptionAutoStart)
	diff(before, after, "loudnessNormalization", cur.LoudnessNormalization, upd.LoudnessNormalization)
	diff(before, after, "aacRendition", cur.AacRendition, upd.AacRendition)
	if err := s.audit(ctx, dbq, "show.update", "show", upd.ID, before, after); err != nil {
		return nil, err
	}
	return relayapi.UpdateShow200JSONResponse{Body: toShow(upd), Headers: relayapi.UpdateShow200ResponseHeaders{ETag: etag(upd.Version)}}, nil
}

// diff records a field in before/after only when it changed.
func diff[T comparable](before, after map[string]any, key string, was, now T) {
	if was != now {
		before[key], after[key] = was, now
	}
}
