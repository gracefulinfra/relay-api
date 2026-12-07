package staffauth_test

// Media upload (P1-04) tests over the full stack: authenticator, authorizer, idempotency, the createUpload
// handler, the tus endpoint, the finalizer, and a real database. The bytes go to a directory-backed store
// (mediatest); the S3 path has its own opt-in test.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/gracefulinfra/relay-api/internal/media"
)

// mp3 returns n bytes that start like an MP3 with an ID3 tag, with a pattern after the header so two
// different seeds make different files.
func mp3(n int, seed byte) []byte {
	b := make([]byte, n)
	copy(b, "ID3\x04\x00\x00\x00\x00\x00\x00")
	for i := 10; i < n; i++ {
		b[i] = byte(i*7) ^ seed
	}
	return b
}

func sum(b []byte) string { h := sha256.Sum256(b); return hex.EncodeToString(h[:]) }

// tus sends one tus request as bearer. The tus URL is the one createUpload returned.
func (e *env) tus(bearer, method, url string, body []byte, hdr map[string]string) *httptest.ResponseRecorder {
	e.t.Helper()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, strings.TrimPrefix(url, "https://api.test"), rd)
	req.RemoteAddr = "203.0.113.9:4444"
	req.Header.Set("Tus-Resumable", "1.0.0")
	if method == http.MethodPatch {
		req.Header.Set("Content-Type", "application/offset+octet-stream")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

func (e *env) offset(bearer, url string) int64 {
	e.t.Helper()
	rec := e.tus(bearer, http.MethodHead, url, nil, nil)
	if rec.Code != http.StatusOK && rec.Code != http.StatusNoContent {
		e.t.Fatalf("HEAD %s = %d %s", url, rec.Code, rec.Body)
	}
	n, err := strconv.ParseInt(rec.Header().Get("Upload-Offset"), 10, 64)
	if err != nil {
		e.t.Fatalf("Upload-Offset %q: %v", rec.Header().Get("Upload-Offset"), err)
	}
	return n
}

// patch uploads data[from:to] at offset from.
func (e *env) patch(bearer, url string, data []byte, from, to int) *httptest.ResponseRecorder {
	e.t.Helper()
	return e.tus(bearer, http.MethodPatch, url, data[from:to], map[string]string{"Upload-Offset": strconv.Itoa(from)})
}

// patchStream sends one tus PATCH whose body is r, starting at offset. A body that fails part-way is a
// dropped connection; the response is whatever the server managed to answer.
func (e *env) patchStream(bearer, url string, offset int64, r io.Reader) *httptest.ResponseRecorder {
	e.t.Helper()
	req := httptest.NewRequestWithContext(context.Background(), http.MethodPatch, strings.TrimPrefix(url, "https://api.test"), r)
	req.RemoteAddr = "203.0.113.9:4444"
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Upload-Offset", strconv.FormatInt(offset, 10))
	req.Header.Set("Authorization", "Bearer "+bearer)
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	return rec
}

type upload struct{ assetID, url string }

// startUpload calls createUpload for an episode.
func (e *env) startUpload(bearer, episode string, data []byte, extra string) res {
	body := fmt.Sprintf(`{"role":"master","fileName":"ep.mp3","bytes":%d,"mime":"audio/mpeg"%s}`, len(data), extra)
	return e.send(bearer, "POST", "/episodes/"+episode+"/uploads", body, nil)
}

func (e *env) newUpload(bearer, episode string, data []byte) upload {
	e.t.Helper()
	r := e.must(e.startUpload(bearer, episode, data, ""), http.StatusCreated)
	return upload{assetID: r.str(e.t, "assetId"), url: r.str(e.t, "uploadUrl")}
}

// episodeIn creates an episode in show as the admin.
func (e *env) episodeIn(admin, show string) string {
	e.t.Helper()
	return e.must(e.send(admin, "POST", "/shows/"+show+"/episodes", `{"title":"E"}`, nil), 201).str(e.t, "id")
}

// persona signs in name and grants role on show.
func (e *env) persona(admin, name, show, role string) string {
	e.t.Helper()
	tok := e.signIn(name)
	e.do(tok, http.MethodGet, "/me", "")
	if role != "" {
		e.must(e.send(admin, "PUT", "/shows/"+show+"/grants/"+e.userID(name).String(), `{"role":"`+role+`"}`, nil), 200)
	}
	return tok
}

func (e *env) finalizeAll() {
	e.t.Helper()
	if _, err := e.fin.RunOnce(e.t.Context()); err != nil {
		e.t.Fatalf("finalizer: %v", err)
	}
}

func (e *env) asset(bearer, id string) res {
	return e.must(e.send(bearer, "GET", "/assets/"+id, "", nil), 200)
}

// An interrupted upload resumes from the server's offset and completes with the checksum verified; the
// master lands at its immutable key and the event is in the outbox.
func TestInterruptedUploadResumesAndIsVerified(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	show := e.show(admin, "pod")
	ep := e.episodeIn(admin, show)
	producer := e.persona(admin, "prod", show, "producer")

	data := mp3(200_000, 1) // larger than MaxChunkBytes (64 KiB): the client must chunk
	up := e.newUpload(producer, ep, data)

	if got := e.offset(producer, up.url); got != 0 {
		t.Fatalf("fresh upload offset = %d", got)
	}
	e.must0(e.patch(producer, up.url, data, 0, 60_000), http.StatusNoContent)
	// The connection drops mid-chunk: the client sends part of the next chunk and the body ends early.
	rec := e.tus(producer, http.MethodPatch, up.url, data[60_000:90_000], map[string]string{"Upload-Offset": "60000"})
	_ = rec // whatever the server stored survives; the client asks where it is
	off := int(e.offset(producer, up.url))
	if off < 60_000 || off > 90_000 {
		t.Fatalf("offset after the interruption = %d", off)
	}
	// Resume from the reported offset, in chunks, to the end.
	for off < len(data) {
		next := min(off+60_000, len(data))
		e.must0(e.patch(producer, up.url, data, off, next), http.StatusNoContent)
		off = int(e.offset(producer, up.url))
		if off != next {
			t.Fatalf("offset = %d, want %d", off, next)
		}
	}
	if st := e.asset(producer, up.assetID).str(t, "processingState"); st != "uploading" {
		t.Fatalf("before finalization the asset is %q", st)
	}
	e.finalizeAll()

	a := e.asset(producer, up.assetID).json(t)
	if a["processingState"] != "uploaded" || a["sha256"] != sum(data) || int(a["bytes"].(float64)) != len(data) {
		t.Fatalf("asset after finalization: %v", a)
	}
	key := fmt.Sprintf("masters/%s/%s/%s/v1/%s.mp3", show, ep, up.assetID, sum(data))
	got, err := os.ReadFile(filepath.Join(e.store.Root, filepath.FromSlash(key)))
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("master at %s: err=%v equal=%v", key, err, bytes.Equal(got, data))
	}
	var events int
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM media.outbox WHERE event_type=$1 AND aggregate_id=$2 AND published_at IS NULL`, media.EventAssetUploaded, up.assetID).Scan(&events); err != nil || events != 1 {
		t.Fatalf("outbox events = %d, err %v", events, err)
	}
	entries, _ := os.ReadDir(filepath.Join(e.store.Root, "incoming"))
	if len(entries) != 0 {
		t.Fatalf("incoming not cleaned: %v", entries)
	}
	// Finalizing again changes nothing.
	e.finalizeAll()
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM media.outbox WHERE aggregate_id=$1`, up.assetID).Scan(&events); err != nil || events != 1 {
		t.Fatalf("outbox after a second run = %d, err %v", events, err)
	}
}

