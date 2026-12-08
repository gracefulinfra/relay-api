package api

import (
	"context"

	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

// Media operations (P1-04). When object storage is not configured (RELAY_S3_ENDPOINT unset) Media is nil
// and these answer 501 like every other operation that is not built.

// CreateUpload implements createUpload.
func (s *Server) CreateUpload(ctx context.Context, r relayapi.CreateUploadRequestObject) (relayapi.CreateUploadResponseObject, error) {
	if s.Media == nil {
		return s.Unimplemented.CreateUpload(ctx, r)
	}
	return s.Media.CreateUpload(ctx, r)
}

// ListEpisodeAssets implements listEpisodeAssets.
func (s *Server) ListEpisodeAssets(ctx context.Context, r relayapi.ListEpisodeAssetsRequestObject) (relayapi.ListEpisodeAssetsResponseObject, error) {
	if s.Media == nil {
		return s.Unimplemented.ListEpisodeAssets(ctx, r)
	}
	return s.Media.ListEpisodeAssets(ctx, r)
}

// GetAsset implements getAsset.
func (s *Server) GetAsset(ctx context.Context, r relayapi.GetAssetRequestObject) (relayapi.GetAssetResponseObject, error) {
	if s.Media == nil {
		return s.Unimplemented.GetAsset(ctx, r)
	}
	return s.Media.GetAsset(ctx, r)
}
