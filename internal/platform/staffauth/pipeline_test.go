package staffauth_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/riverqueue/river"
	"github.com/riverqueue/river/rivertype"

	"github.com/gracefulinfra/relay-api/internal/platform/jobs"
	"github.com/gracefulinfra/relay-api/internal/platform/jobs/jobstest"
)

// pipeline drives the job system by hand: the dispatcher against a fake Argo, and the verifier against the
// directory object store.
func (e *env) pipelineWorkers() *jobstest.Argo {
	argo := jobstest.NewArgo()
	e.jobs.Argo, e.jobs.Objects, e.jobs.CallbackURL = argo, e.store, "http://relay-api:8081"
	e.jobs.Signer = jobs.Signer{Secret: []byte(strings.Repeat("s", 32)), TTL: time.Hour}
	return argo
}

func (e *env) dispatchJob(id string, attempt int32) {
	e.t.Helper()
	if err := (&jobs.DispatchWorker{Svc: e.jobs}).Work(e.t.Context(), &river.Job[jobs.DispatchArgs]{
		JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 5}, Args: jobs.DispatchArgs{JobID: uuid.MustParse(id), Attempt: attempt},
	}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) report(id string, r jobs.Report) {
	e.t.Helper()
	if _, err := e.jobs.Complete(e.t.Context(), uuid.MustParse(id), r); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) assets(bearer, episode, query string) []map[string]any {
	e.t.Helper()
	body := e.must(e.send(bearer, "GET", "/episodes/"+episode+"/assets"+query, "", nil), 200).json(e.t)
	var out []map[string]any
	for _, v := range body["items"].([]any) {
		out = append(out, v.(map[string]any))
	}
	return out
}

func (e *env) uploadMaster(bearer, episode string, seed byte) upload {
	e.t.Helper()
	data := mp3(2_000, seed)
	up := e.newUpload(bearer, episode, data)
	e.must0(e.patch(bearer, up.url, data, 0, len(data)), 204)
	e.finalizeAll()
	e.relayOutbox()
	return up
}

const probeOK = `{"format":"mp3","codec":"mp3","durationMs":61000,"sampleRateHz":44100,"channels":2,"bitrateKbps":192}`

func TestProbedMasterGetsRenditions(t *testing.T) {
	e := newEnv(t)
	argo := e.pipelineWorkers()
	admin := e.admin("root")
	show := e.show(admin, "show-a")
	ep := e.episodeIn(admin, show)

	got := e.must(e.send(admin, "GET", "/shows/"+show, "", nil), 200)
	if j := got.json(t); j["loudnessNormalization"] != false || j["aacRendition"] != false {
		t.Fatalf("audio settings must default off: %v", j)
	}
	e.must(e.send(admin, "PATCH", "/shows/"+show, `{"loudnessNormalization":true,"aacRendition":true}`,
		map[string]string{"If-Match": got.etag, "Content-Type": "application/merge-patch+json"}), 200)

	master := e.uploadMaster(admin, ep, 1)
	probe := e.jobItems(admin, "?kind=probe")[0]["id"].(string)
	e.dispatchJob(probe, 1)
	e.report(probe, jobs.Report{Attempt: 1, Succeeded: true, Result: json.RawMessage(probeOK)})

	m := e.asset(admin, master.assetID).json(t)
	if m["processingState"] != "ready" || m["format"] != "mp3" || m["durationMs"] != float64(61000) || m["bitrateKbps"] != float64(192) {
		t.Fatalf("master = %v", m)
	}
	planned := e.assets(admin, ep, "?role=rendition")
	if len(planned) != 3 {
		t.Fatalf("renditions = %v", planned)
	}
	for _, a := range planned {
		if a["processingState"] != "queued" || a["sourceAssetId"] != master.assetID || a["bytes"] != nil || a["version"] != float64(1) {
			t.Fatalf("planned rendition = %v", a)
		}
	}

	encode := e.jobItems(admin, "?kind=encode_audio")[0]["id"].(string)
	e.dispatchJob(encode, 1)
	wf, ok := argo.Workflow(jobs.WorkflowName(uuid.MustParse(encode), 1))
	if !ok || wf.Template != "audio-process" || wf.Parameters["normalize"] != "true" || wf.Parameters["input_key"] == "" {
		t.Fatalf("workflow = %+v", wf)
	}
	if st := e.assets(admin, ep, "?role=rendition")[0]["processingState"]; st != "processing" {
		t.Fatalf("submitted renditions are %v", st)
	}

	// The worker writes the files and reports them.
	var outputs []jobs.Output
	if err := json.Unmarshal([]byte(wf.Parameters["outputs"]), &outputs); err != nil || len(outputs) != 3 {
		t.Fatalf("outputs = %s", wf.Parameters["outputs"])
	}
	var inventory []jobs.Artifact
	files := map[string]any{}
	for _, o := range outputs {
		if !strings.HasPrefix(o.Key, "renditions/"+show+"/"+ep+"/"+master.assetID+"/v1/") {
			t.Fatalf("key %q", o.Key)
		}
		data := []byte("rendition " + o.Name)
		path := filepath.Join(e.store.Root, filepath.FromSlash(o.Key))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(data)
		inventory = append(inventory, jobs.Artifact{Name: o.Name, Key: o.Key, SHA256: hex.EncodeToString(sum[:]), Bytes: int64(len(data))})
		files[o.Name] = map[string]any{"durationMs": 61000, "bitrateKbps": 128}
	}
	result, _ := json.Marshal(map[string]any{"files": files})
	e.report(encode, jobs.Report{Attempt: 1, Succeeded: true, Outputs: inventory, Result: result})
	if err := (&jobs.VerifyWorker{Svc: e.jobs}).Work(t.Context(), &river.Job[jobs.VerifyArgs]{
		JobRow: &rivertype.JobRow{Attempt: 1, MaxAttempts: 5}, Args: jobs.VerifyArgs{JobID: uuid.MustParse(encode), Attempt: 1},
	}); err != nil {
		t.Fatal(err)
	}
	ready := e.assets(admin, ep, "?role=rendition&processingState=ready")
	if len(ready) != 3 {
		t.Fatalf("ready renditions = %v, job %v", ready, e.jobItems(admin, "?kind=encode_audio"))
	}
	for _, a := range ready {
		if a["sha256"] == nil || a["bytes"] == nil || a["durationMs"] != float64(61000) {
			t.Fatalf("rendition = %v", a)
		}
	}

	// A new master version gives new rendition versions in the same lineages, at new keys.
	data := mp3(2_000, 2)
	r := e.must(e.startUpload(admin, ep, data, `,"lineageId":"`+m["lineageId"].(string)+`"`), 201)
	e.must0(e.patch(admin, r.str(t, "uploadUrl"), data, 0, len(data)), 204)
	e.finalizeAll()
	e.relayOutbox()
	second := e.jobItems(admin, "?kind=probe&subjectId="+r.str(t, "assetId"))[0]["id"].(string)
	e.report(second, jobs.Report{Attempt: 1, Succeeded: true, Result: json.RawMessage(probeOK)})
	lineages := map[any][]any{}
	for _, a := range e.assets(admin, ep, "?role=rendition") {
		lineages[a["lineageId"]] = append(lineages[a["lineageId"]], a["version"])
	}
	if len(lineages) != 3 {
		t.Fatalf("lineages = %v", lineages)
	}
	for _, versions := range lineages {
		if len(versions) != 2 {
			t.Fatalf("lineages = %v", lineages)
		}
	}
}

