package media

// The audio pipeline (P1-06): what happens to a master after upload.
//
//	uploaded --probe job--> ready (M6) or rejected (M7)
//	ready: rendition rows are planned `queued` (M4) and one encode_audio job makes them all
//	queued --submitted--> processing (M8) --verified--> ready (M9) or failed (M10), retried (M11)

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"strconv"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/gracefulinfra/relay-api/internal/media/mediadb"
	"github.com/gracefulinfra/relay-api/internal/platform/db"
	"github.com/gracefulinfra/relay-api/internal/platform/jobs"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
)

// Job kinds media owns, and the WorkflowTemplates (relay-infra) that run them.
const (
	KindProbe       = "probe"
	KindEncodeAudio = "encode_audio"

	ProbeTemplate       = "relay-probe"
	EncodeAudioTemplate = "audio-process"
)

// Settings reads a show's choices for its renditions. The catalog owns shows, so the caller wires in
// catalog.Service.AudioSettings.
type Settings func(ctx context.Context, showID uuid.UUID) (normalize, aac bool, err error)

// JobKinds are the job kinds media owns. relay-api and relay-worker register the same set, because either
// may finish a job.
func JobKinds(settings Settings) map[string]jobs.Kind {
	p := pipeline{settings: settings}
	return map[string]jobs.Kind{
		KindProbe: {Name: KindProbe, Template: ProbeTemplate,
			OnSucceeded: p.probed, OnFailed: p.probeFailed, OnRetry: p.retryProbe},
		KindEncodeAudio: {Name: KindEncodeAudio, Template: EncodeAudioTemplate,
			OnStarted: p.encoding, OnSucceeded: p.encoded, OnFailed: p.encodeFailed, OnRetry: p.retryEncode},
	}
}

type pipeline struct{ settings Settings }

// probeResult is what `relay-media-audio probe` reports.
type probeResult struct {
	Format      string `json:"format"`
	DurationMs  int64  `json:"durationMs"`
	BitrateKbps int32  `json:"bitrateKbps"`
}

var masterFormats = map[string]bool{"mp3": true, "wav": true, "flac": true, "aac_m4a": true, "opus": true}

type renditionKind struct{ name, format, mediaType, mime, suffix string }

var (
	renditionMP3      = renditionKind{"mp3", "mp3", "audio", "audio/mpeg", ".mp3"}
	renditionM4A      = renditionKind{"m4a", "aac_m4a", "audio", "audio/mp4", ".m4a"}
	renditionWaveform = renditionKind{"waveform", "waveform_json", "text", "application/json", ".waveform.json"}
)

// probed is M6: the master is ready, and the renditions the show's settings require are planned and queued.
func (p pipeline) probed(ctx context.Context, s *jobs.Service, tx pgx.Tx, job jobs.Job, _ []jobs.Artifact, result json.RawMessage) error {
	var r probeResult
	if err := json.Unmarshal(result, &r); err != nil || !masterFormats[r.Format] || r.DurationMs <= 0 {
		return &jobs.RejectError{Reason: "The probe did not report a usable format and duration."}
	}
	q := mediadb.New(tx)
	var bitrate *int32
	if r.BitrateKbps > 0 {
		bitrate = &r.BitrateKbps
	}
	n, err := q.SetAssetReady(ctx, mediadb.SetAssetReadyParams{ID: job.SubjectID, Format: &r.Format, DurationMs: &r.DurationMs, BitrateKbps: bitrate})
	if err != nil {
		return err
	}
	if n == 0 {
		return nil // no longer probing: nothing to plan
	}
	master, err := q.GetAsset(ctx, job.SubjectID)
	if err != nil {
		return err
	}
	normalize, aac, err := p.settings(db.WithTx(ctx, tx), master.ShowID)
	if err != nil {
		return fmt.Errorf("show settings: %w", err)
	}
	kinds := []renditionKind{renditionMP3}
	if aac {
		kinds = append(kinds, renditionM4A)
	}
	kinds = append(kinds, renditionWaveform)

	base := strings.TrimSuffix(master.FileName, path.Ext(master.FileName))
	if base == "" {
		base = "audio"
	}
	if len(base) > 200 {
		base = base[:200]
	}
	spec := jobs.Spec{Parameters: map[string]string{
		"input_key": deref(master.StorageKey), "input_sha256": deref(master.Sha256),
		"input_bytes": strconv.FormatInt(derefInt(master.Bytes), 10), "normalize": strconv.FormatBool(normalize),
	}}
	for _, k := range kinds {
		lineage, version := uuid.New(), int32(1)
		li, err := q.RenditionLineage(ctx, mediadb.RenditionLineageParams{Format: &k.format, LineageID: master.LineageID})
		switch {
		case err == nil:
			lineage, version = li.LineageID, li.LatestVersion+1
		case !errors.Is(err, pgx.ErrNoRows):
			return fmt.Errorf("rendition lineage: %w", err)
		}
		// Conventions rule 5 and the P1-06 layout: a new version is a new key.
		key := fmt.Sprintf("renditions/%s/%s/%s/v%d/%s%s", master.ShowID, master.EpisodeID, master.ID, version, base, k.suffix)
		if err := q.InsertRendition(ctx, mediadb.InsertRenditionParams{
			ID: uuid.New(), ShowID: master.ShowID, EpisodeID: master.EpisodeID, LineageID: lineage, Version: version,
			Edition: master.Edition, FileName: base + k.suffix, DeclaredMime: k.mime, Format: &k.format, MediaType: &k.mediaType,
			SourceAssetID: uuid.NullUUID{UUID: master.ID, Valid: true}, StorageKey: &key, CreatedBy: master.CreatedBy,
		}); err != nil {
			return fmt.Errorf("plan rendition %s: %w", k.name, err)
		}
		spec.Outputs = append(spec.Outputs, jobs.Output{Name: k.name, Key: key})
	}
	_, err = s.Enqueue(ctx, tx, jobs.Request{
		Kind: KindEncodeAudio, ShowID: master.ShowID, SubjectType: "asset", SubjectID: master.ID,
		InputHash: deref(master.Sha256), Spec: spec,
	})
	return err
}

