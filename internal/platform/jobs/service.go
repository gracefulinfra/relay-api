package jobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/riverqueue/river"

	"github.com/gracefulinfra/relay-api/internal/platform/jobs/jobsdb"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
)

// Job states (contract JobState).
const (
	StateQueued    = "queued"
	StateRunning   = "running"
	StateSucceeded = "succeeded"
	StateFailed    = "failed"
	StateCancelled = "cancelled"
)

// Job is one row of platform.jobs.
type Job = jobsdb.PlatformJob

// Spec is what a job passes to its workflow, and the objects the workflow is allowed to produce. It is
// fixed when the job is created, so a retry runs with the same inputs and the same output keys.
type Spec struct {
	Parameters map[string]string `json:"parameters,omitempty"`
	Outputs    []Output          `json:"outputs,omitempty"`
}

// Output names one object the workflow must write.
type Output struct {
	Name string `json:"name"`
	Key  string `json:"key"`
}

// Artifact is an object the workflow says it wrote. It is trusted only after the bytes in storage match.
type Artifact struct {
	Name   string `json:"name"`
	Key    string `json:"key"`
	SHA256 string `json:"sha256"`
	Bytes  int64  `json:"bytes"`
}

// Kind describes one job kind. The module that owns the work provides it.
type Kind struct {
	// Name is a contract JobKind.
	Name string
	// Template is the WorkflowTemplate in the media namespace that runs it.
	Template string
	// The hooks run in the transaction that changes the job, so the module's records and the job never
	// disagree. All are optional.

	// OnStarted follows a successful submission.
	OnStarted func(ctx context.Context, tx pgx.Tx, job Job) error
	// OnSucceeded records the verified outputs and the workflow's result, exactly once. A *RejectError
	// fails the job instead; return it before writing anything.
	OnSucceeded func(ctx context.Context, s *Service, tx pgx.Tx, job Job, outputs []Artifact, result json.RawMessage) error
	// OnFailed follows the job's failure. problem is the job's problem document.
	OnFailed func(ctx context.Context, tx pgx.Tx, job Job, problem json.RawMessage) error
	// OnRetry runs when an operator retries the job; it may refuse with a problem.
	OnRetry func(ctx context.Context, tx pgx.Tx, job Job) error
}

// RejectError is an OnSucceeded refusing what the workflow reported.
type RejectError struct{ Reason string }

func (e *RejectError) Error() string { return e.Reason }

// SlugInvalidMedia is the problem type of a job whose input is not usable media. Running it again cannot help.
const SlugInvalidMedia = "invalid-media"

// ObjectReader reads outputs so their hashes can be checked.
type ObjectReader interface {
	Size(ctx context.Context, key string) (int64, bool, error)
	Open(ctx context.Context, key string) (io.ReadCloser, error)
}

// Grants answers which shows a staff user holds a grant on.
type Grants interface {
	GrantedShowIDs(ctx context.Context, userID uuid.UUID) ([]uuid.UUID, error)
}

// Service owns platform.jobs. relay-api uses it to list, retry and complete jobs; relay-worker also
// dispatches, reconciles and verifies them.
type Service struct {
	Pool *pgxpool.Pool
	// River inserts work in the same transaction as the job row. In relay-api it is insert-only.
	River   *river.Client[pgx.Tx]
	Log     *slog.Logger
	Metrics *Metrics
	Grants  Grants

	// Used by the worker.
	Kinds       map[string]Kind
	Argo        Argo
	Signer      Signer
	CallbackURL string
	Objects     ObjectReader
}

// Request asks for a job.
type Request struct {
	Kind        string
	ShowID      uuid.UUID
	SubjectType string
	SubjectID   uuid.UUID
	// InputHash identifies the input: one (subject, kind, input hash) has at most one active job.
	InputHash string
	Spec      Spec
	CreatedBy uuid.NullUUID
}