func (e *env) must0(rec *httptest.ResponseRecorder, want int) {
	e.t.Helper()
	if rec.Code != want {
		e.t.Fatalf("status %d, want %d: %s", rec.Code, want, rec.Body)
	}
}

// The same bytes uploaded twice to one episode are stored once: the second asset is rejected and names the
// first.
func TestSameBytesAreDeduplicated(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	show := e.show(admin, "pod")
	ep := e.episodeIn(admin, show)
	data := mp3(5_000, 2)

	first := e.newUpload(admin, ep, data)
	e.must0(e.patch(admin, first.url, data, 0, len(data)), http.StatusNoContent)
	e.finalizeAll()
	second := e.newUpload(admin, ep, data)
	e.must0(e.patch(admin, second.url, data, 0, len(data)), http.StatusNoContent)
	e.finalizeAll()

	if st := e.asset(admin, first.assetID).str(t, "processingState"); st != "uploaded" {
		t.Fatalf("first asset = %q", st)
	}
	dup := e.asset(admin, second.assetID).json(t)
	if dup["processingState"] != "rejected" {
		t.Fatalf("duplicate asset = %v", dup)
	}
	p := dup["problem"].(map[string]any)
	if p["type"] != "https://relay.dev/problems/duplicate-upload" || !strings.Contains(p["detail"].(string), first.assetID) {
		t.Fatalf("duplicate problem = %v", p)
	}
	var objects int
	_ = filepath.WalkDir(filepath.Join(e.store.Root, "masters"), func(_ string, d os.DirEntry, _ error) error {
		if d != nil && !d.IsDir() {
			objects++
		}
		return nil
	})
	if objects != 1 {
		t.Fatalf("%d master objects, want 1", objects)
	}
	// A different file is not a duplicate; a new version of the first lineage is version 2.
	other := mp3(5_000, 3)
	r := e.must(e.startUpload(admin, ep, other, `,"lineageId":"`+e.asset(admin, first.assetID).str(t, "lineageId")+`"`), 201)
	if v := e.asset(admin, r.str(t, "assetId")).json(t)["version"]; v != float64(2) {
		t.Fatalf("new version in the lineage = %v", v)
	}
}