// probeFailed is M7 when the input is to blame. Any other failure leaves the asset `probing`, to be retried.
func (pipeline) probeFailed(ctx context.Context, tx pgx.Tx, job jobs.Job, raw json.RawMessage) error {
	if !isInvalidMedia(raw) {
		return nil
	}
	_, err := mediadb.New(tx).SetAssetInvalid(ctx, mediadb.SetAssetInvalidParams{ID: job.SubjectID, Problem: raw})
	return err
}

func isInvalidMedia(raw json.RawMessage) bool {
	var p struct {
		Type string `json:"type"`
	}
	return json.Unmarshal(raw, &p) == nil && strings.HasSuffix(p.Type, jobs.SlugInvalidMedia)
}

func (pipeline) retryProbe(_ context.Context, _ pgx.Tx, job jobs.Job) error {
	if isInvalidMedia(job.Problem) {
		return problem.Err(problem.Conflict("The file is not usable audio. Upload a new version."))
	}
	return nil
}

func outputKeys(job jobs.Job) ([]string, map[string]string, error) {
	var spec jobs.Spec
	if err := json.Unmarshal(job.Spec, &spec); err != nil {
		return nil, nil, fmt.Errorf("job %s spec: %w", job.ID, err)
	}
	keys, names := make([]string, 0, len(spec.Outputs)), map[string]string{}
	for _, o := range spec.Outputs {
		keys = append(keys, o.Key)
		names[o.Name] = o.Key
	}
	return keys, names, nil
}

func (pipeline) encoding(ctx context.Context, tx pgx.Tx, job jobs.Job) error {
	keys, _, err := outputKeys(job)
	if err != nil {
		return err
	}
	return mediadb.New(tx).SetRenditionsProcessing(ctx, mediadb.SetRenditionsProcessingParams{SourceAssetID: source(job), Keys: keys})
}

type encodeResult struct {
	Files map[string]struct {
		DurationMs  int64 `json:"durationMs"`
		BitrateKbps int32 `json:"bitrateKbps"`
	} `json:"files"`
}

// encoded is M9. The job system has already re-read every output and matched its size and SHA-256.
func (pipeline) encoded(ctx context.Context, _ *jobs.Service, tx pgx.Tx, job jobs.Job, outputs []jobs.Artifact, result json.RawMessage) error {
	var r encodeResult
	if err := json.Unmarshal(result, &r); err != nil {
		return &jobs.RejectError{Reason: "The workflow did not report what it encoded."}
	}
	for _, o := range outputs {
		if r.Files[o.Name].DurationMs <= 0 || o.Bytes <= 0 {
			return &jobs.RejectError{Reason: "Output " + o.Name + " has no duration or is empty."}
		}
	}
	q := mediadb.New(tx)
	for _, o := range outputs {
		f := r.Files[o.Name]
		var bitrate *int32
		if f.BitrateKbps > 0 {
			bitrate = &f.BitrateKbps
		}
		key, sum, size := o.Key, o.SHA256, o.Bytes
		if _, err := q.SetRenditionReady(ctx, mediadb.SetRenditionReadyParams{SourceAssetID: source(job), StorageKey: &key,
			Bytes: &size, Sha256: &sum, DurationMs: &f.DurationMs, BitrateKbps: bitrate}); err != nil {
			return fmt.Errorf("register rendition %s: %w", o.Name, err)
		}
	}
	return nil
}

func (pipeline) encodeFailed(ctx context.Context, tx pgx.Tx, job jobs.Job, raw json.RawMessage) error {
	keys, _, err := outputKeys(job)
	if err != nil {
		return err
	}
	return mediadb.New(tx).SetRenditionsFailed(ctx, mediadb.SetRenditionsFailedParams{SourceAssetID: source(job), Problem: raw, Keys: keys})
}

func (pipeline) retryEncode(ctx context.Context, tx pgx.Tx, job jobs.Job) error {
	keys, _, err := outputKeys(job)
	if err != nil {
		return err
	}
	return mediadb.New(tx).SetRenditionsQueued(ctx, mediadb.SetRenditionsQueuedParams{SourceAssetID: source(job), Keys: keys})
}

func source(job jobs.Job) uuid.NullUUID { return uuid.NullUUID{UUID: job.SubjectID, Valid: true} }

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func derefInt(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}
