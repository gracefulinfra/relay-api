package catalog_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/gracefulinfra/relay-api/internal/platform/testdb"
)

func TestMain(m *testing.M) { testdb.Main(m) }

// The schema's own guarantees, exercised with raw SQL: they must hold for every code path and every SQL
// client, not just the service.

type fixture struct {
	pool          *pgxpool.Pool
	show, episode string
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	pool := testdb.New(t)
	ctx := t.Context()
	var f fixture
	f.pool = pool
	if err := pool.QueryRow(ctx, `
		INSERT INTO catalog.shows (network_id, slug, podcast_guid, title, author, language, categories, feed_url)
		SELECT id, 'main', gen_random_uuid(), 'Main', 'A', 'en', '[{"name":"Technology"}]', 'https://x.test/f.xml' FROM catalog.network
		RETURNING id`).Scan(&f.show); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `INSERT INTO catalog.episodes (show_id, guid) VALUES ($1, 'guid-1') RETURNING id`, f.show).Scan(&f.episode); err != nil {
		t.Fatal(err)
	}
	return f
}

func wantErr(t *testing.T, what string, err error, contains string) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: succeeded, want an error containing %q", what, contains)
	}
	if !strings.Contains(err.Error(), contains) {
		t.Fatalf("%s: error %q does not contain %q", what, err, contains)
	}
}

func exec(ctx context.Context, f fixture, sql string, args ...any) error {
	_, err := f.pool.Exec(ctx, sql, args...)
	return err
}

func TestEpisodeGUIDIsImmutable(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()

	wantErr(t, "update guid", exec(ctx, f, `UPDATE catalog.episodes SET guid = 'other' WHERE id = $1`, f.episode), "immutable")
	// Even a no-op-looking rewrite of a different case or with the same value but a changed show.
	wantErr(t, "update guid to uppercase", exec(ctx, f, `UPDATE catalog.episodes SET guid = upper(guid) WHERE id = $1`, f.episode), "immutable")
	wantErr(t, "bulk update", exec(ctx, f, `UPDATE catalog.episodes SET guid = guid || 'x'`), "immutable")
	if err := exec(ctx, f, `UPDATE catalog.episodes SET guid = guid WHERE id = $1`, f.episode); err != nil {
		t.Fatalf("setting the guid to itself should be allowed: %v", err)
	}
	if err := exec(ctx, f, `UPDATE catalog.episodes SET readiness = 'ready', version = version + 1 WHERE id = $1`, f.episode); err != nil {
		t.Fatalf("other columns stay editable: %v", err)
	}
	var guid string
	if err := f.pool.QueryRow(ctx, `SELECT guid FROM catalog.episodes WHERE id = $1`, f.episode).Scan(&guid); err != nil || guid != "guid-1" {
		t.Fatalf("guid = %q, %v", guid, err)
	}
}

func TestEpisodeShowIsImmutable(t *testing.T) {
	f := newFixture(t)
	var other string
	if err := f.pool.QueryRow(t.Context(), `
		INSERT INTO catalog.shows (network_id, slug, podcast_guid, title, author, language, categories, feed_url)
		SELECT id, 'second', gen_random_uuid(), 'Second', 'A', 'en', '[{"name":"News"}]', 'https://x.test/g.xml' FROM catalog.network
		RETURNING id`).Scan(&other); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "move episode", exec(t.Context(), f, `UPDATE catalog.episodes SET show_id = $2 WHERE id = $1`, f.episode, other), "immutable")
}

func TestImportedGUIDsAreOpaque(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	// ADR 0006 G4: kept byte for byte, so case, URLs and odd characters are all fine ...
	for _, g := range []string{"Guid-ABC", "https://old.example/ep?id=1&x=%20y", "tag:old.example,2019:42", strings.Repeat("g", 2048)} {
		if err := exec(ctx, f, `INSERT INTO catalog.episodes (show_id, guid, guid_origin) VALUES ($1, $2, 'imported')`, f.show, g); err != nil {
			t.Errorf("guid %.40q rejected: %v", g, err)
		}
	}
	// ... except empty, over-long, or with surrounding whitespace.
	for _, g := range []string{"", " lead", "trail ", strings.Repeat("g", 2049)} {
		if err := exec(ctx, f, `INSERT INTO catalog.episodes (show_id, guid, guid_origin) VALUES ($1, $2, 'imported')`, f.show, g); err == nil {
			t.Errorf("guid %.40q accepted", g)
		}
	}
	// G3: unique per show, not globally.
	wantErr(t, "duplicate in show", exec(ctx, f, `INSERT INTO catalog.episodes (show_id, guid) VALUES ($1, 'guid-1')`, f.show), "episodes_show_id_guid_key")
}

