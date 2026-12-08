package jobs

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/riverqueue/river"

	"github.com/gracefulinfra/relay-api/internal/platform/jobs/jobsdb"
)

// maxDispatchAttempts bounds River's retries of one submission (backoff spreads them over a few minutes).
// Retries of the work itself belong to the WorkflowTemplate's retryStrategy.
const maxDispatchAttempts = 5

// DispatchArgs submits one attempt of a job to Argo.
type DispatchArgs struct {
	JobID   uuid.UUID `json:"job_id"`
	Attempt int32     `json:"attempt"`
}

// Kind implements river.JobArgs.
func (DispatchArgs) Kind() string { return "platform.job_dispatch" }

// InsertOpts implements river.JobArgsWithInsertOpts: one live dispatch per attempt.
func (DispatchArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: maxDispatchAttempts, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

// DispatchWorker is the Argo dispatcher. Every step is safe to repeat: the workflow name is fixed by the
// job and the attempt, so a crash between the submission and the row update ends in a conflict that is
// adopted, never in a second workflow.
type DispatchWorker struct {
	river.WorkerDefaults[DispatchArgs]
	Svc *Service
}

// Work implements river.Worker.
func (w *DispatchWorker) Work(ctx context.Context, rj *river.Job[DispatchArgs]) error {
	if w.Svc.Argo == nil {
		return river.JobSnooze(time.Minute) // no cluster configured here; leave the job queued
	}
	q := jobsdb.New(w.Svc.Pool)
	job, err := q.GetJob(ctx, rj.Args.JobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.Attempt != rj.Args.Attempt || job.State != StateQueued {
		return nil
	}
	name, err := w.Svc.submit(ctx, job)
	if err != nil {
		msg := truncate(err.Error(), 1000)
		if nerr := q.NoteJobError(ctx, jobsdb.NoteJobErrorParams{ID: job.ID, Attempt: job.Attempt, LastError: &msg}); nerr != nil {
			w.Svc.Log.WarnContext(ctx, "note dispatch error", slog.Any("error", nerr))
		}
		if errors.Is(err, ErrWorkflowRejected) || rj.Attempt >= rj.MaxAttempts {
			if ferr := w.Svc.failAttempt(ctx, job.ID, job.Attempt, "dispatch-failed", "Could not start processing", msg); ferr != nil {
				return errors.Join(err, ferr)
			}
			return river.JobCancel(err)
		}
		return err
	}
	err = w.Svc.inTx(ctx, func(tx pgx.Tx) error {
		n, err := jobsdb.New(tx).MarkSubmitted(ctx, jobsdb.MarkSubmittedParams{ID: job.ID, Attempt: job.Attempt, WorkflowName: &name})
		if k := w.Svc.Kinds[job.Kind]; err == nil && n == 1 && k.OnStarted != nil {
			err = k.OnStarted(ctx, tx, job)
		}
		return err
	})
	if err != nil {
		return fmt.Errorf("mark submitted: %w", err)
	}
	return nil
}

// submit creates the attempt's workflow, or adopts it if it already exists.
func (s *Service) submit(ctx context.Context, job Job) (string, error) {
	kind, ok := s.Kinds[job.Kind]
	if !ok {
		return "", fmt.Errorf("%w: no workflow template for kind %q", ErrWorkflowRejected, job.Kind)
	}
	spec, err := decodeSpec(job)
	if err != nil {
		return "", err
	}
	outputs, err := json.Marshal(append([]Output{}, spec.Outputs...))
	if err != nil {
		return "", err
	}
	expires := time.Now().Add(s.Signer.TTL).Unix()
	params := map[string]string{
		"job_id":           job.ID.String(),
		"attempt":          strconv.Itoa(int(job.Attempt)),
		"outputs":          string(outputs),
		"callback_url":     s.CallbackURL + "/internal/jobs/" + job.ID.String() + "/complete",
		"callback_key":     s.Signer.AttemptKey(job.ID, job.Attempt, expires),
		"callback_expires": strconv.FormatInt(expires, 10),
	}
	for k, v := range spec.Parameters {
		if _, reserved := params[k]; !reserved {
			params[k] = v
		}
	}
	name := WorkflowName(job.ID, job.Attempt)
	err = s.Argo.Submit(ctx, Workflow{Name: name, Template: kind.Template, Parameters: params, Labels: map[string]string{
		LabelJobID: job.ID.String(), LabelAttempt: strconv.Itoa(int(job.Attempt)), LabelKind: job.Kind,
	}})
	if errors.Is(err, ErrWorkflowExists) {
		have, gerr := s.Argo.Get(ctx, name)
		if gerr != nil {
			return "", fmt.Errorf("adopt workflow: %w", gerr)
		}
		if have.Labels[LabelJobID] != job.ID.String() {
			return "", fmt.Errorf("%w: %s exists and belongs to another job", ErrWorkflowRejected, name)
		}
		return name, nil
	}
	return name, err
}

// VerifyArgs checks the outputs an attempt reported.
type VerifyArgs struct {
	JobID   uuid.UUID `json:"job_id"`
	Attempt int32     `json:"attempt"`
}

// Kind implements river.JobArgs.
func (VerifyArgs) Kind() string { return "platform.job_verify" }

// InsertOpts implements river.JobArgsWithInsertOpts.
func (VerifyArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: maxDispatchAttempts, UniqueOpts: river.UniqueOpts{ByArgs: true}}
}

// VerifyWorker re-reads each output and compares size and SHA-256 before the job may succeed.
type VerifyWorker struct {
	river.WorkerDefaults[VerifyArgs]
	Svc *Service
}

// Timeout implements river.Worker: hashing a large output takes longer than the default.
func (*VerifyWorker) Timeout(*river.Job[VerifyArgs]) time.Duration { return 30 * time.Minute }

// Work implements river.Worker.
func (w *VerifyWorker) Work(ctx context.Context, rj *river.Job[VerifyArgs]) error {
	job, err := jobsdb.New(w.Svc.Pool).GetJob(ctx, rj.Args.JobID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	if job.Attempt != rj.Args.Attempt || job.State != StateRunning || job.Result == nil {
		return nil
	}
	var outputs []Artifact
	if err := json.Unmarshal(job.Result, &outputs); err != nil {
		return fmt.Errorf("job %s result: %w", job.ID, err)
	}
	mismatch, err := w.Svc.verify(ctx, outputs)
	if err != nil {
		if rj.Attempt >= rj.MaxAttempts {
			return w.Svc.failAttempt(ctx, job.ID, job.Attempt, "output-verification-failed", "Outputs could not be checked", err.Error())
		}
		return err
	}
	if mismatch != "" {
		return w.Svc.failAttempt(ctx, job.ID, job.Attempt, "output-verification-failed", "Outputs do not match", mismatch)
	}
	var finished *Job
	err = w.Svc.inTx(ctx, func(tx pgx.Tx) error {
		cur, err := jobsdb.New(tx).GetJobForUpdate(ctx, job.ID)
		if err != nil {
			return err
		}
		if cur.Attempt != job.Attempt || cur.State != StateRunning {
			return nil
		}
		finished, err = w.Svc.succeed(ctx, tx, cur, outputs, cur.Detail, nil)
		return err
	})
	if err != nil {
		return err
	}
	w.Svc.observe(finished)
	return nil
}

// verify returns why the stored objects differ from the inventory, or "". An error means storage could
// not be asked.
func (s *Service) verify(ctx context.Context, outputs []Artifact) (string, error) {
	if s.Objects == nil {
		return "", errors.New("object storage is not configured")
	}
	for _, a := range outputs {
		size, exists, err := s.Objects.Size(ctx, a.Key)
		if err != nil {
			return "", err
		}
		if !exists {
			return "Output " + a.Name + " is missing.", nil
		}
		if size != a.Bytes {
			return "Output " + a.Name + " has the wrong size.", nil
		}
		sum, err := s.hash(ctx, a.Key)
		if err != nil {
			return "", err
		}
		if sum != a.SHA256 {
			return "Output " + a.Name + " has the wrong SHA-256.", nil
		}
	}
	return "", nil
}

func (s *Service) hash(ctx context.Context, key string) (string, error) {
	rc, err := s.Objects.Open(ctx, key)
	if err != nil {
		return "", err
	}
	defer func() { _ = rc.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, rc); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ReconcileArgs is the periodic sweep for lost callbacks and lost queue entries.
type ReconcileArgs struct{}

// Kind implements river.JobArgs.
func (ReconcileArgs) Kind() string { return "platform.job_reconcile" }

// InsertOpts implements river.JobArgsWithInsertOpts.
func (ReconcileArgs) InsertOpts() river.InsertOpts {
	return river.InsertOpts{MaxAttempts: 1, UniqueOpts: river.UniqueOpts{ByPeriod: reconcileEvery}}
}

const (
	reconcileEvery = time.Minute
	reconcileBatch = 100
)

// ReconcileWorker runs Reconcile.
type ReconcileWorker struct {
	river.WorkerDefaults[ReconcileArgs]
	Svc *Service
}

// Work implements river.Worker.
func (w *ReconcileWorker) Work(ctx context.Context, _ *river.Job[ReconcileArgs]) error {
	return w.Svc.Reconcile(ctx, reconcileEvery)
}

// Reconcile looks at active jobs that have been quiet for at least idle. A queued job gets its dispatch
// back, a job with a reported inventory gets its verification back (River drops duplicates), and a
// running job is compared with its workflow.
func (s *Service) Reconcile(ctx context.Context, idle time.Duration) error {
	q := jobsdb.New(s.Pool)
	rows, err := q.StaleActiveJobs(ctx, jobsdb.StaleActiveJobsParams{UpdatedAt: time.Now().Add(-idle), Limit: reconcileBatch})
	if err != nil {
		return fmt.Errorf("list active jobs: %w", err)
	}
	var errs []error
	for _, job := range rows {
		if err := s.reconcile(ctx, job); err != nil {
			errs = append(errs, fmt.Errorf("job %s: %w", job.ID, err))
		}
		if err := q.TouchJob(ctx, job.ID); err != nil { // so the next sweep reaches the others
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

func (s *Service) reconcile(ctx context.Context, job Job) error {
	switch {
	case job.State == StateQueued:
		_, err := s.River.Insert(ctx, DispatchArgs{JobID: job.ID, Attempt: job.Attempt}, nil)
		return err
	case job.Result != nil:
		_, err := s.River.Insert(ctx, VerifyArgs{JobID: job.ID, Attempt: job.Attempt}, nil)
		return err
	case s.Argo == nil || job.WorkflowName == nil:
		return nil
	}
	wf, err := s.Argo.Get(ctx, *job.WorkflowName)
	report := Report{Attempt: job.Attempt}
	switch {
	case errors.Is(err, ErrWorkflowNotFound):
		report.Message = "The workflow no longer exists and never reported a result."
	case err != nil:
		return err
	case wf.Labels[LabelJobID] != job.ID.String():
		report.Message = "The workflow does not belong to this job."
	case wf.Phase == "Failed" || wf.Phase == "Error":
		report.Message = wf.Message
	case wf.Phase == "Succeeded":
		report.Succeeded = true
		if res := wf.Outputs[ResultOutput]; res != "" {
			report.Result = json.RawMessage(res)
			if !json.Valid(report.Result) {
				report.Succeeded, report.Message, report.Result = false, "The workflow's result is not valid JSON.", nil
			}
		}
		if inv := wf.Outputs[InventoryOutput]; inv != "" {
			if err := json.Unmarshal([]byte(inv), &report.Outputs); err != nil {
				report.Succeeded, report.Message = false, "The workflow's output inventory is not valid JSON."
			}
		}
	default:
		return nil // still going
	}
	_, err = s.Complete(ctx, job.ID, report)
	if errors.Is(err, ErrStaleAttempt) {
		return nil
	}
	return err
}
