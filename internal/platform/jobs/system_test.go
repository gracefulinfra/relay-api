package jobs_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/gracefulinfra/relay-api/internal/platform/db"
	"github.com/gracefulinfra/relay-api/internal/platform/jobs"
	"github.com/gracefulinfra/relay-api/internal/platform/jobs/jobsdb"
	"github.com/gracefulinfra/relay-api/internal/platform/jobs/jobstest"
	"github.com/gracefulinfra/relay-api/internal/platform/testdb"
)

type objects map[string]string

func (o objects) Size(_ context.Context, key string) (int64, bool, error) {
	v, ok := o[key]
	return int64(len(v)), ok, nil
}

func (o objects) Open(_ context.Context, key string) (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader(o[key])), nil
}

type system struct {
	t       *testing.T
	svc     *jobs.Service
	argo    *jobstest.Argo
	objects objects
	// registered counts OnSucceeded calls.
	registered int
}

func newSystem(t *testing.T) *system {
	t.Helper()
	pool := testdb.New(t)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	client, err := jobs.NewInsertClient(pool, log)
	if err != nil {
		t.Fatal(err)
	}
	s := &system{t: t, argo: jobstest.NewArgo(), objects: objects{}}
	count := func(context.Context, db.Queryer, jobs.Job, []jobs.Artifact) error { s.registered++; return nil }
	s.svc = &jobs.Service{
		Pool: pool, River: client, Log: log, Metrics: jobs.NewMetrics(prometheus.NewRegistry()),
		Kinds: map[string]jobs.Kind{
			"probe":        {Name: "probe", Template: "relay-probe"},
			"encode_audio": {Name: "encode_audio", Template: "relay-encode-audio", OnSucceeded: count},
		},
		Argo: s.argo, Objects: s.objects, CallbackURL: "http://relay-api:8081",
		Signer: jobs.Signer{Secret: []byte(strings.Repeat("s", 32)), TTL: time.Hour},
	}
	return s
}

func (s *system) request(kind string, spec jobs.Spec) jobs.Request {
	return jobs.Request{Kind: kind, ShowID: uuid.New(), SubjectType: "asset", SubjectID: uuid.New(), InputHash: "h1", Spec: spec}
}

func (s *system) enqueue(r jobs.Request) jobs.Job {
	s.t.Helper()
	var job jobs.Job
	err := pgx.BeginFunc(s.t.Context(), s.svc.Pool, func(tx pgx.Tx) (err error) {
		job, err = s.svc.Enqueue(s.t.Context(), tx, r)
		return err
	})
	if err != nil {
		s.t.Fatal(err)
	}
	return job
}

func (s *system) job(id uuid.UUID) jobs.Job {
	s.t.Helper()
	j, err := jobsdb.New(s.svc.Pool).GetJob(s.t.Context(), id)
	if err != nil {
		s.t.Fatal(err)
	}
	return j
}

// dispatch runs the dispatcher once, as River's try number riverAttempt.
func (s *system) dispatch(j jobs.Job, riverAttempt int) error {
	w := &jobs.DispatchWorker{Svc: s.svc}
	return w.Work(s.t.Context(), &river.Job[jobs.DispatchArgs]{
		JobRow: &rivertype.JobRow{Attempt: riverAttempt, MaxAttempts: 5},
		Args:   jobs.DispatchArgs{JobID: j.ID, Attempt: j.Attempt},
	})
}

func (s *system) verify(j jobs.Job) {
	s.t.Helper()
	w := &jobs.VerifyWorker{Svc: s.svc}
	if err := w.Work(s.t.Context(), &river.Job[jobs.VerifyArgs]{
		JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 5},
		Args:   jobs.VerifyArgs{JobID: j.ID, Attempt: j.Attempt},
	}); err != nil {
		s.t.Fatal(err)
	}
}

// callback posts what the workflow of the given attempt would, signed with the key it was handed.
func (s *system) callback(name, status string, outputs []jobs.Artifact) *httptest.ResponseRecorder {
	s.t.Helper()
	w, ok := s.argo.Workflow(name)
	if !ok {
		s.t.Fatalf("no workflow %s", name)
	}
	attempt, _ := strconv.Atoi(w.Parameters["attempt"])
	body, _ := json.Marshal(map[string]any{"attempt": attempt, "status": status, "outputs": outputs})
	return s.post(w.Parameters["job_id"], body, w.Parameters["callback_expires"], jobs.Sign(w.Parameters["callback_key"], body))
}

