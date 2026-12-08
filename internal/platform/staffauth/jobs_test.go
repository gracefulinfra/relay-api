package staffauth_test

import (
	"log/slog"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/gracefulinfra/relay-api/internal/media"
	"github.com/gracefulinfra/relay-api/internal/platform/jobs"
)

// jobItems lists jobs as bearer and returns them.
func (e *env) jobItems(bearer, query string) []map[string]any {
	e.t.Helper()
	body := e.must(e.send(bearer, "GET", "/jobs"+query, "", nil), 200).json(e.t)
	var out []map[string]any
	for _, v := range body["items"].([]any) {
		out = append(out, v.(map[string]any))
	}
	return out
}

func (e *env) relayOutbox() int {
	e.t.Helper()
	o := &media.Outbox{Jobs: e.jobs, Interval: time.Second, Log: slog.New(slog.DiscardHandler)}
	n, err := o.RunOnce(e.t.Context())
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

// An uploaded asset becomes one probe job; a failed one is listed and can be retried by a producer of that
// show, and nobody else.
func TestUploadedAssetBecomesAProbeJob(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	showA, showB := e.show(admin, "show-a"), e.show(admin, "show-b")
	ep := e.episodeIn(admin, showA)
	viewer := e.persona(admin, "viewer", showA, "viewer")
	producer := e.persona(admin, "producer", showA, "producer")
	other := e.persona(admin, "other", showB, "show_editor")

	data := mp3(2_000, 7)
	up := e.newUpload(producer, ep, data)
	e.must0(e.patch(producer, up.url, data, 0, len(data)), 204)
	e.finalizeAll()

	if n := e.relayOutbox(); n != 1 {
		t.Fatalf("published %d events", n)
	}
	if n := e.relayOutbox(); n != 0 {
		t.Fatalf("an event was published twice (%d)", n)
	}
	if st := e.asset(producer, up.assetID).str(t, "processingState"); st != "probing" {
		t.Fatalf("asset is %q, want probing", st)
	}

	list := e.jobItems(viewer, "?subjectId="+up.assetID)
	if len(list) != 1 || list[0]["kind"] != "probe" || list[0]["state"] != "queued" || list[0]["attempt"] != float64(1) {
		t.Fatalf("jobs = %v", list)
	}
	id := list[0]["id"].(string)
	if got := e.jobItems(other, ""); len(got) != 0 {
		t.Fatalf("another show's editor sees %v", got)
	}
	if got := e.jobItems(other, "?showId="+showA); len(got) != 0 {
		t.Fatalf("the showId filter must not widen access: %v", got)
	}
	e.must(e.send(viewer, "GET", "/jobs/"+id, "", nil), 200)
	e.must(e.send(other, "GET", "/jobs/"+id, "", nil), 403)
	e.must(e.send("", "GET", "/jobs", "", nil), 401)
	e.must(e.send(admin, "GET", "/jobs/"+uuid.NewString(), "", nil), 404)

	e.must(e.send(producer, "POST", "/jobs/"+id+"/retry", "", nil), 409) // still queued
	if _, err := e.jobs.Complete(t.Context(), uuid.MustParse(id), jobs.Report{Attempt: 1, Message: "probe exited 1"}); err != nil {
		t.Fatal(err)
	}
	failed := e.jobItems(producer, "?state=failed")
	if len(failed) != 1 || failed[0]["id"] != id || failed[0]["problem"] == nil || failed[0]["finishedAt"] == nil {
		t.Fatalf("failed jobs = %v", failed)
	}
	e.must(e.send(viewer, "POST", "/jobs/"+id+"/retry", "", nil), 403)
	e.must(e.send(other, "POST", "/jobs/"+id+"/retry", "", nil), 403)
	retried := e.must(e.send(producer, "POST", "/jobs/"+id+"/retry", "", nil), 202).json(t)
	if retried["id"] != id || retried["state"] != "queued" || retried["attempt"] != float64(2) || retried["problem"] != nil {
		t.Fatalf("retried = %v", retried)
	}
	var dispatches, audits int
	if err := e.pool.QueryRow(t.Context(), `SELECT (SELECT count(*) FROM river.river_job WHERE kind='platform.job_dispatch'),
		(SELECT count(*) FROM platform.audit_events WHERE action='job.retry')`).Scan(&dispatches, &audits); err != nil {
		t.Fatal(err)
	}
	if dispatches != 2 || audits != 1 {
		t.Fatalf("dispatch rows = %d, audit rows = %d", dispatches, audits)
	}
}
