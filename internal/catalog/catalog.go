// Package catalog owns the network, shows, seasons, episodes and their revisions, people, and topics
// (P1-03). Staff users and show role grants live in platform/access; rights records and chapter sets
// arrive with their own slices (P1-08, P1-09).
//
// It owns the PostgreSQL schema `catalog` and nothing else: other modules reach its data only through
// the read models in readmodel.go, never through its tables (conventions, architecture rule 3).
//
// Writes are optimistic: every mutable row has a version, the ETag is that version, and a write names the
// version it read in If-Match. A stale write matches no row and answers 412. Every mutation writes its
// audit event in the request transaction.
package catalog

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/oapi-codegen/nullable"

	"github.com/gracefulinfra/relay-api/internal/catalog/catalogdb"
	"github.com/gracefulinfra/relay-api/internal/platform/audit"
	"github.com/gracefulinfra/relay-api/internal/platform/auth"
	"github.com/gracefulinfra/relay-api/internal/platform/db"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
)

const defaultLimit, maxLimit = 25, 100

// Grants answers which shows a staff user holds a grant on. platform/access implements it; the catalog
// never reads the grants table itself.
type Grants interface {
	GrantedShowIDs(ctx context.Context, staffUserID uuid.UUID) ([]uuid.UUID, error)
}

// Service implements the catalog operations of the contract and the read models other modules use.
type Service struct {
	Pool   *pgxpool.Pool
	Grants Grants
}

func (s *Service) q(ctx context.Context) (*catalogdb.Queries, db.Queryer) {
	dbq := db.Querier(ctx, s.Pool)
	return catalogdb.New(dbq), dbq
}

func actorID(ctx context.Context) (uuid.UUID, error) {
	a, ok := auth.ActorFrom(ctx)
	if !ok {
		return uuid.Nil, problem.Err(problem.Unauthorized())
	}
	id, err := uuid.Parse(a.ID)
	if err != nil {
		return uuid.Nil, problem.Err(problem.Unauthorized())
	}
	return id, nil
}

func (s *Service) audit(ctx context.Context, dbq db.Queryer, action, resource string, id uuid.UUID, before, after map[string]any) error {
	actor, err := actorID(ctx)
	if err != nil {
		return err
	}
	return audit.Write(ctx, dbq, audit.Event{Actor: actor, Action: action, ResourceType: resource, ResourceID: id.String(), Before: before, After: after})
}

// etag is the strong validator for a row at version v.
func etag(v int64) *string {
	e := `"` + strconv.FormatInt(v, 10) + `"`
	return &e
}

// expectedVersion parses If-Match. A missing header is 428; one that is not an ETag this API issued is
// 412, because it cannot match.
func expectedVersion(h *string) (int64, error) {
	if h == nil || strings.TrimSpace(*h) == "" {
		return 0, problem.Err(problem.PreconditionRequired())
	}
	v, err := strconv.ParseInt(strings.Trim(strings.TrimPrefix(strings.TrimSpace(*h), "W/"), `"`), 10, 64)
	if err != nil || v < 1 {
		return 0, problem.Err(problem.PreconditionFailed())
	}
	return v, nil
}