func (s *system) post(jobID string, body []byte, expires, signature string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	mux.Handle(jobs.CallbackPath, s.svc.Callback())
	req := httptest.NewRequestWithContext(s.t.Context(), http.MethodPost, "/internal/jobs/"+jobID+"/complete", bytes.NewReader(body))
	req.Header.Set(jobs.HeaderExpires, expires)
	req.Header.Set(jobs.HeaderSignature, signature)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// submitted enqueues and dispatches a job and returns it with its workflow name.
func (s *system) submitted(kind string, spec jobs.Spec) (jobs.Job, string) {
	s.t.Helper()
	j := s.enqueue(s.request(kind, spec))
	if err := s.dispatch(j, 1); err != nil {
		s.t.Fatal(err)
	}
	return s.job(j.ID), jobs.WorkflowName(j.ID, j.Attempt)
}

func (s *system) retry(j jobs.Job) jobs.Job {
	s.t.Helper()
	if _, err := jobsdb.New(s.svc.Pool).RetryJob(s.t.Context(), j.ID); err != nil {
		s.t.Fatal(err)
	}
	return s.job(j.ID)
}

func wantState(t *testing.T, j jobs.Job, state string) {
	t.Helper()
	if j.State != state {
		t.Fatalf("job state = %s (%s), want %s", j.State, deref(j.LastError), state)
	}
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func TestOneActiveJobPerInput(t *testing.T) {
	s := newSystem(t)
	r := s.request("probe", jobs.Spec{})
	a, b := s.enqueue(r), s.enqueue(r)
	if a.ID != b.ID {
		t.Fatalf("second enqueue made another job: %s, %s", a.ID, b.ID)
	}
	var n int
	if err := s.svc.Pool.QueryRow(t.Context(), "SELECT count(*) FROM river.river_job WHERE kind = 'platform.job_dispatch'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("river dispatch rows = %d, %v", n, err)
	}
	r.InputHash = "h2"
	if c := s.enqueue(r); c.ID == a.ID {
		t.Fatal("a different input must be a different job")
	}
}

func TestDispatchSubmitsFromTheTemplate(t *testing.T) {
	s := newSystem(t)
	j, name := s.submitted("probe", jobs.Spec{Parameters: map[string]string{"input_key": "masters/x", "job_id": "spoofed"}})
	wantState(t, j, jobs.StateRunning)
	w, ok := s.argo.Workflow(name)
	if !ok || w.Template != "relay-probe" || deref(j.WorkflowName) != name {
		t.Fatalf("workflow = %+v", w)
	}
	if w.Labels[jobs.LabelJobID] != j.ID.String() || w.Parameters["input_key"] != "masters/x" || w.Parameters["job_id"] != j.ID.String() {
		t.Fatalf("labels %v params %v", w.Labels, w.Parameters)
	}
}

// A worker killed at any point of a dispatch must not leave two workflows.
func TestInterruptedDispatchNeverDuplicates(t *testing.T) {
	t.Run("killed after the submission, before the row update", func(t *testing.T) {
		s := newSystem(t)
		j := s.enqueue(s.request("probe", jobs.Spec{}))
		s.argo.LoseResponse = errors.New("connection reset")
		if err := s.dispatch(j, 1); err == nil {
			t.Fatal("want a retryable error")
		}
		wantState(t, s.job(j.ID), jobs.StateQueued)
		s.argo.LoseResponse = nil
		if err := s.dispatch(j, 2); err != nil {
			t.Fatal(err)
		}
		wantState(t, s.job(j.ID), jobs.StateRunning)
		if n := s.argo.Created(); n != 1 {
			t.Fatalf("workflows created = %d", n)
		}
	})
	t.Run("killed before the submission", func(t *testing.T) {
		s := newSystem(t)
		j := s.enqueue(s.request("probe", jobs.Spec{}))
		s.argo.SubmitErr = errors.New("api server unavailable")
		if err := s.dispatch(j, 1); err == nil {
			t.Fatal("want a retryable error")
		}
		s.argo.SubmitErr = nil
		if err := s.dispatch(j, 2); err != nil {
			t.Fatal(err)
		}
		if err := s.dispatch(j, 3); err != nil { // a redelivery of finished work
			t.Fatal(err)
		}
		if n := s.argo.Created(); n != 1 {
			t.Fatalf("workflows created = %d", n)
		}
	})
}

func TestUnsubmittableJobFailsVisibly(t *testing.T) {
	s := newSystem(t)
	j := s.enqueue(s.request("probe", jobs.Spec{}))
	s.argo.SubmitErr = jobs.ErrWorkflowRejected
	if err := s.dispatch(j, 1); err == nil {
		t.Fatal("want the error")
	}
	wantState(t, s.job(j.ID), jobs.StateFailed)

	k := s.enqueue(s.request("probe", jobs.Spec{}))
	s.argo.SubmitErr = errors.New("still down")
	if err := s.dispatch(k, 4); err == nil {
		t.Fatal("want the error")
	}
	wantState(t, s.job(k.ID), jobs.StateQueued)
	if err := s.dispatch(k, 5); err == nil {
		t.Fatal("want the error")
	}
	wantState(t, s.job(k.ID), jobs.StateFailed)
}

func TestCallbackIsAppliedOnceAndAuthenticated(t *testing.T) {
	s := newSystem(t)
	j, name := s.submitted("probe", jobs.Spec{})
	w, _ := s.argo.Workflow(name)

	body := []byte(`{"attempt":1,"status":"succeeded"}`)
	sig := jobs.Sign(w.Parameters["callback_key"], body)
	expires := w.Parameters["callback_expires"]
	past := strconv.FormatInt(time.Now().Add(-time.Minute).Unix(), 10)
	expiredAt, _ := strconv.ParseInt(past, 10, 64)
	other, otherName := s.submitted("probe", jobs.Spec{})
	otherW, _ := s.argo.Workflow(otherName)
	for name, rec := range map[string]*httptest.ResponseRecorder{
		"unsigned":          s.post(j.ID.String(), body, expires, ""),
		"changed body":      s.post(j.ID.String(), []byte(`{"attempt":1,"status":"failed"}`), expires, sig),
		"another job's key": s.post(j.ID.String(), body, otherW.Parameters["callback_expires"], jobs.Sign(otherW.Parameters["callback_key"], body)),
		"stretched expiry":  s.post(j.ID.String(), body, expires+"0", sig),
		"expired":           s.post(j.ID.String(), body, past, jobs.Sign(s.svc.Signer.AttemptKey(j.ID, 1, expiredAt), body)),
	} {
		if rec.Code != http.StatusUnauthorized {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	wantState(t, s.job(j.ID), jobs.StateRunning)
	wantState(t, s.job(other.ID), jobs.StateRunning)

	first := s.callback(name, "succeeded", nil)
	if first.Code != http.StatusOK || !strings.Contains(first.Body.String(), `"applied":true`) {
		t.Fatalf("first: %d %s", first.Code, first.Body)
	}
	done := s.job(j.ID)
	wantState(t, done, jobs.StateSucceeded)
	for _, status := range []string{"succeeded", "failed"} {
		again := s.callback(name, status, nil)
		if again.Code != http.StatusOK || !strings.Contains(again.Body.String(), `"applied":false`) {
			t.Fatalf("duplicate %s: %d %s", status, again.Code, again.Body)
		}
	}
	if after := s.job(j.ID); after.State != jobs.StateSucceeded || !after.FinishedAt.Equal(*done.FinishedAt) {
		t.Fatalf("a duplicate changed the job: %+v", after)
	}
	if n := testutil.CollectAndCount(s.svc.Metrics.Duration); n != 1 {
		t.Fatalf("duration series = %d", n)
	}
}

func TestRetryIgnoresTheOldAttempt(t *testing.T) {
	s := newSystem(t)
	j, first := s.submitted("probe", jobs.Spec{})
	if rec := s.callback(first, "failed", nil); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	wantState(t, s.job(j.ID), jobs.StateFailed)

	j2 := s.retry(j)
	if j2.ID != j.ID || j2.Attempt != 2 || j2.State != jobs.StateQueued {
		t.Fatalf("retry = %+v", j2)
	}
	if rec := s.callback(first, "succeeded", nil); rec.Code != http.StatusConflict {
		t.Fatalf("stale callback: %d %s", rec.Code, rec.Body)
	}
	if err := s.dispatch(j, 1); err != nil { // a late redelivery of attempt 1
		t.Fatal(err)
	}
	wantState(t, s.job(j.ID), jobs.StateQueued)
	if err := s.dispatch(j2, 1); err != nil {
		t.Fatal(err)
	}
	second := jobs.WorkflowName(j.ID, 2)
	if rec := s.callback(first, "failed", nil); rec.Code != http.StatusConflict {
		t.Fatalf("stale callback: %d %s", rec.Code, rec.Body)
	}
	if rec := s.callback(second, "succeeded", nil); rec.Code != http.StatusOK {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	wantState(t, s.job(j.ID), jobs.StateSucceeded)
}

func TestOutputsAreVerifiedBeforeRegistration(t *testing.T) {
	spec := jobs.Spec{Outputs: []jobs.Output{{Name: "mp3", Key: "renditions/a.mp3"}}}
	sum := sha256.Sum256([]byte("audio"))
	good := jobs.Artifact{Name: "mp3", Key: "renditions/a.mp3", SHA256: hex.EncodeToString(sum[:]), Bytes: 5}

	t.Run("matching bytes", func(t *testing.T) {
		s := newSystem(t)
		s.objects[good.Key] = "audio"
		j, name := s.submitted("encode_audio", spec)
		for range 2 {
			if rec := s.callback(name, "succeeded", []jobs.Artifact{good}); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
		}
		wantState(t, s.job(j.ID), jobs.StateRunning)
		if s.registered != 0 {
			t.Fatal("registered before verification")
		}
		s.verify(j)
		s.verify(j)
		wantState(t, s.job(j.ID), jobs.StateSucceeded)
		if s.registered != 1 {
			t.Fatalf("registered %d times", s.registered)
		}
	})
	for name, tc := range map[string]struct {
		stored string
		report jobs.Artifact
	}{
		"different bytes": {"AUDIO", good},
		"missing object":  {"", good},
		"unexpected key":  {"audio", jobs.Artifact{Name: "mp3", Key: "masters/stolen", SHA256: good.SHA256, Bytes: 5}},
	} {
		t.Run(name, func(t *testing.T) {
			s := newSystem(t)
			if tc.stored != "" {
				s.objects[good.Key] = tc.stored
			}
			j, wf := s.submitted("encode_audio", spec)
			if rec := s.callback(wf, "succeeded", []jobs.Artifact{tc.report}); rec.Code != http.StatusOK {
				t.Fatalf("%d %s", rec.Code, rec.Body)
			}
			s.verify(j)
			wantState(t, s.job(j.ID), jobs.StateFailed)
			if s.registered != 0 {
				t.Fatal("registered a bad output")
			}
		})
	}
}

func TestReconcilerCoversLostCallbacks(t *testing.T) {
	s := newSystem(t)
	succeeded, a := s.submitted("probe", jobs.Spec{})
	failed, b := s.submitted("probe", jobs.Spec{})
	gone, c := s.submitted("probe", jobs.Spec{})
	running, _ := s.submitted("probe", jobs.Spec{})
	out := jobs.Output{Name: "mp3", Key: "renditions/b.mp3"}
	encoded, d := s.submitted("encode_audio", jobs.Spec{Outputs: []jobs.Output{out}})
	s.objects[out.Key] = "audio"
	sum := sha256.Sum256([]byte("audio"))
	inventory, _ := json.Marshal([]jobs.Artifact{{Name: out.Name, Key: out.Key, SHA256: hex.EncodeToString(sum[:]), Bytes: 5}})

	s.argo.Finish(a, "Succeeded", "", nil)
	s.argo.Finish(b, "Failed", "step probe exited 1", nil)
	s.argo.Delete(c)
	s.argo.Finish(d, "Succeeded", "", map[string]string{jobs.InventoryOutput: string(inventory)})
	for range 2 {
		if err := s.svc.Reconcile(t.Context(), -time.Second); err != nil {
			t.Fatal(err)
		}
	}
	s.verify(encoded)
	wantState(t, s.job(succeeded.ID), jobs.StateSucceeded)
	wantState(t, s.job(failed.ID), jobs.StateFailed)
	wantState(t, s.job(gone.ID), jobs.StateFailed)
	wantState(t, s.job(running.ID), jobs.StateRunning)
	wantState(t, s.job(encoded.ID), jobs.StateSucceeded)
	if got := deref(s.job(failed.ID).LastError); got != "step probe exited 1" {
		t.Fatalf("last error = %q", got)
	}
}

// With a real River client working the queue, an enqueued job reaches Argo exactly once.
func TestRiverRunsTheDispatcher(t *testing.T) {
	s := newSystem(t)
	client, err := jobs.NewClient(s.svc.Pool, jobs.Options{Logger: s.svc.Log, Registerer: prometheus.NewRegistry(), MaxWorkers: 2, Jobs: s.svc})
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(t.Context()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Stop(context.Background()) })
	j := s.enqueue(s.request("probe", jobs.Spec{}))
	deadline := time.Now().Add(20 * time.Second)
	for s.job(j.ID).State == jobs.StateQueued && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	wantState(t, s.job(j.ID), jobs.StateRunning)
	if n := s.argo.Created(); n != 1 {
		t.Fatalf("workflows created = %d", n)
	}
}

func TestKubeArgo(t *testing.T) {
	var posted map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const base = "/apis/argoproj.io/v1alpha1/namespaces/relay-media/workflows"
		switch {
		case r.Method == http.MethodPost && r.URL.Path == base:
			_ = json.NewDecoder(r.Body).Decode(&posted)
			name := posted["metadata"].(map[string]any)["name"]
			switch name {
			case "dup":
				w.WriteHeader(http.StatusConflict)
			case "bad":
				w.WriteHeader(http.StatusUnprocessableEntity)
				_, _ = w.Write([]byte(`{"message":"denied by policy"}`))
			case "forbidden":
				w.WriteHeader(http.StatusForbidden)
			default:
				w.WriteHeader(http.StatusCreated)
			}
		case r.URL.Path == base+"/done":
			_, _ = w.Write([]byte(`{"metadata":{"labels":{"relay.job-id":"j"}},"status":{"phase":"Succeeded","outputs":{"parameters":[{"name":"inventory","value":"[]"}]}}}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()
	k, err := jobs.NewKubeArgo(srv.URL, "relay-media", "", "")
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	if err := k.Submit(ctx, jobs.Workflow{Name: "ok", Template: "relay-probe", Parameters: map[string]string{"b": "2", "a": "1"}}); err != nil {
		t.Fatal(err)
	}
	spec, _ := json.Marshal(posted["spec"])
	if want := `{"arguments":{"parameters":[{"name":"a","value":"1"},{"name":"b","value":"2"}]},"workflowTemplateRef":{"name":"relay-probe"}}`; string(spec) != want {
		t.Fatalf("spec = %s", spec) // nothing but a template reference and arguments
	}
	if err := k.Submit(ctx, jobs.Workflow{Name: "dup"}); !errors.Is(err, jobs.ErrWorkflowExists) {
		t.Fatalf("dup: %v", err)
	}
	if err := k.Submit(ctx, jobs.Workflow{Name: "bad"}); !errors.Is(err, jobs.ErrWorkflowRejected) || !strings.Contains(err.Error(), "denied by policy") {
		t.Fatalf("bad: %v", err)
	}
	if err := k.Submit(ctx, jobs.Workflow{Name: "forbidden"}); err == nil || errors.Is(err, jobs.ErrWorkflowRejected) {
		t.Fatalf("forbidden should be retried: %v", err)
	}
	got, err := k.Get(ctx, "done")
	if err != nil || got.Phase != "Succeeded" || got.Outputs["inventory"] != "[]" || got.Labels["relay.job-id"] != "j" {
		t.Fatalf("get: %+v %v", got, err)
	}
	if _, err := k.Get(ctx, "none"); !errors.Is(err, jobs.ErrWorkflowNotFound) {
		t.Fatalf("get missing: %v", err)
	}
}