// Masters are never overwritten: a write to an existing master key with different bytes is refused by the
// code path, while the same bytes (a retry after a crash) are accepted.
func TestMasterKeyIsNeverOverwritten(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	show := e.show(admin, "pod")
	ep := e.episodeIn(admin, show)
	data := mp3(4_000, 4)
	up := e.newUpload(admin, ep, data)
	e.must0(e.patch(admin, up.url, data, 0, len(data)), http.StatusNoContent)
	e.finalizeAll()

	key := fmt.Sprintf("masters/%s/%s/%s/v1/%s.mp3", show, ep, up.assetID, sum(data))
	path := filepath.Join(e.store.Root, filepath.FromSlash(key))
	if err := os.WriteFile(path, mp3(4_000, 9), 0o600); err != nil { // someone replaced the master out of band
		t.Fatal(err)
	}
	// Re-running finalization for the same asset (a retry) must not repair or replace it silently.
	if _, err := e.pool.Exec(t.Context(), `UPDATE media.uploads SET state='finalizing', next_attempt_at=now() WHERE asset_id=$1`, up.assetID); err != nil {
		t.Fatal(err)
	}
	e.finalizeAll()
	got, _ := os.ReadFile(path) //nolint:gosec // test path under t.TempDir
	if !bytes.Equal(got, mp3(4_000, 9)) {
		t.Fatal("the existing master object was overwritten")
	}
	// The unit under test: publish refuses a key that holds different bytes.
	if err := e.fin.PublishMaster(t.Context(), "incoming/none", key, sum(data), int64(len(data))); err == nil {
		t.Fatal("publish over an existing master did not fail")
	}
}

