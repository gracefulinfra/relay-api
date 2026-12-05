package catalog

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/gracefulinfra/relay-api/internal/catalog/catalogdb"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

func toTopic(t catalogdb.CatalogTopic) relayapi.Topic {
	return relayapi.Topic{Id: t.ID, Slug: t.Slug, Label: t.Label}
}

// ListTopics implements listTopics.
func (s *Service) ListTopics(ctx context.Context, req relayapi.ListTopicsRequestObject) (relayapi.ListTopicsResponseObject, error) {
	after, err := afterID(req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	limit := pageLimit(req.Params.Limit)
	q, _ := s.q(ctx)
	rows, err := q.ListTopics(ctx, catalogdb.ListTopicsParams{After: after, MaxRows: int32(limit) + 1}) //nolint:gosec // limit <= 100
	if err != nil {
		return nil, fmt.Errorf("list topics: %w", err)
	}
	rows, next := nextCursor(rows, limit, func(r catalogdb.CatalogTopic) any { return idCursor{r.ID} })
	out := relayapi.ListTopics200JSONResponse{Items: make([]relayapi.Topic, 0, len(rows)), NextCursor: next}
	for _, r := range rows {
		out.Items = append(out.Items, toTopic(r))
	}
	return out, nil
}

// createTopic implements createTopic.
func (s *Service) createTopic(ctx context.Context, req relayapi.CreateTopicRequestObject) (relayapi.CreateTopicResponseObject, error) {
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	if err := validSlug(b.Slug); err != nil {
		return nil, err
	}
	if err := validText("label", b.Label, 1, 100); err != nil {
		return nil, err
	}
	q, dbq := s.q(ctx)
	row, err := q.InsertTopic(ctx, catalogdb.InsertTopicParams{Slug: b.Slug, Label: b.Label})
	if err != nil {
		return nil, dbErr(err, "insert topic")
	}
	if err := s.audit(ctx, dbq, "topic.create", "topic", row.ID, nil, map[string]any{"slug": row.Slug, "label": row.Label}); err != nil {
		return nil, err
	}
	loc := "/v0/topics/" + row.ID.String()
	return relayapi.CreateTopic201JSONResponse{Body: toTopic(row), Headers: relayapi.CreateTopic201ResponseHeaders{ETag: etag(row.Version), Location: &loc}}, nil
}

// updateTopic implements updateTopic.
func (s *Service) updateTopic(ctx context.Context, req relayapi.UpdateTopicRequestObject) (relayapi.UpdateTopicResponseObject, error) {
	want, err := expectedVersion(req.Params.IfMatch)
	if err != nil {
		return nil, err
	}
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	q, dbq := s.q(ctx)
	cur, err := found(q.GetTopic(ctx, req.TopicId))("topic")
	if err != nil {
		return nil, err
	}
	if cur.Version != want {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	n := cur
	if b.Slug != nil {
		if err := validSlug(*b.Slug); err != nil {
			return nil, err
		}
		n.Slug = *b.Slug
	}
	if b.Label != nil {
		if err := validText("label", *b.Label, 1, 100); err != nil {
			return nil, err
		}
		n.Label = *b.Label
	}
	upd, err := q.UpdateTopic(ctx, catalogdb.UpdateTopicParams{ID: cur.ID, ExpectedVersion: want, Slug: n.Slug, Label: n.Label})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	if err != nil {
		return nil, dbErr(err, "update topic")
	}
	before, after := map[string]any{}, map[string]any{}
	diff(before, after, "slug", cur.Slug, upd.Slug)
	diff(before, after, "label", cur.Label, upd.Label)
	if err := s.audit(ctx, dbq, "topic.update", "topic", upd.ID, before, after); err != nil {
		return nil, err
	}
	return relayapi.UpdateTopic200JSONResponse{Body: toTopic(upd), Headers: relayapi.UpdateTopic200ResponseHeaders{ETag: etag(upd.Version)}}, nil
}

// putEpisodeTopics implements putEpisodeTopics: replace the episode's topics.
func (s *Service) putEpisodeTopics(ctx context.Context, req relayapi.PutEpisodeTopicsRequestObject) (relayapi.PutEpisodeTopicsResponseObject, error) {
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	if len(b.TopicIds) > 20 {
		return nil, badRequest("an episode has at most 20 topics")
	}
	ids := slices.Clone(b.TopicIds)
	slices.SortFunc(ids, func(a, b uuid.UUID) int { return slices.Compare(a[:], b[:]) })
	if len(slices.Compact(slices.Clone(ids))) != len(ids) {
		return nil, badRequest("topicIds must be unique")
	}
	q, dbq := s.q(ctx)
	ep, err := found(q.GetEpisode(ctx, req.EpisodeId))("episode")
	if err != nil {
		return nil, err
	}
	if ids == nil {
		ids = []uuid.UUID{}
	}
	if n, err := q.CountTopics(ctx, ids); err != nil {
		return nil, fmt.Errorf("count topics: %w", err)
	} else if int(n) != len(ids) {
		return nil, badRequest("topicIds names a topic that does not exist")
	}
	if err := q.DeleteEpisodeTopics(ctx, ep.ID); err != nil {
		return nil, fmt.Errorf("clear topics: %w", err)
	}
	if err := q.InsertEpisodeTopics(ctx, catalogdb.InsertEpisodeTopicsParams{EpisodeID: ep.ID, TopicIds: ids}); err != nil {
		return nil, dbErr(err, "set topics")
	}
	if err := q.TouchEpisode(ctx, ep.ID); err != nil {
		return nil, fmt.Errorf("touch episode: %w", err)
	}
	if err := s.audit(ctx, dbq, "episode.topics.put", "episode", ep.ID, map[string]any{"topicIds": ep.TopicIds}, map[string]any{"topicIds": ids}); err != nil {
		return nil, err
	}
	return relayapi.PutEpisodeTopics200JSONResponse{TopicIds: ids}, nil
}