var (
	slugRE = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)
	langRE = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z0-9]{2,8})*$`)
)

func badRequest(format string, a ...any) error {
	return problem.Err(problem.BadRequest(fmt.Sprintf(format, a...)))
}

func notFound(what string) error { return problem.Err(problem.NotFound("No such " + what + ".")) }

func validSlug(s string) error {
	if len(s) < 1 || len(s) > 100 || !slugRE.MatchString(s) {
		return badRequest("slug must be 1-100 characters of lowercase letters, digits and single hyphens")
	}
	return nil
}

func validText(field, v string, minLen, maxLen int) error {
	if n := len([]rune(v)); n < minLen || n > maxLen {
		return badRequest("%s must be %d-%d characters", field, minLen, maxLen)
	}
	return nil
}

func validLanguage(v string) error {
	if !langRE.MatchString(v) {
		return badRequest("language must be a BCP 47 language tag")
	}
	return nil
}

func validHTTPSURL(field, v string) error {
	if !strings.HasPrefix(v, "https://") || len(v) > 2048 || strings.ContainsAny(v, " \t\r\n") {
		return badRequest("%s must be an https:// URL", field)
	}
	return nil
}

// dbErr maps the database's constraint errors to problems. The constraints are the source of truth; the
// checks above exist for friendlier messages.
func dbErr(err error, op string) error {
	var pe *pgconn.PgError
	if errors.As(err, &pe) {
		switch pe.Code {
		case "23505":
			return problem.Err(problem.Conflict("That value is already in use (" + constraintLabel(pe) + ")."))
		case "23514":
			return badRequest("a value is out of range (%s)", constraintLabel(pe))
		case "23503":
			return problem.Err(problem.Conflict("The record is referenced by, or refers to, something that does not allow this (" + constraintLabel(pe) + ")."))
		case "23000":
			return problem.Err(problem.Conflict(pe.Message))
		}
	}
	return fmt.Errorf("%s: %w", op, err)
}

func constraintLabel(pe *pgconn.PgError) string {
	if pe.ConstraintName != "" {
		return pe.ConstraintName
	}
	return pe.Message
}

// cursor encoding: opaque base64url JSON. Callers define the struct.
func encodeCursor(v any) string {
	b, _ := json.Marshal(v)
	return base64.RawURLEncoding.EncodeToString(b)
}

func decodeCursor(c *string, v any) (present bool, err error) {
	if c == nil || *c == "" {
		return false, nil
	}
	raw, derr := base64.RawURLEncoding.DecodeString(*c)
	if derr != nil || json.Unmarshal(raw, v) != nil {
		return false, badRequest("cursor is not valid")
	}
	return true, nil
}

func pageLimit(limit *int) int {
	if limit == nil {
		return defaultLimit
	}
	return min(max(*limit, 1), maxLimit)
}

func nextCursor[T any](rows []T, limit int, key func(T) any) ([]T, nullable.Nullable[string]) {
	next := nullable.NewNullNullable[string]()
	if len(rows) > limit {
		rows = rows[:limit]
		next = nullable.NewNullableWithValue(encodeCursor(key(rows[limit-1])))
	}
	return rows, next
}

type idCursor struct {
	ID uuid.UUID `json:"id"`
}

func afterID(c *string) (uuid.NullUUID, error) {
	var cur idCursor
	ok, err := decodeCursor(c, &cur)
	if err != nil || !ok {
		return uuid.NullUUID{}, err
	}
	return uuid.NullUUID{UUID: cur.ID, Valid: true}, nil
}

func text(s *string) pgtype.Text {
	if s == nil {
		return pgtype.Text{}
	}
	return pgtype.Text{String: *s, Valid: true}
}

func nullText(n nullable.Nullable[string], cur pgtype.Text) pgtype.Text {
	if !n.IsSpecified() {
		return cur
	}
	if n.IsNull() {
		return pgtype.Text{}
	}
	v, _ := n.Get()
	return pgtype.Text{String: v, Valid: true}
}

func nullUUID(n nullable.Nullable[uuid.UUID], cur uuid.NullUUID) uuid.NullUUID {
	if !n.IsSpecified() {
		return cur
	}
	if n.IsNull() {
		return uuid.NullUUID{}
	}
	v, _ := n.Get()
	return uuid.NullUUID{UUID: v, Valid: true}
}

func toNullable[T any](v T, valid bool) nullable.Nullable[T] {
	if !valid {
		return nullable.NewNullNullable[T]()
	}
	return nullable.NewNullableWithValue(v)
}

func nullableText(t pgtype.Text) nullable.Nullable[string] { return toNullable(t.String, t.Valid) }

func nullableUUID(u uuid.NullUUID) nullable.Nullable[uuid.UUID] { return toNullable(u.UUID, u.Valid) }

func nullableTime(t *time.Time) nullable.Nullable[time.Time] {
	if t == nil {
		return nullable.NewNullNullable[time.Time]()
	}
	return nullable.NewNullableWithValue(*t)
}

// found maps a query's "no rows" to 404: found(q.GetShow(ctx, id))("show").
func found[T any](v T, err error) func(what string) (T, error) {
	return func(what string) (T, error) {
		var zero T
		if errors.Is(err, pgx.ErrNoRows) {
			return zero, notFound(what)
		}
		if err != nil {
			return zero, fmt.Errorf("get %s: %w", what, err)
		}
		return v, nil
	}
}