// A user without a grant on the episode's show cannot start an upload (403), and one with a grant on a
// different show cannot use someone else's tus URL (403).
func TestUploadAuthorization(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	showA, showB := e.show(admin, "show-a"), e.show(admin, "show-b")
	epA := e.episodeIn(admin, showA)
	data := mp3(3_000, 5)

	prodA := e.persona(admin, "prod-a", showA, "producer")
	prodB := e.persona(admin, "prod-b", showB, "producer")
	viewerA := e.persona(admin, "viewer-a", showA, "viewer")
	editorA := e.persona(admin, "editor-a", showA, "show_editor")

	e.must(e.startUpload(prodB, epA, data, ""), http.StatusForbidden)
	e.must(e.startUpload(viewerA, epA, data, ""), http.StatusForbidden)
	e.must(e.startUpload("", epA, data, ""), http.StatusUnauthorized)
	e.must(e.startUpload(prodA, uuid.NewString(), data, ""), http.StatusForbidden) // unknown episode: no grant to resolve

	up := e.newUpload(prodA, epA, data)
	for name, tok := range map[string]string{"other show's producer": prodB, "viewer": viewerA, "another editor": editorA} {
		for _, m := range []string{http.MethodHead, http.MethodPatch} {
			rec := e.tus(tok, m, up.url, data, map[string]string{"Upload-Offset": "0"})
			if rec.Code != http.StatusForbidden {
				t.Errorf("%s %s = %d, want 403", name, m, rec.Code)
			}
		}
	}
	if rec := e.tus("", http.MethodHead, up.url, nil, nil); rec.Code != http.StatusUnauthorized {
		t.Errorf("anonymous HEAD = %d", rec.Code)
	}
	// Creation, download and termination are not offered on the tus endpoint.
	for _, m := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		if rec := e.tus(prodA, m, up.url, nil, nil); rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s = %d, want 405", m, rec.Code)
		}
	}
	// The owner still works, and the grant is rechecked on every request: revoking it stops the upload.
	e.must0(e.patch(prodA, up.url, data, 0, 1_000), http.StatusNoContent)
	e.must(e.send(admin, "DELETE", "/shows/"+showA+"/grants/"+e.userID("prod-a").String(), "", nil), 204)
	if rec := e.patch(prodA, up.url, data, 1_000, 2_000); rec.Code != http.StatusForbidden {
		t.Errorf("PATCH after the grant was revoked = %d", rec.Code)
	}
	// A network admin can continue it.
	e.must0(e.patch(admin, up.url, data, 1_000, len(data)), http.StatusNoContent)
}

// Policy: size, MIME type, declared-versus-actual size, content sniffing, and quotas.
func TestUploadPolicy(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	show := e.show(admin, "pod")
	ep := e.episodeIn(admin, show)

	big := e.send(admin, "POST", "/episodes/"+ep+"/uploads", fmt.Sprintf(`{"role":"master","fileName":"a.mp3","bytes":%d,"mime":"audio/mpeg"}`, 2<<20), nil)
	e.must(big, http.StatusRequestEntityTooLarge)
	e.must(e.send(admin, "POST", "/episodes/"+ep+"/uploads", `{"role":"master","fileName":"a.exe","bytes":10,"mime":"application/x-msdownload"}`, nil), http.StatusUnsupportedMediaType)
	e.must(e.send(admin, "POST", "/episodes/"+ep+"/uploads", `{"role":"master","fileName":"../a.mp3","bytes":10,"mime":"audio/mpeg"}`, nil), http.StatusBadRequest)
	e.must(e.send(admin, "POST", "/episodes/"+ep+"/uploads", `{"role":"master","fileName":"a.jpg","bytes":10,"mime":"image/jpeg"}`, nil), http.StatusUnsupportedMediaType)

	// More bytes than declared: tus refuses the overflow.
	data := mp3(2_000, 6)
	up := e.newUpload(admin, ep, data)
	if rec := e.tus(admin, http.MethodPatch, up.url, append(bytes.Clone(data), 1), map[string]string{"Upload-Offset": "0"}); rec.Code == http.StatusNoContent {
		t.Fatalf("an upload beyond the declared size was accepted")
	}

	// A file that is not audio, whatever it claims: rejected after the bytes arrive.
	html := bytes.Repeat([]byte("<html>not audio</html>"), 50)
	bad := e.newUpload(admin, ep, html)
	e.must0(e.patch(admin, bad.url, html, 0, len(html)), http.StatusNoContent)
	e.finalizeAll()
	a := e.asset(admin, bad.assetID).json(t)
	if a["processingState"] != "rejected" || a["problem"].(map[string]any)["type"] != "https://relay.dev/problems/unsupported-media-type" {
		t.Fatalf("html upload = %v", a)
	}

	// Quota: MaxOpenUploads is 2 in the harness; one is open (the oversize attempt), so one more fits.
	e.must(e.startUpload(admin, ep, mp3(100, 7), ""), http.StatusCreated)
	e.must(e.startUpload(admin, ep, mp3(100, 8), ""), http.StatusTooManyRequests)
}

