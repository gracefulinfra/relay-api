package catalog

import (
	"context"

	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

// Every mutating operation runs in a savepoint (atomic), so an operation that answers with a problem
// leaves no partial change behind.

// CreatePerson implements createPerson.
func (s *Service) CreatePerson(ctx context.Context, req relayapi.CreatePersonRequestObject) (relayapi.CreatePersonResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.CreatePersonResponseObject, error) {
		return s.createPerson(ctx, req)
	})
}

// CreateSeason implements createSeason.
func (s *Service) CreateSeason(ctx context.Context, req relayapi.CreateSeasonRequestObject) (relayapi.CreateSeasonResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.CreateSeasonResponseObject, error) {
		return s.createSeason(ctx, req)
	})
}

// CreateShow implements createShow.
func (s *Service) CreateShow(ctx context.Context, req relayapi.CreateShowRequestObject) (relayapi.CreateShowResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.CreateShowResponseObject, error) { return s.createShow(ctx, req) })
}

// CreateTopic implements createTopic.
func (s *Service) CreateTopic(ctx context.Context, req relayapi.CreateTopicRequestObject) (relayapi.CreateTopicResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.CreateTopicResponseObject, error) { return s.createTopic(ctx, req) })
}

// DeleteSeason implements deleteSeason. A season that still has episodes is refused by the foreign key.
func (s *Service) DeleteSeason(ctx context.Context, req relayapi.DeleteSeasonRequestObject) (relayapi.DeleteSeasonResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.DeleteSeasonResponseObject, error) {
		return s.deleteSeason(ctx, req)
	})
}

// PutEpisodeTopics implements putEpisodeTopics: replace the episode's topics.
func (s *Service) PutEpisodeTopics(ctx context.Context, req relayapi.PutEpisodeTopicsRequestObject) (relayapi.PutEpisodeTopicsResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.PutEpisodeTopicsResponseObject, error) {
		return s.putEpisodeTopics(ctx, req)
	})
}

// UpdateNetwork implements updateNetwork.
func (s *Service) UpdateNetwork(ctx context.Context, req relayapi.UpdateNetworkRequestObject) (relayapi.UpdateNetworkResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.UpdateNetworkResponseObject, error) {
		return s.updateNetwork(ctx, req)
	})
}

// UpdatePerson implements updatePerson.
func (s *Service) UpdatePerson(ctx context.Context, req relayapi.UpdatePersonRequestObject) (relayapi.UpdatePersonResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.UpdatePersonResponseObject, error) {
		return s.updatePerson(ctx, req)
	})
}

// UpdateSeason implements updateSeason.
func (s *Service) UpdateSeason(ctx context.Context, req relayapi.UpdateSeasonRequestObject) (relayapi.UpdateSeasonResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.UpdateSeasonResponseObject, error) {
		return s.updateSeason(ctx, req)
	})
}

// UpdateShow implements updateShow. Changing requireSeparateApprover needs a network admin.
func (s *Service) UpdateShow(ctx context.Context, req relayapi.UpdateShowRequestObject) (relayapi.UpdateShowResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.UpdateShowResponseObject, error) { return s.updateShow(ctx, req) })
}

// UpdateTopic implements updateTopic.
func (s *Service) UpdateTopic(ctx context.Context, req relayapi.UpdateTopicRequestObject) (relayapi.UpdateTopicResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.UpdateTopicResponseObject, error) { return s.updateTopic(ctx, req) })
}

// CreateEpisode implements createEpisode.
func (s *Service) CreateEpisode(ctx context.Context, req relayapi.CreateEpisodeRequestObject) (relayapi.CreateEpisodeResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.CreateEpisodeResponseObject, error) {
		return s.createEpisode(ctx, req)
	})
}

// DeleteEpisode implements deleteEpisode.
func (s *Service) DeleteEpisode(ctx context.Context, req relayapi.DeleteEpisodeRequestObject) (relayapi.DeleteEpisodeResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.DeleteEpisodeResponseObject, error) {
		return s.deleteEpisode(ctx, req)
	})
}

// CreateRevision implements createRevision.
func (s *Service) CreateRevision(ctx context.Context, req relayapi.CreateRevisionRequestObject) (relayapi.CreateRevisionResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.CreateRevisionResponseObject, error) {
		return s.createRevision(ctx, req)
	})
}

// UpdateRevision implements updateRevision.
func (s *Service) UpdateRevision(ctx context.Context, req relayapi.UpdateRevisionRequestObject) (relayapi.UpdateRevisionResponseObject, error) {
	return atomic(ctx, s.Pool, func(ctx context.Context) (relayapi.UpdateRevisionResponseObject, error) {
		return s.updateRevision(ctx, req)
	})
}
