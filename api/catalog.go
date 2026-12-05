package api

import (
	"context"

	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

// Catalog operations (P1-03): network, shows, seasons, episodes, revisions, people, topics. Delegating
// methods for the same reason as access.go.

// GetNetwork implements getNetwork.
func (s *Server) GetNetwork(ctx context.Context, r relayapi.GetNetworkRequestObject) (relayapi.GetNetworkResponseObject, error) {
	return s.Catalog.GetNetwork(ctx, r)
}

// UpdateNetwork implements updateNetwork.
func (s *Server) UpdateNetwork(ctx context.Context, r relayapi.UpdateNetworkRequestObject) (relayapi.UpdateNetworkResponseObject, error) {
	return s.Catalog.UpdateNetwork(ctx, r)
}

// ListShows implements listShows.
func (s *Server) ListShows(ctx context.Context, r relayapi.ListShowsRequestObject) (relayapi.ListShowsResponseObject, error) {
	return s.Catalog.ListShows(ctx, r)
}

// CreateShow implements createShow.
func (s *Server) CreateShow(ctx context.Context, r relayapi.CreateShowRequestObject) (relayapi.CreateShowResponseObject, error) {
	return s.Catalog.CreateShow(ctx, r)
}

// GetShow implements getShow.
func (s *Server) GetShow(ctx context.Context, r relayapi.GetShowRequestObject) (relayapi.GetShowResponseObject, error) {
	return s.Catalog.GetShow(ctx, r)
}

// UpdateShow implements updateShow.
func (s *Server) UpdateShow(ctx context.Context, r relayapi.UpdateShowRequestObject) (relayapi.UpdateShowResponseObject, error) {
	return s.Catalog.UpdateShow(ctx, r)
}

// ListSeasons implements listSeasons.
func (s *Server) ListSeasons(ctx context.Context, r relayapi.ListSeasonsRequestObject) (relayapi.ListSeasonsResponseObject, error) {
	return s.Catalog.ListSeasons(ctx, r)
}

// CreateSeason implements createSeason.
func (s *Server) CreateSeason(ctx context.Context, r relayapi.CreateSeasonRequestObject) (relayapi.CreateSeasonResponseObject, error) {
	return s.Catalog.CreateSeason(ctx, r)
}

// GetSeason implements getSeason.
func (s *Server) GetSeason(ctx context.Context, r relayapi.GetSeasonRequestObject) (relayapi.GetSeasonResponseObject, error) {
	return s.Catalog.GetSeason(ctx, r)
}

// UpdateSeason implements updateSeason.
func (s *Server) UpdateSeason(ctx context.Context, r relayapi.UpdateSeasonRequestObject) (relayapi.UpdateSeasonResponseObject, error) {
	return s.Catalog.UpdateSeason(ctx, r)
}

// DeleteSeason implements deleteSeason.
func (s *Server) DeleteSeason(ctx context.Context, r relayapi.DeleteSeasonRequestObject) (relayapi.DeleteSeasonResponseObject, error) {
	return s.Catalog.DeleteSeason(ctx, r)
}

// ListEpisodes implements listEpisodes.
func (s *Server) ListEpisodes(ctx context.Context, r relayapi.ListEpisodesRequestObject) (relayapi.ListEpisodesResponseObject, error) {
	return s.Catalog.ListEpisodes(ctx, r)
}

// CreateEpisode implements createEpisode.
func (s *Server) CreateEpisode(ctx context.Context, r relayapi.CreateEpisodeRequestObject) (relayapi.CreateEpisodeResponseObject, error) {
	return s.Catalog.CreateEpisode(ctx, r)
}

// GetEpisode implements getEpisode.
func (s *Server) GetEpisode(ctx context.Context, r relayapi.GetEpisodeRequestObject) (relayapi.GetEpisodeResponseObject, error) {
	return s.Catalog.GetEpisode(ctx, r)
}

// DeleteEpisode implements deleteEpisode.
func (s *Server) DeleteEpisode(ctx context.Context, r relayapi.DeleteEpisodeRequestObject) (relayapi.DeleteEpisodeResponseObject, error) {
	return s.Catalog.DeleteEpisode(ctx, r)
}

// PutEpisodeTopics implements putEpisodeTopics.
func (s *Server) PutEpisodeTopics(ctx context.Context, r relayapi.PutEpisodeTopicsRequestObject) (relayapi.PutEpisodeTopicsResponseObject, error) {
	return s.Catalog.PutEpisodeTopics(ctx, r)
}

// ListRevisions implements listRevisions.
func (s *Server) ListRevisions(ctx context.Context, r relayapi.ListRevisionsRequestObject) (relayapi.ListRevisionsResponseObject, error) {
	return s.Catalog.ListRevisions(ctx, r)
}

// CreateRevision implements createRevision.
func (s *Server) CreateRevision(ctx context.Context, r relayapi.CreateRevisionRequestObject) (relayapi.CreateRevisionResponseObject, error) {
	return s.Catalog.CreateRevision(ctx, r)
}

// GetRevision implements getRevision.
func (s *Server) GetRevision(ctx context.Context, r relayapi.GetRevisionRequestObject) (relayapi.GetRevisionResponseObject, error) {
	return s.Catalog.GetRevision(ctx, r)
}

// UpdateRevision implements updateRevision.
func (s *Server) UpdateRevision(ctx context.Context, r relayapi.UpdateRevisionRequestObject) (relayapi.UpdateRevisionResponseObject, error) {
	return s.Catalog.UpdateRevision(ctx, r)
}

// ListPeople implements listPeople.
func (s *Server) ListPeople(ctx context.Context, r relayapi.ListPeopleRequestObject) (relayapi.ListPeopleResponseObject, error) {
	return s.Catalog.ListPeople(ctx, r)
}

// CreatePerson implements createPerson.
func (s *Server) CreatePerson(ctx context.Context, r relayapi.CreatePersonRequestObject) (relayapi.CreatePersonResponseObject, error) {
	return s.Catalog.CreatePerson(ctx, r)
}

// GetPerson implements getPerson.
func (s *Server) GetPerson(ctx context.Context, r relayapi.GetPersonRequestObject) (relayapi.GetPersonResponseObject, error) {
	return s.Catalog.GetPerson(ctx, r)
}

// UpdatePerson implements updatePerson.
func (s *Server) UpdatePerson(ctx context.Context, r relayapi.UpdatePersonRequestObject) (relayapi.UpdatePersonResponseObject, error) {
	return s.Catalog.UpdatePerson(ctx, r)
}

// ListTopics implements listTopics.
func (s *Server) ListTopics(ctx context.Context, r relayapi.ListTopicsRequestObject) (relayapi.ListTopicsResponseObject, error) {
	return s.Catalog.ListTopics(ctx, r)
}

// CreateTopic implements createTopic.
func (s *Server) CreateTopic(ctx context.Context, r relayapi.CreateTopicRequestObject) (relayapi.CreateTopicResponseObject, error) {
	return s.Catalog.CreateTopic(ctx, r)
}

// UpdateTopic implements updateTopic.
func (s *Server) UpdateTopic(ctx context.Context, r relayapi.UpdateTopicRequestObject) (relayapi.UpdateTopicResponseObject, error) {
	return s.Catalog.UpdateTopic(ctx, r)
}
