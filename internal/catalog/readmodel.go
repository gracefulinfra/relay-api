package catalog

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/gracefulinfra/relay-api/internal/catalog/catalogdb"
	"github.com/gracefulinfra/relay-api/internal/platform/db"
)

// The read models other modules use. They never query the catalog tables themselves (architecture rule
// 3): publishing builds manifests from EpisodeByID and RevisionByID, feeds from ShowByID, the site from
// ResolveShowSlug, and platform/staffauth resolves the show of a path parameter through the ShowFor*
// methods. They return plain Go values, not API types, so a contract change does not ripple into them.

// ErrNotFound is returned when the requested record does not exist.
var ErrNotFound = errors.New("catalog: not found")

// ShowInfo is a show as other modules see it.
type ShowInfo struct {
	ID, NetworkID, PodcastGUID uuid.UUID
	Slug, Title, Author        string
	Language, FeedURL          string
	Explicit, Archived         bool
	RequireSeparateApprover    bool
	ArtworkAssetID             uuid.NullUUID
	// Audio pipeline settings (P1-06).
	LoudnessNormalization, AACRendition bool
}

// EpisodeInfo is an episode's identity and state dimensions.
type EpisodeInfo struct {
	ID, ShowID          uuid.UUID
	SeasonID            uuid.NullUUID
	GUID, GUIDOrigin    string
	PublicationStatus   string
	OpenRevisionID      uuid.NullUUID
	ReleasedRevisionID  uuid.NullUUID
	CurrentManifestID   uuid.NullUUID
	OriginalPublishedAt *time.Time
	ScheduleGeneration  int
}

// RevisionInfo is a revision's identity and the fields other modules key on; the content is read through
// the API types.
type RevisionInfo struct {
	ID, EpisodeID                                        uuid.UUID
	Number                                               int
	Kind, State, Title                                   string
	EnclosureAssetID, TranscriptRevisionID, ChapterSetID uuid.NullUUID
}

// SlugResolution is the result of looking up a public show slug.
type SlugResolution struct {
	Show ShowInfo
	// Redirect is true when the slug was the show's earlier one: the site should answer 301 to the show's current slug.
	Redirect bool
}

func (s *Service) read(ctx context.Context) *catalogdb.Queries {
	return catalogdb.New(db.Querier(ctx, s.Pool))
}

func showInfo(r catalogdb.CatalogShow) ShowInfo {
	return ShowInfo{
		ID: r.ID, NetworkID: r.NetworkID, PodcastGUID: r.PodcastGuid, Slug: r.Slug, Title: r.Title, Author: r.Author,
		Language: r.Language, FeedURL: r.FeedUrl, Explicit: r.Explicit, Archived: r.Status == "archived",
		RequireSeparateApprover: r.RequireSeparateApprover, ArtworkAssetID: r.ArtworkAssetID,
		LoudnessNormalization: r.LoudnessNormalization, AACRendition: r.AacRendition,
	}
}

func missing(err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// ShowExists reports whether a show exists. platform/access uses it to validate grants.
func (s *Service) ShowExists(ctx context.Context, id uuid.UUID) (bool, error) {
	_, err := s.read(ctx).GetShow(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	return err == nil, err
}

// ShowByID returns a show, or ErrNotFound.
func (s *Service) ShowByID(ctx context.Context, id uuid.UUID) (ShowInfo, error) {
	r, err := s.read(ctx).GetShow(ctx, id)
	if err != nil {
		return ShowInfo{}, missing(err)
	}
	return showInfo(r), nil
}

// AudioSettings returns what the media pipeline should make for a show.
func (s *Service) AudioSettings(ctx context.Context, id uuid.UUID) (normalize, aac bool, err error) {
	show, err := s.ShowByID(ctx, id)
	return show.LoudnessNormalization, show.AACRendition, err
}

// ResolveShowSlug finds the show a public slug names, current or earlier. ErrNotFound if it names none.
func (s *Service) ResolveShowSlug(ctx context.Context, slug string) (SlugResolution, error) {
	q := s.read(ctx)
	r, err := q.GetShowBySlug(ctx, slug)
	if err == nil {
		return SlugResolution{Show: showInfo(r)}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return SlugResolution{}, fmt.Errorf("resolve slug: %w", err)
	}
	id, err := q.ResolveSlug(ctx, catalogdb.ResolveSlugParams{Kind: "show", Slug: slug})
	if err != nil {
		return SlugResolution{}, missing(err)
	}
	r, err = q.GetShow(ctx, id)
	if err != nil {
		return SlugResolution{}, missing(err)
	}
	return SlugResolution{Show: showInfo(r), Redirect: true}, nil
}

// EpisodeByID returns an episode's identity and state, or ErrNotFound.
func (s *Service) EpisodeByID(ctx context.Context, id uuid.UUID) (EpisodeInfo, error) {
	r, err := s.read(ctx).GetEpisode(ctx, id)
	if err != nil {
		return EpisodeInfo{}, missing(err)
	}
	return EpisodeInfo{
		ID: r.ID, ShowID: r.ShowID, SeasonID: r.SeasonID, GUID: r.Guid, GUIDOrigin: r.GuidOrigin, PublicationStatus: r.PublicationStatus,
		OpenRevisionID: r.OpenRevisionID, ReleasedRevisionID: r.ReleasedRevisionID, CurrentManifestID: r.CurrentManifestID,
		OriginalPublishedAt: r.OriginalPublishedAt, ScheduleGeneration: int(r.ScheduleGeneration),
	}, nil
}

// RevisionByID returns a revision, or ErrNotFound.
func (s *Service) RevisionByID(ctx context.Context, id uuid.UUID) (RevisionInfo, error) {
	r, err := s.read(ctx).GetRevision(ctx, id)
	if err != nil {
		return RevisionInfo{}, missing(err)
	}
	return RevisionInfo{
		ID: r.ID, EpisodeID: r.EpisodeID, Number: int(r.Number), Kind: r.Kind, State: r.State, Title: r.Title,
		EnclosureAssetID: r.EnclosureAssetID, TranscriptRevisionID: r.TranscriptRevisionID, ChapterSetID: r.ChapterSetID,
	}, nil
}

// The ShowFor* methods have the signature of staffauth.ShowResolver: they map the ID in a path parameter
// to the show that owns it, so the authorizer can check the caller's grant on that show.

// ShowForSeason resolves a season to its show.
func (s *Service) ShowForSeason(ctx context.Context, id uuid.UUID) (uuid.UUID, bool, error) {
	return s.resolve(s.read(ctx).ShowForSeason(ctx, id))
}

// ShowForEpisode resolves an episode to its show.
func (s *Service) ShowForEpisode(ctx context.Context, id uuid.UUID) (uuid.UUID, bool, error) {
	return s.resolve(s.read(ctx).ShowForEpisode(ctx, id))
}

// ShowForRevision resolves an episode revision to its show.
func (s *Service) ShowForRevision(ctx context.Context, id uuid.UUID) (uuid.UUID, bool, error) {
	return s.resolve(s.read(ctx).ShowForRevision(ctx, id))
}

func (s *Service) resolve(show uuid.UUID, err error) (uuid.UUID, bool, error) {
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	return show, err == nil, err
}