func TestInvalidMasterIsRejected(t *testing.T) {
	e := newEnv(t)
	e.pipelineWorkers()
	admin := e.admin("root")
	ep := e.episodeIn(admin, e.show(admin, "show-a"))
	master := e.uploadMaster(admin, ep, 3)
	probe := e.jobItems(admin, "?kind=probe")[0]["id"].(string)
	const reason = "invalid media: the file cannot be read as audio"
	e.report(probe, jobs.Report{Attempt: 1, Message: reason, InvalidMedia: true})

	for _, got := range []map[string]any{e.asset(admin, master.assetID).json(t), e.jobItems(admin, "?kind=probe")[0]} {
		p, ok := got["problem"].(map[string]any)
		if !ok || p["detail"] != reason || p["status"] != float64(422) || !strings.HasSuffix(p["type"].(string), "invalid-media") {
			t.Fatalf("problem = %v", got)
		}
	}
	if st := e.asset(admin, master.assetID).str(t, "processingState"); st != "rejected" {
		t.Fatalf("master is %q", st)
	}
	e.must(e.send(admin, "POST", "/jobs/"+probe+"/retry", "", nil), 409)
	if got := e.assets(admin, ep, "?role=rendition"); len(got) != 0 {
		t.Fatalf("renditions of a rejected master: %v", got)
	}
}

func TestFailedEncodeCanBeRetried(t *testing.T) {
	e := newEnv(t)
	e.pipelineWorkers()
	admin := e.admin("root")
	ep := e.episodeIn(admin, e.show(admin, "show-a"))
	e.uploadMaster(admin, ep, 4)
	probe := e.jobItems(admin, "?kind=probe")[0]["id"].(string)

	// A probe that reports nothing usable fails the job and leaves the master to be retried.
	e.report(probe, jobs.Report{Attempt: 1, Succeeded: true})
	if st := e.jobItems(admin, "?kind=probe")[0]["state"]; st != "failed" {
		t.Fatalf("probe is %v", st)
	}
	e.must(e.send(admin, "POST", "/jobs/"+probe+"/retry", "", nil), 202)
	e.report(probe, jobs.Report{Attempt: 2, Succeeded: true, Result: json.RawMessage(probeOK)})

	encode := e.jobItems(admin, "?kind=encode_audio")[0]["id"].(string)
	e.report(encode, jobs.Report{Attempt: 1, Message: "encode exited 1"})
	failed := e.assets(admin, ep, "?role=rendition&processingState=failed")
	if len(failed) != 2 || failed[0]["problem"] == nil { // MP3 and waveform; AAC is off
		t.Fatalf("failed renditions = %v", failed)
	}
	e.must(e.send(admin, "POST", "/jobs/"+encode+"/retry", "", nil), 202)
	if got := e.assets(admin, ep, "?role=rendition&processingState=queued"); len(got) != 2 || got[0]["problem"] != nil {
		t.Fatalf("retried renditions = %v", got)
	}
}
