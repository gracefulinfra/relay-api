package jobs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/oapi-codegen/nullable"

	"github.com/gracefulinfra/relay-api/internal/platform/audit"
	"github.com/gracefulinfra/relay-api/internal/platform/auth"
	"github.com/gracefulinfra/relay-api/internal/platform/db"
	"github.com/gracefulinfra/relay-api/internal/platform/jobs/jobsdb"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

const (
	defaultLimit = 25
	maxLimit     = 100
)

type jobCursor struct {
	At time.Time `json:"t"`
	ID uuid.UUID `json:"i"`
}

// ShowForJob resolves the {jobId} path parameter for authorization.
func (s *Service) ShowForJob(ctx context.Context, id uuid.UUID) (uuid.UUID, bool, error) {
	job, err := jobsdb.New(db.Querier(ctx, s.Pool)).GetJob(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, false, nil
	}
	if err != nil {
		return uuid.Nil, false, err
	}
	return job.ShowID, true, nil
}

// ListJobs implements listJobs: newest first, limited to the shows the caller holds a grant on.
func (s *Service) ListJobs(ctx context.Context, req relayapi.ListJobsRequestObject) (relayapi.ListJobsResponseObject, error) {
	p := jobsdb.ListJobsParams{ShowIds: []uuid.UUID{}}
	actor, _ := auth.ActorFrom(ctx)
	if actor.NetworkAdmin {
		p.AllShows = true
	} else {
		uid, err := uuid.Parse(actor.ID)
		if err != nil {
			return nil, problem.Err(problem.Forbidden())
		}
		if p.ShowIds, err = s.Grants.GrantedShowIDs(ctx, uid); err != nil {
			return nil, fmt.Errorf("granted shows: %w", err)
		}
	}
	limit := defaultLimit
	if l := req.Params.Limit; l != nil {
		limit = min(max(int(*l), 1), maxLimit)
	}
	p.MaxRows = int32(limit) + 1 //nolint:gosec // limit <= 100
	if c := req.Params.Cursor; c != nil && *c != "" {
		raw, err := base64.RawURLEncoding.DecodeString(*c)
		var cur jobCursor
		if err != nil || json.Unmarshal(raw, &cur) != nil {
			return nil, problem.Err(problem.BadRequest("cursor is not valid"))
		}
		p.AfterCreatedAt, p.AfterID = &cur.At, uuid.NullUUID{UUID: cur.ID, Valid: true}
	}
	if v := req.Params.ShowId; v != nil {
		p.ShowID = uuid.NullUUID{UUID: *v, Valid: true}
	}
	if v := req.Params.SubjectId; v != nil {
		p.SubjectID = uuid.NullUUID{UUID: *v, Valid: true}
	}
	if v := req.Params.Kind; v != nil {
		if !v.Valid() {
			return nil, problem.Err(problem.BadRequest("kind is not valid"))
		}
		p.Kind = new(string(*v))
	}
	if v := req.Params.State; v != nil {
		if !v.Valid() {
			return nil, problem.Err(problem.BadRequest("state is not valid"))
		}
		p.State = new(string(*v))
	}
	rows, err := jobsdb.New(db.Querier(ctx, s.Pool)).ListJobs(ctx, p)
	if err != nil {
		return nil, fmt.Errorf("list jobs: %w", err)
	}
	next := nullable.NewNullNullable[string]()
	if len(rows) > limit {
		last := rows[limit-1]
		raw, _ := json.Marshal(jobCursor{At: last.CreatedAt, ID: last.ID})
		next = nullable.NewNullableWithValue(base64.RawURLEncoding.EncodeToString(raw))
		rows = rows[:limit]
	}
	items := make([]relayapi.ProcessingJob, 0, len(rows))
	for _, r := range rows {
		items = append(items, toAPI(r))
	}
	return relayapi.ListJobs200JSONResponse{Items: items, NextCursor: next}, nil
}

