package api

import (
	"context"

	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

// Job operations (P1-05).

// ListJobs implements listJobs.
func (s *Server) ListJobs(ctx context.Context, r relayapi.ListJobsRequestObject) (relayapi.ListJobsResponseObject, error) {
	if s.Jobs == nil {
		return s.Unimplemented.ListJobs(ctx, r)
	}
	return s.Jobs.ListJobs(ctx, r)
}

// GetJob implements getJob.
func (s *Server) GetJob(ctx context.Context, r relayapi.GetJobRequestObject) (relayapi.GetJobResponseObject, error) {
	if s.Jobs == nil {
		return s.Unimplemented.GetJob(ctx, r)
	}
	return s.Jobs.GetJob(ctx, r)
}

// RetryJob implements retryJob.
func (s *Server) RetryJob(ctx context.Context, r relayapi.RetryJobRequestObject) (relayapi.RetryJobResponseObject, error) {
	if s.Jobs == nil {
		return s.Unimplemented.RetryJob(ctx, r)
	}
	return s.Jobs.RetryJob(ctx, r)
}
