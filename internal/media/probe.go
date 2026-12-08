package media

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/gracefulinfra/relay-api/internal/media/mediadb"
	"github.com/gracefulinfra/relay-api/internal/platform/jobs"
)

// ProbeTemplate is the WorkflowTemplate (relay-infra) that probes an uploaded file.
const ProbeTemplate = "relay-probe"

// JobKinds are the job kinds media owns. relay-api and relay-worker register the same set, because either
// may finish a job. P1-06 adds what a successful probe records (M6, M7).
func JobKinds() map[string]jobs.Kind {
	return map[string]jobs.Kind{"probe": {Name: "probe", Template: ProbeTemplate}}
}

const outboxBatch = 50

type uploadedEvent struct {
	AssetID    uuid.UUID `json:"assetId"`
	ShowID     uuid.UUID `json:"showId"`
	Role       string    `json:"role"`
	Bytes      int64     `json:"bytes"`
	SHA256     string    `json:"sha256"`
	StorageKey string    `json:"storageKey"`
}

// Outbox hands media events to the job system (M5). One transaction claims the events, moves each asset to
// `probing`, creates the job with its River entry, and marks the events published, so a crash at any point
// repeats the whole handoff or none of it.
type Outbox struct {
	Jobs *jobs.Service
	// Interval is the poll period.
	Interval time.Duration
	Log      *slog.Logger
}

// Run polls until ctx ends.
func (o *Outbox) Run(ctx context.Context) error {
	t := time.NewTicker(o.Interval)
	defer t.Stop()
	for {
		for {
			n, err := o.RunOnce(ctx)
			if err != nil && ctx.Err() == nil {
				o.Log.ErrorContext(ctx, "media outbox", slog.Any("error", err))
			}
			if err != nil || n < outboxBatch {
				break
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// RunOnce handles one batch and returns how many events it published.
func (o *Outbox) RunOnce(ctx context.Context) (int, error) {
	tx, err := o.Jobs.Pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	q := mediadb.New(tx)
	events, err := q.ClaimOutbox(ctx, outboxBatch)
	if err != nil {
		return 0, fmt.Errorf("claim outbox: %w", err)
	}
	ids := make([]int64, 0, len(events))
	for _, e := range events {
		if e.EventType == EventAssetUploaded {
			if err := o.probe(ctx, tx, e.Payload); err != nil {
				return 0, fmt.Errorf("outbox event %d: %w", e.ID, err)
			}
		}
		ids = append(ids, e.ID)
	}
	if len(ids) == 0 {
		return 0, nil
	}
	if err := q.MarkOutboxPublished(ctx, ids); err != nil {
		return 0, fmt.Errorf("mark published: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit: %w", err)
	}
	return len(ids), nil
}

func (o *Outbox) probe(ctx context.Context, tx pgx.Tx, payload []byte) error {
	var e uploadedEvent
	if err := json.Unmarshal(payload, &e); err != nil {
		return fmt.Errorf("payload: %w", err)
	}
	if _, err := mediadb.New(tx).SetAssetProbing(ctx, e.AssetID); errors.Is(err, pgx.ErrNoRows) {
		return nil // no longer `uploaded`: nothing to probe
	} else if err != nil {
		return err
	}
	_, err := o.Jobs.Enqueue(ctx, tx, jobs.Request{
		Kind: "probe", ShowID: e.ShowID, SubjectType: "asset", SubjectID: e.AssetID, InputHash: e.SHA256,
		Spec: jobs.Spec{Parameters: map[string]string{
			"input_key": e.StorageKey, "input_sha256": e.SHA256, "input_bytes": strconv.FormatInt(e.Bytes, 10), "role": e.Role,
		}},
	})
	return err
}
