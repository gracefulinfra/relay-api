package staffauth_test

// Catalog (P1-03) tests over the full stack: authenticator, authorizer, idempotency, handlers, and a
// real database. They live here because this package already has the stack harness.

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"

	"github.com/gracefulinfra/relay-api/internal/catalog"
	"github.com/gracefulinfra/relay-api/internal/platform/staffauth"
)

// res is a response with the fields the tests look at.
type res struct {
	code int
	body []byte
	etag string
}

func (r res) json(t *testing.T) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(r.body, &m); err != nil {
		t.Fatalf("body is not a JSON object: %v: %s", err, r.body)
	}
	return m
}

func (r res) str(t *testing.T, key string) string {
	t.Helper()
	s, _ := r.json(t)[key].(string)
	return s
}

// send is do with request headers and the response ETag.
func (e *env) send(bearer, method, path, body string, hdr map[string]string) res {
	e.t.Helper()
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(context.Background(), method, "/v0"+path, rd)
	req.RemoteAddr = "203.0.113.9:4444"
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
		if method == http.MethodPatch {
			req.Header.Set("Content-Type", "application/merge-patch+json")
		}
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if method != http.MethodGet {
		req.Header.Set("Idempotency-Key", "test-"+uuid.NewString())
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	e.h.ServeHTTP(rec, req)
	if rec.Code >= 500 {
		e.t.Logf("%s %s = %d; log: %s", method, path, rec.Code, e.logs.String())
	}
	return res{code: rec.Code, body: rec.Body.Bytes(), etag: rec.Header().Get("ETag")}
}

func (e *env) must(r res, want int) res {
	e.t.Helper()
	if r.code != want {
		e.t.Fatalf("status %d, want %d: %s", r.code, want, r.body)
	}
	return r
}

func ifMatch(etag string) map[string]string { return map[string]string{"If-Match": etag} }

func TestCatalogLifecycle(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")

	// Network: seeded by the migration, editable by admins with If-Match.
	n := e.must(e.send(admin, "GET", "/network", "", nil), 200)
	e.must(e.send(admin, "PATCH", "/network", `{"name":"Test Network"}`, nil), 428)
	e.must(e.send(admin, "PATCH", "/network", `{"retiredVersionRetentionDays":29}`, ifMatch(n.etag)), 400)
	up := e.must(e.send(admin, "PATCH", "/network", `{"name":"Test Network"}`, ifMatch(n.etag)), 200)
	if up.str(t, "name") != "Test Network" || up.etag == n.etag {
		t.Fatalf("network update: %s etag %s -> %s", up.body, n.etag, up.etag)
	}

	// Show: podcast:guid is a UUIDv5 of the feed URL, fixed at creation (ADR 0006 G8).
	sh := e.must(e.send(admin, "POST", "/shows", `{"slug":"the-show","title":"The Show","author":"Host","language":"en","categories":[{"name":"Technology","subcategory":"Tech News"}]}`, nil), 201)
	showID := sh.str(t, "id")
	feed := sh.str(t, "feedUrl")
	if want := catalog.PodcastGUID(feed).String(); sh.str(t, "podcastGuid") != want {
		t.Fatalf("podcastGuid = %s, want %s", sh.str(t, "podcastGuid"), want)
	}
	if want := "https://relay.localtest.me/feeds/the-show.xml"; feed != want {
		t.Fatalf("feedUrl = %s", feed)
	}
	// The GUID is read-only: a PATCH naming it changes nothing.
	pg := sh.str(t, "podcastGuid")
	patched := e.must(e.send(admin, "PATCH", "/shows/"+showID, `{"podcastGuid":"`+uuid.NewString()+`","title":"Renamed"}`, ifMatch(sh.etag)), 200)
	if patched.str(t, "podcastGuid") != pg || patched.str(t, "title") != "Renamed" || patched.str(t, "feedUrl") != feed {
		t.Fatalf("patched show: %s", patched.body)
	}
	e.must(e.send(admin, "POST", "/shows", `{"slug":"the-show","title":"Dup","author":"x","language":"en","categories":[{"name":"News"}]}`, nil), 409)
	e.must(e.send(admin, "POST", "/shows", `{"slug":"Bad Slug","title":"x","author":"x","language":"en","categories":[{"name":"News"}]}`, nil), 400)

	// Season, then an episode in it.
	se := e.must(e.send(admin, "POST", "/shows/"+showID+"/seasons", `{"number":1,"title":"One"}`, nil), 201)
	e.must(e.send(admin, "POST", "/shows/"+showID+"/seasons", `{"number":1}`, nil), 409)
	ep := e.must(e.send(admin, "POST", "/shows/"+showID+"/episodes", `{"title":"Pilot","seasonId":"`+se.str(t, "id")+`"}`, nil), 201)
	epID := ep.str(t, "id")
	guid := ep.str(t, "guid")
	if u, err := uuid.Parse(guid); err != nil || u.Version() != 4 || guid != strings.ToLower(guid) {
		t.Fatalf("guid %q is not a lowercase UUIDv4", guid)
	}
	em := ep.json(t)
	if em["guidOrigin"] != "generated" || em["publicationStatus"] != "unreleased" || em["title"] != "Pilot" || em["openRevisionId"] == nil {
		t.Fatalf("episode: %s", ep.body)
	}
	if r := em["readiness"].(map[string]any); r["state"] != "blocked" {
		t.Fatalf("readiness: %v", r)
	}
	// A season from another show is refused.
	other := e.must(e.send(admin, "POST", "/shows", `{"slug":"other","title":"Other","author":"x","language":"en","categories":[{"name":"News"}]}`, nil), 201)
	otherSeason := e.must(e.send(admin, "POST", "/shows/"+other.str(t, "id")+"/seasons", `{"number":1}`, nil), 201)
	e.must(e.send(admin, "POST", "/shows/"+showID+"/episodes", `{"title":"X","seasonId":"`+otherSeason.str(t, "id")+`"}`, nil), 400)

	// The season has an episode: it cannot be deleted.
	got := e.must(e.send(admin, "GET", "/seasons/"+se.str(t, "id"), "", nil), 200)
	e.must(e.send(admin, "DELETE", "/seasons/"+se.str(t, "id"), "", ifMatch(got.etag)), 409)
	// A conflict leaves nothing behind: the season is still there at the same version.
	if again := e.must(e.send(admin, "GET", "/seasons/"+se.str(t, "id"), "", nil), 200); again.etag != got.etag {
		t.Fatalf("season etag changed after a refused delete: %s -> %s", got.etag, again.etag)
	}

	// Revisions: edit the draft, credit a person, set topics.
	revID := em["openRevisionId"].(string)
	person := e.must(e.send(admin, "POST", "/people", `{"slug":"ada","displayName":"Ada"}`, nil), 201)
	rv := e.must(e.send(admin, "GET", "/revisions/"+revID, "", nil), 200)
	rev := e.must(e.send(admin, "PATCH", "/revisions/"+revID, `{"summary":"First","explicit":true,"episodeNumber":1,"credits":[{"personId":"`+person.str(t, "id")+`","role":"host","sortOrder":0}]}`, ifMatch(rv.etag)), 200)
	rm := rev.json(t)
	if rm["summary"] != "First" || rm["explicit"] != true || rm["episodeNumber"] != float64(1) || len(rm["credits"].([]any)) != 1 || rm["state"] != "draft" || rm["kind"] != "initial" {
		t.Fatalf("revision: %s", rev.body)
	}
	// A credit for a person who does not exist is a 400 and changes nothing, not even the title in the same request.
	bad := e.send(admin, "PATCH", "/revisions/"+revID, `{"title":"Should not stick","credits":[{"personId":"`+uuid.NewString()+`","role":"guest","sortOrder":0}]}`, ifMatch(rev.etag))
	e.must(bad, 400)
	after := e.must(e.send(admin, "GET", "/revisions/"+revID, "", nil), 200)
	if after.str(t, "title") != "Pilot" || len(after.json(t)["credits"].([]any)) != 1 || after.etag != rev.etag {
		t.Fatalf("a refused edit changed the revision: %s etag %s -> %s", after.body, rev.etag, after.etag)
	}
	// The episode already has an open revision.
	e.must(e.send(admin, "POST", "/episodes/"+epID+"/revisions", `{}`, nil), 409)
	// Frozen once submitted (the workflow itself arrives with P1-09).
	if _, err := e.pool.Exec(t.Context(), `UPDATE catalog.episode_revisions SET state = 'in_review' WHERE id = $1`, revID); err != nil {
		t.Fatal(err)
	}
	e.must(e.send(admin, "PATCH", "/revisions/"+revID, `{"title":"Late"}`, ifMatch(after.etag)), 409)

	topic := e.must(e.send(admin, "POST", "/topics", `{"slug":"tech","label":"Tech"}`, nil), 201)
	e.must(e.send(admin, "PUT", "/episodes/"+epID+"/topics", `{"topicIds":["`+topic.str(t, "id")+`"]}`, nil), 200)
	e.must(e.send(admin, "PUT", "/episodes/"+epID+"/topics", `{"topicIds":["`+uuid.NewString()+`"]}`, nil), 400)
	if topics := e.must(e.send(admin, "GET", "/episodes/"+epID, "", nil), 200).json(t)["topicIds"].([]any); len(topics) != 1 {
		t.Fatalf("topicIds = %v", topics)
	}

	// Listing: filters and newest first.
	e.must(e.send(admin, "POST", "/shows/"+showID+"/episodes", `{"title":"Second"}`, nil), 201)
	list := e.must(e.send(admin, "GET", "/shows/"+showID+"/episodes", "", nil), 200).json(t)["items"].([]any)
	if len(list) != 2 || list[0].(map[string]any)["title"] != "Second" {
		t.Fatalf("episodes = %v", list)
	}
	only := e.must(e.send(admin, "GET", "/shows/"+showID+"/episodes?seasonId="+se.str(t, "id"), "", nil), 200).json(t)["items"].([]any)
	if len(only) != 1 {
		t.Fatalf("season filter = %v", only)
	}
	if none := e.must(e.send(admin, "GET", "/shows/"+showID+"/episodes?readiness=ready", "", nil), 200).json(t)["items"].([]any); len(none) != 0 {
		t.Fatalf("readiness filter = %v", none)
	}
	e.must(e.send(admin, "GET", "/shows/"+showID+"/episodes?publicationStatus=nonsense", "", nil), 400)

	// Deleting an unreleased episode tombstones its GUID.
	e.must(e.send(admin, "DELETE", "/episodes/"+epID, "", nil), 204)
	e.must(e.send(admin, "GET", "/episodes/"+epID, "", nil), 404)
	var tombs int
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM catalog.episode_tombstones WHERE guid = $1`, guid).Scan(&tombs); err != nil || tombs != 1 {
		t.Fatalf("tombstones = %d, %v", tombs, err)
	}
	// With the episode gone the season can be deleted.
	g2 := e.must(e.send(admin, "GET", "/seasons/"+se.str(t, "id"), "", nil), 200)
	e.must(e.send(admin, "DELETE", "/seasons/"+se.str(t, "id"), "", ifMatch(g2.etag)), 204)

	// A released episode cannot be deleted.
	rel := e.must(e.send(admin, "POST", "/shows/"+showID+"/episodes", `{"title":"Released"}`, nil), 201)
	if _, err := e.pool.Exec(t.Context(), `UPDATE catalog.episodes SET publication_status = 'published', current_manifest_id = gen_random_uuid() WHERE id = $1`, rel.str(t, "id")); err != nil {
		t.Fatal(err)
	}
	e.must(e.send(admin, "DELETE", "/episodes/"+rel.str(t, "id"), "", nil), 409)
}

func TestStaleIfMatch(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	sh := e.must(e.send(admin, "POST", "/shows", `{"slug":"s","title":"S","author":"x","language":"en","categories":[{"name":"News"}]}`, nil), 201)
	path := "/shows/" + sh.str(t, "id")

	first := e.must(e.send(admin, "PATCH", path, `{"title":"One"}`, ifMatch(sh.etag)), 200)
	// A second editor still holding the old ETag.
	stale := e.send(admin, "PATCH", path, `{"title":"Two"}`, ifMatch(sh.etag))
	if stale.code != http.StatusPreconditionFailed || stale.json(t)["code"] != "precondition_failed" {
		t.Fatalf("stale If-Match = %d %s, want 412", stale.code, stale.body)
	}
	e.must(e.send(admin, "PATCH", path, `{"title":"Two"}`, nil), 428)
	e.must(e.send(admin, "PATCH", path, `{"title":"Two"}`, ifMatch("not-an-etag")), 412)
	if cur := e.must(e.send(admin, "GET", path, "", nil), 200); cur.str(t, "title") != "One" || cur.etag != first.etag {
		t.Fatalf("a rejected write changed the show: %s", cur.body)
	}

	// Two writers with the same ETag at the same instant: exactly one wins.
	var wg sync.WaitGroup
	codes := make([]int, 8)
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			codes[i] = e.send(admin, "PATCH", path, `{"description":"writer `+strconv.Itoa(i)+`"}`, ifMatch(first.etag)).code
		}()
	}
	wg.Wait()
	ok, stale412 := 0, 0
	for _, c := range codes {
		switch c {
		case 200:
			ok++
		case 412:
			stale412++
		default:
			t.Errorf("concurrent PATCH = %d", c)
		}
	}
	if ok != 1 || stale412 != len(codes)-1 {
		t.Fatalf("concurrent writers with one ETag: %d won, %d got 412 (codes %v)", ok, stale412, codes)
	}

	// Same rule on a revision.
	ep := e.must(e.send(admin, "POST", "/shows/"+sh.str(t, "id")+"/episodes", `{"title":"E"}`, nil), 201)
	rev := ep.json(t)["openRevisionId"].(string)
	rv := e.must(e.send(admin, "GET", "/revisions/"+rev, "", nil), 200)
	e.must(e.send(admin, "PATCH", "/revisions/"+rev, `{"summary":"a"}`, ifMatch(rv.etag)), 200)
	e.must(e.send(admin, "PATCH", "/revisions/"+rev, `{"summary":"b"}`, ifMatch(rv.etag)), 412)
}

func TestSlugChangeKeepsOldSlugResolvable(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	sh := e.must(e.send(admin, "POST", "/shows", `{"slug":"old-name","title":"S","author":"x","language":"en","categories":[{"name":"News"}]}`, nil), 201)
	id := sh.str(t, "id")
	e.must(e.send(admin, "PATCH", "/shows/"+id, `{"slug":"new-name"}`, ifMatch(sh.etag)), 200)

	cur, err := e.cat.ResolveShowSlug(t.Context(), "new-name")
	if err != nil || cur.Redirect || cur.Show.ID.String() != id {
		t.Fatalf("current slug: %+v %v", cur, err)
	}
	old, err := e.cat.ResolveShowSlug(t.Context(), "old-name")
	if err != nil || !old.Redirect || old.Show.ID.String() != id || old.Show.Slug != "new-name" {
		t.Fatalf("old slug must resolve to the show and say redirect: %+v %v", old, err)
	}
	if _, err := e.cat.ResolveShowSlug(t.Context(), "never-existed"); !errors.Is(err, catalog.ErrNotFound) {
		t.Fatalf("unknown slug: %v", err)
	}
	// Nobody else can take the old slug, because its redirect would go to the wrong show.
	e.must(e.send(admin, "POST", "/shows", `{"slug":"old-name","title":"T","author":"x","language":"en","categories":[{"name":"News"}]}`, nil), 409)
	// The show can go back to it.
	now := e.must(e.send(admin, "GET", "/shows/"+id, "", nil), 200)
	e.must(e.send(admin, "PATCH", "/shows/"+id, `{"slug":"old-name"}`, ifMatch(now.etag)), 200)
	if r, err := e.cat.ResolveShowSlug(t.Context(), "old-name"); err != nil || r.Redirect {
		t.Fatalf("slug taken back: %+v %v", r, err)
	}
	if r, err := e.cat.ResolveShowSlug(t.Context(), "new-name"); err != nil || !r.Redirect {
		t.Fatalf("the slug given up is now the old one: %+v %v", r, err)
	}
}

func TestCorrectionRevisionCopiesTheReleasedOne(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	sh := e.must(e.send(admin, "POST", "/shows", `{"slug":"s","title":"S","author":"x","language":"en","categories":[{"name":"News"}]}`, nil), 201)
	ep := e.must(e.send(admin, "POST", "/shows/"+sh.str(t, "id")+"/episodes", `{"title":"Original"}`, nil), 201)
	epID, first := ep.str(t, "id"), ep.json(t)["openRevisionId"].(string)
	person := e.must(e.send(admin, "POST", "/people", `{"slug":"p","displayName":"P"}`, nil), 201)
	rv := e.must(e.send(admin, "GET", "/revisions/"+first, "", nil), 200)
	e.must(e.send(admin, "PATCH", "/revisions/"+first, `{"summary":"S","credits":[{"personId":"`+person.str(t, "id")+`","role":"host","sortOrder":0}]}`, ifMatch(rv.etag)), 200)

	// The release pipeline (P1-10) will do this; the catalog's contract is what happens next.
	if _, err := e.pool.Exec(t.Context(), `UPDATE catalog.episode_revisions SET state = 'released' WHERE id = $1`, first); err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(t.Context(), `UPDATE catalog.episodes SET publication_status = 'published', released_revision_id = $1, current_manifest_id = gen_random_uuid() WHERE id = $2`, first, epID); err != nil {
		t.Fatal(err)
	}
	second := e.must(e.send(admin, "POST", "/episodes/"+epID+"/revisions", `{}`, nil), 201)
	m := second.json(t)
	if m["kind"] != "correction" || m["state"] != "correction_draft" || m["number"] != float64(2) || m["title"] != "Original" || m["summary"] != "S" ||
		m["basedOnRevisionId"] != first || len(m["credits"].([]any)) != 1 {
		t.Fatalf("correction: %s", second.body)
	}
	got := e.must(e.send(admin, "GET", "/episodes/"+epID, "", nil), 200).json(t)
	if got["openRevisionId"] != m["id"] || got["releasedRevisionId"] != first || got["guid"] != ep.str(t, "guid") {
		t.Fatalf("episode after correction draft: %v", got)
	}
	list := e.must(e.send(admin, "GET", "/episodes/"+epID+"/revisions?limit=1", "", nil), 200).json(t)
	if items := list["items"].([]any); len(items) != 1 || items[0].(map[string]any)["number"] != float64(2) || list["nextCursor"] == nil {
		t.Fatalf("revisions page 1: %v", list)
	}
}

func TestListPagination(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	for _, s := range []string{"a", "b", "c", "d", "e"} {
		e.show(admin, "show-"+s)
	}
	var seen []string
	cursor := ""
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("pagination does not end")
		}
		q := "/shows?limit=2"
		if cursor != "" {
			q += "&cursor=" + cursor
		}
		p := e.must(e.send(admin, "GET", q, "", nil), 200).json(t)
		for _, it := range p["items"].([]any) {
			seen = append(seen, it.(map[string]any)["slug"].(string))
		}
		next, _ := p["nextCursor"].(string)
		if next == "" {
			break
		}
		cursor = next
	}
	if len(seen) != 5 {
		t.Fatalf("saw %v", seen)
	}
	e.must(e.send(admin, "GET", "/shows?cursor=%25%25", "", nil), 400)
}

func TestListShowsIsFilteredToGrants(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	a, _ := e.show(admin, "visible"), e.show(admin, "hidden")
	tok := e.signIn("viewer")
	e.do(tok, http.MethodGet, "/me", "")
	e.must(e.send(admin, "PUT", "/shows/"+a+"/grants/"+e.userID("viewer").String(), `{"role":"viewer"}`, nil), 200)
	items := e.must(e.send(tok, "GET", "/shows", "", nil), 200).json(t)["items"].([]any)
	if len(items) != 1 || items[0].(map[string]any)["id"] != a {
		t.Fatalf("viewer sees %v", items)
	}
	if all := e.must(e.send(admin, "GET", "/shows", "", nil), 200).json(t)["items"].([]any); len(all) != 2 {
		t.Fatalf("admin sees %d shows", len(all))
	}
	// A grant cannot point at a show that does not exist.
	e.must(e.send(admin, "PUT", "/shows/"+uuid.NewString()+"/grants/"+e.userID("viewer").String(), `{"role":"viewer"}`, nil), 404)
}

func TestRequireSeparateApproverNeedsAdmin(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	show := e.show(admin, "s")
	ed := e.signIn("ed")
	e.do(ed, http.MethodGet, "/me", "")
	e.must(e.send(admin, "PUT", "/shows/"+show+"/grants/"+e.userID("ed").String(), `{"role":"show_editor"}`, nil), 200)
	cur := e.must(e.send(ed, "GET", "/shows/"+show, "", nil), 200)
	e.must(e.send(ed, "PATCH", "/shows/"+show, `{"requireSeparateApprover":false}`, ifMatch(cur.etag)), 403)
	ok := e.must(e.send(ed, "PATCH", "/shows/"+show, `{"title":"Edited by editor","requireSeparateApprover":true}`, ifMatch(cur.etag)), 200)
	e.must(e.send(admin, "PATCH", "/shows/"+show, `{"requireSeparateApprover":false}`, ifMatch(ok.etag)), 200)
	var n int
	if err := e.pool.QueryRow(t.Context(), `SELECT count(*) FROM platform.audit_events WHERE action = 'show.update' AND resource_id = $1`, show).Scan(&n); err != nil || n != 2 {
		t.Fatalf("show.update audit events = %d, %v (want 2: the refused change wrote none)", n, err)
	}
}

// catalogOps are the operations P1-03 implements. Their paths, methods and tiers come from the contract.
var catalogOps = []string{
	"getNetwork", "updateNetwork",
	"listShows", "createShow", "getShow", "updateShow",
	"listSeasons", "createSeason", "getSeason", "updateSeason", "deleteSeason",
	"listEpisodes", "createEpisode", "getEpisode", "deleteEpisode", "putEpisodeTopics",
	"listRevisions", "createRevision", "getRevision", "updateRevision",
	"listPeople", "createPerson", "getPerson", "updatePerson",
	"listTopics", "createTopic", "updateTopic",
}

// TestCatalogAuthorizationMatrix runs every catalog operation as every kind of caller and checks the
// decision against the tier the contract declares: viewer+, producer+ and editor+ are grants on the show
// the resource belongs to, so a grant on another show gives nothing.
func TestCatalogAuthorizationMatrix(t *testing.T) {
	e := newEnv(t)
	admin := e.admin("root")
	showA, showB := e.show(admin, "show-a"), e.show(admin, "show-b")

	type persona struct {
		name string
		tok  string
		// role on showA / showB, "" for none
		a, b string
	}
	mk := func(name, roleA, roleB string) persona {
		tok := e.signIn(name)
		e.do(tok, http.MethodGet, "/me", "")
		for show, role := range map[string]string{showA: roleA, showB: roleB} {
			if role != "" {
				e.must(e.send(admin, "PUT", "/shows/"+show+"/grants/"+e.userID(name).String(), `{"role":"`+role+`"}`, nil), 200)
			}
		}
		return persona{name, tok, roleA, roleB}
	}
	personas := []persona{
		{"admin", admin, "admin", "admin"},
		mk("viewer-a", "viewer", ""),
		mk("producer-a", "producer", ""),
		mk("editor-a", "show_editor", ""),
		mk("editor-b-only", "", "show_editor"),
	}
	// Enabled, but with no grant on any show: not possible through the API (a grant is what enables a
	// user), so this persona is the signed-in-but-disabled user.
	stranger := e.signIn("stranger")
	e.do(stranger, http.MethodGet, "/me", "")

	season := e.must(e.send(admin, "POST", "/shows/"+showA+"/seasons", `{"number":1}`, nil), 201).str(t, "id")
	person := e.must(e.send(admin, "POST", "/people", `{"slug":"pp","displayName":"PP"}`, nil), 201).str(t, "id")
	topic := e.must(e.send(admin, "POST", "/topics", `{"slug":"tt","label":"TT"}`, nil), 201).str(t, "id")
	newEpisode := func() (episode, revision string) {
		ep := e.must(e.send(admin, "POST", "/shows/"+showA+"/episodes", `{"title":"E"}`, nil), 201)
		return ep.str(t, "id"), ep.json(t)["openRevisionId"].(string)
	}

	policy, err := staffauth.PolicyFromContract()
	if err != nil {
		t.Fatal(err)
	}
	doc, err := relayapi.GetSpec()
	if err != nil {
		t.Fatal(err)
	}
	type route struct{ method, path, pattern string }
	routes := map[string]route{}
	for path, item := range doc.Paths.Map() {
		for method, op := range item.Operations() {
			routes[strings.ToLower(op.OperationID)] = route{method, path, method + " /v0" + path}
		}
	}

	rank := map[string]staffauth.Tier{"viewer": staffauth.Viewer, "producer": staffauth.Producer, "show_editor": staffauth.Editor, "admin": staffauth.Admin}
	for _, opID := range catalogOps {
		rt, ok := routes[strings.ToLower(opID)]
		if !ok {
			t.Fatalf("operation %s is not in the contract", opID)
		}
		tier := policy[rt.pattern]
		t.Run(opID+" "+tier.String(), func(t *testing.T) {
			// Fresh resources per call: deleteEpisode really deletes, and a deleted episode resolves to no show.
			path := func() string {
				ep, rev := newEpisode()
				p := rt.path
				for k, v := range map[string]string{"{showId}": showA, "{seasonId}": season, "{episodeId}": ep, "{revisionId}": rev, "{personId}": person, "{topicId}": topic} {
					p = strings.ReplaceAll(p, k, v)
				}
				return p
			}
			if code := e.send("", rt.method, path(), "{}", nil).code; code != http.StatusUnauthorized {
				t.Errorf("no credentials = %d, want 401", code)
			}
			if code := e.send(stranger, rt.method, path(), "{}", nil).code; code != http.StatusForbidden {
				t.Errorf("signed in without a grant = %d, want 403", code)
			}
			for _, p := range personas {
				want := false
				switch {
				case p.name == "admin":
					want = true
				case tier == staffauth.Staff:
					want = true
				case tier == staffauth.Admin:
					want = false
				case strings.Contains(rt.path, "{personId}") || strings.Contains(rt.path, "{topicId}") || (!strings.Contains(rt.path, "{")):
					// Network-level resources and collections: the tier on any show is enough.
					want = rank[p.a] >= tier || rank[p.b] >= tier
				default:
					want = rank[p.a] >= tier // the resource is on showA
				}
				code := e.send(p.tok, rt.method, path(), "{}", nil).code
				if want && (code == http.StatusForbidden || code == http.StatusUnauthorized) {
					t.Errorf("%s (a=%q b=%q) was refused: %d", p.name, p.a, p.b, code)
				}
				if !want && code != http.StatusForbidden {
					t.Errorf("%s (a=%q b=%q) = %d, want 403", p.name, p.a, p.b, code)
				}
			}
		})
	}
}