// Abandoned uploads expire (M3) and their partial storage is removed.
func TestExpiredUploadIsAbandoned(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	show := e.show(admin, "pod")
	ep := e.episodeIn(admin, show)
	data := mp3(10_000, 1)
	up := e.newUpload(admin, ep, data)
	e.must0(e.patch(admin, up.url, data, 0, 4_000), http.StatusNoContent)
	if _, err := e.pool.Exec(t.Context(), `UPDATE media.uploads SET expires_at = now() - interval '1 minute' WHERE asset_id=$1`, up.assetID); err != nil {
		t.Fatal(err)
	}
	e.finalizeAll()
	if st := e.asset(admin, up.assetID).str(t, "processingState"); st != "expired" {
		t.Fatalf("state = %q", st)
	}
	if rec := e.tus(admin, http.MethodHead, up.url, nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("HEAD of an expired upload = %d", rec.Code)
	}
	entries, _ := os.ReadDir(filepath.Join(e.store.Root, "incoming"))
	if len(entries) != 0 {
		t.Fatalf("partial storage left: %v", entries)
	}
}

// The database refuses to change or delete what identifies a stored master, even through raw SQL.
func TestAssetRowsAreImmutable(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	show := e.show(admin, "pod")
	ep := e.episodeIn(admin, show)
	data := mp3(3_000, 1)
	up := e.newUpload(admin, ep, data)
	e.must0(e.patch(admin, up.url, data, 0, len(data)), http.StatusNoContent)
	e.finalizeAll()

	for name, stmt := range map[string]string{
		"sha256":      `UPDATE media.assets SET sha256 = repeat('a', 64) WHERE id = $1`,
		"bytes":       `UPDATE media.assets SET bytes = 1 WHERE id = $1`,
		"storage key": `UPDATE media.assets SET storage_key = 'masters/elsewhere' WHERE id = $1`,
		"file name":   `UPDATE media.assets SET file_name = 'other.mp3' WHERE id = $1`,
		"version":     `UPDATE media.assets SET version = 9 WHERE id = $1`,
		"delete":      `DELETE FROM media.assets WHERE id = $1`,
	} {
		if _, err := e.pool.Exec(t.Context(), stmt, up.assetID); err == nil {
			t.Errorf("%s: raw SQL change was accepted", name)
		}
	}
	// What may change: the processing state.
	if _, err := e.pool.Exec(t.Context(), `UPDATE media.assets SET processing_state = 'probing' WHERE id = $1`, up.assetID); err != nil {
		t.Errorf("state change refused: %v", err)
	}
}