func TestDeletedEpisodeKeepsItsGUID(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	if err := exec(ctx, f, `DELETE FROM catalog.episodes WHERE id = $1`, f.episode); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM catalog.episode_tombstones WHERE show_id = $1 AND guid = 'guid-1' AND episode_id = $2`, f.show, f.episode).Scan(&n); err != nil || n != 1 {
		t.Fatalf("tombstones = %d, %v", n, err)
	}
	wantErr(t, "reuse the guid", exec(ctx, f, `INSERT INTO catalog.episodes (show_id, guid) VALUES ($1, 'guid-1')`, f.show), "never reused")
	wantErr(t, "edit a tombstone", exec(ctx, f, `UPDATE catalog.episode_tombstones SET guid = 'x'`), "append-only")
	wantErr(t, "remove a tombstone", exec(ctx, f, `DELETE FROM catalog.episode_tombstones`), "append-only")
}

func TestSlugHistory(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	history := func() []string {
		rows, err := f.pool.Query(ctx, `SELECT slug FROM catalog.slug_history WHERE kind = 'show' ORDER BY slug`)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var s string
			if err := rows.Scan(&s); err != nil {
				t.Fatal(err)
			}
			out = append(out, s)
		}
		return out
	}
	if err := exec(ctx, f, `UPDATE catalog.shows SET slug = 'renamed' WHERE id = $1`, f.show); err != nil {
		t.Fatal(err)
	}
	if got := history(); len(got) != 1 || got[0] != "main" {
		t.Fatalf("history = %v, want [main]", got)
	}
	// Another show cannot take the retired slug (its URL would redirect to the wrong show) ...
	wantErr(t, "take a retired slug", exec(ctx, f, `
		INSERT INTO catalog.shows (network_id, slug, podcast_guid, title, author, language, categories, feed_url)
		SELECT id, 'main', gen_random_uuid(), 'Impostor', 'A', 'en', '[{"name":"News"}]', 'https://x.test/h.xml' FROM catalog.network`), "cannot be reused")
	// ... but the same show can take it back, which removes it from the history.
	if err := exec(ctx, f, `UPDATE catalog.shows SET slug = 'main' WHERE id = $1`, f.show); err != nil {
		t.Fatal(err)
	}
	if got := history(); len(got) != 1 || got[0] != "renamed" {
		t.Fatalf("history = %v, want [renamed]", got)
	}
	// Kinds are independent: a person may use a slug a show once had.
	if err := exec(ctx, f, `INSERT INTO catalog.people (slug, display_name) VALUES ('renamed', 'Ren')`); err != nil {
		t.Fatalf("person with a show's retired slug: %v", err)
	}
}

func TestSeasonMustBelongToTheEpisodesShow(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	var otherShow, season string
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO catalog.shows (network_id, slug, podcast_guid, title, author, language, categories, feed_url)
		SELECT id, 'second', gen_random_uuid(), 'Second', 'A', 'en', '[{"name":"News"}]', 'https://x.test/g.xml' FROM catalog.network
		RETURNING id`).Scan(&otherShow); err != nil {
		t.Fatal(err)
	}
	if err := f.pool.QueryRow(ctx, `INSERT INTO catalog.seasons (show_id, number) VALUES ($1, 1) RETURNING id`, otherShow).Scan(&season); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "cross-show season", exec(ctx, f, `UPDATE catalog.episodes SET season_id = $2 WHERE id = $1`, f.episode, season), "foreign key")
}

func TestOneOpenRevisionPerEpisode(t *testing.T) {
	f := newFixture(t)
	ctx := t.Context()
	ins := `INSERT INTO catalog.episode_revisions (episode_id, number, kind, state, title) VALUES ($1, $2, 'initial', $3, 't')`
	if err := exec(ctx, f, ins, f.episode, 1, "draft"); err != nil {
		t.Fatal(err)
	}
	wantErr(t, "second open revision", exec(ctx, f, ins, f.episode, 2, "in_review"), "episode_revisions_one_open")
	if err := exec(ctx, f, `UPDATE catalog.episode_revisions SET state = 'discarded' WHERE episode_id = $1`, f.episode); err != nil {
		t.Fatal(err)
	}
	if err := exec(ctx, f, ins, f.episode, 2, "draft"); err != nil {
		t.Fatalf("a new draft after the first was discarded: %v", err)
	}
}

func TestNetworkIsASingleRow(t *testing.T) {
	f := newFixture(t)
	wantErr(t, "second network", exec(t.Context(), f, `INSERT INTO catalog.network (singleton, slug, name, default_language, site_url) VALUES (false, 'b', 'B', 'en', 'https://b.test')`), "network")
	wantErr(t, "retention below 30 days", exec(t.Context(), f, `UPDATE catalog.network SET retired_version_retention_days = 29`), "retired_version_retention_days")
}