// Enqueue records a job and its River dispatch in tx. If an active job already covers the same subject,
// kind and input, that job is returned and nothing is added.
func (s *Service) Enqueue(ctx context.Context, tx pgx.Tx, r Request) (Job, error) {
	id, err := uuid.NewV7()
	if err != nil {
		return Job{}, fmt.Errorf("job id: %w", err)
	}
	spec, err := json.Marshal(r.Spec)
	if err != nil {
		return Job{}, fmt.Errorf("job spec: %w", err)
	}
	q := jobsdb.New(tx)
	job, err := q.InsertJob(ctx, jobsdb.InsertJobParams{ID: id, Kind: r.Kind, ShowID: r.ShowID, SubjectType: r.SubjectType,
		SubjectID: r.SubjectID, InputHash: r.InputHash, Spec: spec, CreatedBy: r.CreatedBy})
	if errors.Is(err, pgx.ErrNoRows) {
		return q.GetActiveJob(ctx, jobsdb.GetActiveJobParams{SubjectID: r.SubjectID, Kind: r.Kind, InputHash: r.InputHash})
	}
	if err != nil {
		return Job{}, fmt.Errorf("insert job: %w", err)
	}
	if _, err := s.River.InsertTx(ctx, tx, DispatchArgs{JobID: job.ID, Attempt: job.Attempt}, nil); err != nil {
		return Job{}, fmt.Errorf("enqueue dispatch: %w", err)
	}
	return job, nil
}

// Report is how an attempt ended, from its callback or from the reconciler.
type Report struct {
	Attempt   int32
	Succeeded bool
	Outputs   []Artifact
	Message   string
	// Result is a JSON object the workflow reports beside its files.
	Result json.RawMessage
	// InvalidMedia marks a failure caused by the input itself.
	InvalidMedia bool
}

// Errors Complete returns.
var (
	ErrNoJob = errors.New("no such job")
	// ErrStaleAttempt means the report is for an attempt that has since been retried.
	ErrStaleAttempt = errors.New("report is for an earlier attempt")
)

var sha256Hex = regexp.MustCompile(`^[0-9a-f]{64}$`)

// Complete applies an attempt's report. It reports applied=false, with no error, when the job already
// has a result or a final state: a duplicate observation changes nothing.
func (s *Service) Complete(ctx context.Context, id uuid.UUID, r Report) (applied bool, err error) {
	var finished *Job
	err = s.inTx(ctx, func(tx pgx.Tx) error {
		q := jobsdb.New(tx)
		job, err := q.GetJobForUpdate(ctx, id)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNoJob
		}
		if err != nil {
			return err
		}
		if r.Attempt != job.Attempt {
			return ErrStaleAttempt
		}
		if (job.State != StateQueued && job.State != StateRunning) || job.Result != nil {
			return nil
		}
		applied = true
		// The report may beat the dispatcher's row update, so the name comes from the job and attempt.
		n := WorkflowName(job.ID, job.Attempt)
		name := &n
		if !r.Succeeded {
			msg := r.Message
			if msg == "" {
				msg = "The workflow failed."
			}
			slug, title := "workflow-failed", "Processing failed"
			if r.InvalidMedia {
				slug, title = SlugInvalidMedia, "Invalid media"
			}
			finished, err = s.fail(ctx, tx, job, slug, title, msg, name)
			return err
		}
		spec, err := decodeSpec(job)
		if err != nil {
			return err
		}
		if reason := checkInventory(spec.Outputs, r.Outputs); reason != "" {
			finished, err = s.fail(ctx, tx, job, "output-inventory-mismatch", "Unexpected outputs", reason, name)
			return err
		}
		if len(spec.Outputs) == 0 {
			finished, err = s.succeed(ctx, tx, job, nil, r.Result, name)
			return err
		}
		raw, err := json.Marshal(r.Outputs)
		if err != nil {
			return err
		}
		if err := q.SetJobResult(ctx, jobsdb.SetJobResultParams{ID: job.ID, Result: raw, WorkflowName: name, Detail: r.Result}); err != nil {
			return err
		}
		_, err = s.River.InsertTx(ctx, tx, VerifyArgs{JobID: job.ID, Attempt: job.Attempt}, nil)
		return err
	})
	if err != nil {
		return false, err
	}
	s.observe(finished)
	return applied, nil
}