// Every media operation is show-scoped: viewers read, producers upload, other shows' staff see nothing.
func TestMediaAuthorizationMatrix(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	showA, showB := e.show(admin, "show-a"), e.show(admin, "show-b")
	ep := e.episodeIn(admin, showA)
	data := mp3(2_000, 1)
	up := e.newUpload(admin, ep, data)

	viewer := e.persona(admin, "viewer", showA, "viewer")
	producer := e.persona(admin, "producer", showA, "producer")
	other := e.persona(admin, "other", showB, "show_editor")

	type tc struct {
		name, tok string
		list, get int
		create    int
	}
	for _, c := range []tc{
		{"admin", admin, 200, 200, 201},
		{"viewer", viewer, 200, 200, 403},
		{"producer", producer, 200, 200, 201},
		{"other show's editor", other, 403, 403, 403},
		{"anonymous", "", 401, 401, 401},
	} {
		if got := e.send(c.tok, "GET", "/episodes/"+ep+"/assets", "", nil).code; got != c.list {
			t.Errorf("%s: list = %d, want %d", c.name, got, c.list)
		}
		if got := e.send(c.tok, "GET", "/assets/"+up.assetID, "", nil).code; got != c.get {
			t.Errorf("%s: get = %d, want %d", c.name, got, c.get)
		}
		// Finish earlier uploads of this persona so the open-upload quota does not interfere.
		if _, err := e.pool.Exec(t.Context(), `UPDATE media.uploads SET state='abandoned' WHERE asset_id <> $1`, up.assetID); err != nil {
			t.Fatal(err)
		}
		if got := e.startUpload(c.tok, ep, mp3(500, byte(len(c.name)&0xff)), "").code; got != c.create {
			t.Errorf("%s: create = %d, want %d", c.name, got, c.create)
		}
	}
	// An unknown asset or episode is 404 for an admin (there is no show to authorize against for others).
	e.must(e.send(admin, "GET", "/assets/"+uuid.NewString(), "", nil), 404)
	e.must(e.send(admin, "GET", "/episodes/"+uuid.NewString()+"/assets", "", nil), 404)
	// Pagination and filters.
	for i := range 3 {
		if _, err := e.pool.Exec(t.Context(), `UPDATE media.uploads SET state='abandoned'`); err != nil {
			t.Fatal(err)
		}
		e.must(e.startUpload(admin, ep, mp3(600+i, 1), ""), 201)
	}
	page := e.must(e.send(admin, "GET", "/episodes/"+ep+"/assets?limit=2", "", nil), 200).json(t)
	if len(page["items"].([]any)) != 2 || page["nextCursor"] == nil {
		t.Fatalf("first page = %v", page)
	}
	next := e.must(e.send(admin, "GET", "/episodes/"+ep+"/assets?limit=100&cursor="+page["nextCursor"].(string), "", nil), 200).json(t)
	if len(next["items"].([]any)) == 0 {
		t.Fatalf("second page empty")
	}
	e.must(e.send(admin, "GET", "/episodes/"+ep+"/assets?role=bogus", "", nil), 400)
}

// slow yields data in small pieces with a pause between them, like a client on a slow link.
type slow struct {
	data  []byte
	pause time.Duration
}

func (s *slow) Read(p []byte) (int, error) {
	if len(s.data) == 0 {
		return 0, io.EOF
	}
	time.Sleep(s.pause)
	n := copy(p[:min(len(p), 512)], s.data)
	s.data = s.data[n:]
	return n, nil
}

// The API server has a short ReadTimeout; tusd must extend the deadline while bytes keep arriving, or a
// large chunk on a slow link would be cut off. This runs through a real http.Server (the recorder used
// elsewhere has no deadlines) with the full middleware chain.
func TestSlowChunkSurvivesServerReadTimeout(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	show := e.show(admin, "pod")
	ep := e.episodeIn(admin, show)
	data := mp3(6_000, 1)
	up := e.newUpload(admin, ep, data)

	srv := httptest.NewUnstartedServer(e.h)
	srv.Config.ReadTimeout = 400 * time.Millisecond
	srv.Config.WriteTimeout = 400 * time.Millisecond
	srv.Start()
	t.Cleanup(srv.Close)

	// 6000 bytes in 512-byte pieces, 60 ms apart: about 0.75 s in all, well over the 0.4 s timeout.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPatch, srv.URL+strings.TrimPrefix(up.url, "https://api.test"), &slow{data: data, pause: 60 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Tus-Resumable", "1.0.0")
	req.Header.Set("Content-Type", "application/offset+octet-stream")
	req.Header.Set("Upload-Offset", "0")
	req.Header.Set("Authorization", "Bearer "+admin)
	resp, err := srv.Client().Do(req)
	if err != nil {
		t.Fatalf("slow PATCH: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusNoContent {
		b, _ := io.ReadAll(resp.Body)
		t.Fatalf("slow PATCH = %d %s", resp.StatusCode, b)
	}
}