// GetJob implements getJob.
func (s *Service) GetJob(ctx context.Context, req relayapi.GetJobRequestObject) (relayapi.GetJobResponseObject, error) {
	job, err := jobsdb.New(db.Querier(ctx, s.Pool)).GetJob(ctx, req.JobId)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, problem.Err(problem.NotFound("No such job."))
	}
	if err != nil {
		return nil, fmt.Errorf("get job: %w", err)
	}
	return relayapi.GetJob200JSONResponse(toAPI(job)), nil
}

// RetryJob implements retryJob: the same job ID with a new attempt, queued in one transaction.
func (s *Service) RetryJob(ctx context.Context, req relayapi.RetryJobRequestObject) (relayapi.RetryJobResponseObject, error) {
	var tx pgx.Tx
	var err error
	if outer, ok := db.TxFrom(ctx); ok {
		tx, err = outer.Begin(ctx) // a savepoint, so a refusal leaves the request transaction usable
	} else {
		tx, err = s.Pool.Begin(ctx)
	}
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	job, err := s.retry(ctx, tx, req.JobId)
	if err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("commit: %w", err)
	}
	return relayapi.RetryJob202JSONResponse(toAPI(job)), nil
}

func (s *Service) retry(ctx context.Context, tx pgx.Tx, id uuid.UUID) (Job, error) {
	q := jobsdb.New(tx)
	before, err := q.GetJobForUpdate(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return Job{}, problem.Err(problem.NotFound("No such job."))
	}
	if err != nil {
		return Job{}, fmt.Errorf("get job: %w", err)
	}
	if before.State != StateFailed && before.State != StateCancelled {
		return Job{}, problem.Err(problem.Conflict("Only a failed or cancelled job can be retried; this one is " + before.State + "."))
	}
	if k := s.Kinds[before.Kind]; k.OnRetry != nil {
		if err := k.OnRetry(ctx, tx, before); err != nil {
			return Job{}, err
		}
	}
	job, err := q.RetryJob(ctx, id)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return Job{}, problem.Err(problem.Conflict("Another job is already active for the same subject and input."))
	}
	if err != nil {
		return Job{}, fmt.Errorf("retry job: %w", err)
	}
	if _, err := s.River.InsertTx(ctx, tx, DispatchArgs{JobID: job.ID, Attempt: job.Attempt}, nil); err != nil {
		return Job{}, fmt.Errorf("enqueue dispatch: %w", err)
	}
	actor, _ := auth.ActorFrom(ctx)
	uid, _ := uuid.Parse(actor.ID)
	if err := audit.Write(ctx, tx, audit.Event{Actor: uid, Action: "job.retry", ResourceType: "job", ResourceID: job.ID.String(),
		Before: map[string]any{"state": before.State, "attempt": before.Attempt},
		After:  map[string]any{"state": job.State, "attempt": job.Attempt}}); err != nil {
		return Job{}, err
	}
	return job, nil
}

func toAPI(j Job) relayapi.ProcessingJob {
	out := relayapi.ProcessingJob{
		Id: j.ID, Kind: relayapi.JobKind(j.Kind), SubjectType: j.SubjectType, SubjectId: j.SubjectID,
		State: relayapi.JobState(j.State), Attempt: int(j.Attempt), CreatedAt: j.CreatedAt,
		ExternalRef: nullable.NewNullNullable[string](), Problem: nullable.NewNullNullable[relayapi.Problem](),
		StartedAt: nullable.NewNullNullable[time.Time](), FinishedAt: nullable.NewNullNullable[time.Time](),
	}
	if j.WorkflowName != nil {
		out.ExternalRef = nullable.NewNullableWithValue(*j.WorkflowName)
	}
	if j.StartedAt != nil {
		out.StartedAt = nullable.NewNullableWithValue(*j.StartedAt)
	}
	if j.FinishedAt != nil {
		out.FinishedAt = nullable.NewNullableWithValue(*j.FinishedAt)
	}
	var p relayapi.Problem
	if j.Problem != nil && json.Unmarshal(j.Problem, &p) == nil {
		out.Problem = nullable.NewNullableWithValue(p)
	}
	return out
}