// checkInventory returns why the reported outputs are not exactly the expected ones, or "".
func checkInventory(want []Output, got []Artifact) string {
	if len(want) == 0 {
		if len(got) != 0 {
			return "The workflow reported outputs and the job has none."
		}
		return ""
	}
	keys := make(map[string]string, len(want))
	for _, o := range want {
		keys[o.Name] = o.Key
	}
	if len(got) != len(want) {
		return "The workflow reported " + strconv.Itoa(len(got)) + " outputs and " + strconv.Itoa(len(want)) + " were expected."
	}
	for _, a := range got {
		key, ok := keys[a.Name]
		if !ok || a.Key != key {
			return "The workflow reported an output name or key the job did not ask for."
		}
		delete(keys, a.Name)
		if !sha256Hex.MatchString(a.SHA256) || a.Bytes < 0 {
			return "An output has no valid SHA-256 and size."
		}
	}
	return ""
}

// succeed and fail move a locked, active job to its final state. Callers observe the returned job after
// their transaction commits.
func (s *Service) succeed(ctx context.Context, tx pgx.Tx, job Job, outputs []Artifact, result json.RawMessage, name *string) (*Job, error) {
	if k := s.Kinds[job.Kind]; k.OnSucceeded != nil {
		err := k.OnSucceeded(ctx, s, tx, job, outputs, result)
		var reject *RejectError
		if errors.As(err, &reject) {
			return s.fail(ctx, tx, job, "workflow-result-rejected", "Unusable result", reject.Reason, name)
		}
		if err != nil {
			return nil, fmt.Errorf("record outputs: %w", err)
		}
	}
	done, err := jobsdb.New(tx).FinishJob(ctx, jobsdb.FinishJobParams{ID: job.ID, State: StateSucceeded, WorkflowName: name})
	if err != nil {
		return nil, fmt.Errorf("finish job: %w", err)
	}
	return &done, nil
}

func (s *Service) fail(ctx context.Context, tx pgx.Tx, job Job, slug, title, detail string, name *string) (*Job, error) {
	detail = truncate(detail, 1000)
	status := http.StatusInternalServerError
	if slug == SlugInvalidMedia {
		status = http.StatusUnprocessableEntity // the file is at fault, not the platform
	}
	raw, err := json.Marshal(problem.New(status, slug, title, detail))
	if err != nil {
		return nil, err
	}
	done, err := jobsdb.New(tx).FinishJob(ctx, jobsdb.FinishJobParams{ID: job.ID, State: StateFailed, Problem: raw, LastError: &detail, WorkflowName: name})
	if err != nil {
		return nil, fmt.Errorf("finish job: %w", err)
	}
	if k := s.Kinds[job.Kind]; k.OnFailed != nil {
		if err := k.OnFailed(ctx, tx, done, raw); err != nil {
			return nil, fmt.Errorf("record failure: %w", err)
		}
	}
	return &done, nil
}

// failAttempt fails the job if attempt is still its active one.
func (s *Service) failAttempt(ctx context.Context, id uuid.UUID, attempt int32, slug, title, detail string) error {
	var finished *Job
	err := s.inTx(ctx, func(tx pgx.Tx) error {
		job, err := jobsdb.New(tx).GetJobForUpdate(ctx, id)
		if err != nil {
			return err
		}
		if job.Attempt != attempt || (job.State != StateQueued && job.State != StateRunning) {
			return nil
		}
		finished, err = s.fail(ctx, tx, job, slug, title, detail, nil)
		return err
	})
	if err != nil {
		return err
	}
	s.observe(finished)
	return nil
}

func (s *Service) observe(j *Job) {
	if j == nil {
		return
	}
	s.Log.Info("job finished", slog.String("job_id", j.ID.String()), slog.String("kind", j.Kind),
		slog.String("state", j.State), slog.Int("attempt", int(j.Attempt)))
	if s.Metrics == nil || j.FinishedAt == nil {
		return
	}
	from := j.CreatedAt
	if j.StartedAt != nil {
		from = *j.StartedAt
	}
	s.Metrics.Duration.WithLabelValues(j.Kind, j.State).Observe(max(j.FinishedAt.Sub(from), time.Duration(0)).Seconds())
}

func decodeSpec(job Job) (Spec, error) {
	var spec Spec
	if err := json.Unmarshal(job.Spec, &spec); err != nil {
		return Spec{}, fmt.Errorf("job %s spec: %w", job.ID, err)
	}
	return spec, nil
}

func (s *Service) inTx(ctx context.Context, fn func(pgx.Tx) error) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "")
}
