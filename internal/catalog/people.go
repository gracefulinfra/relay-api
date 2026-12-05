package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5"
	"github.com/oapi-codegen/nullable"

	"github.com/gracefulinfra/relay-api/internal/catalog/catalogdb"
	"github.com/gracefulinfra/relay-api/internal/platform/problem"
	relayapi "github.com/gracefulinfra/relay-contracts/gen/go/relayapi"
)

func toPerson(p catalogdb.CatalogPerson) relayapi.Person {
	var bio nullable.Nullable[relayapi.NotesDoc]
	if len(p.BioDoc) > 0 {
		var d relayapi.NotesDoc
		if json.Unmarshal(p.BioDoc, &d) == nil {
			bio = toNullable(d, true)
		} else {
			bio = toNullable(relayapi.NotesDoc{}, false)
		}
	} else {
		bio = toNullable(relayapi.NotesDoc{}, false)
	}
	return relayapi.Person{
		Id: p.ID, Slug: p.Slug, DisplayName: p.DisplayName, BioDoc: bio, Href: nullableText(p.Href),
		ImageAssetId: nullableUUID(p.ImageAssetID), CreatedAt: p.CreatedAt, UpdatedAt: p.UpdatedAt,
	}
}

func marshalNotes(d relayapi.NotesDoc) ([]byte, error) {
	if d.Type != relayapi.Doc {
		return nil, badRequest("a notes document must have type \"doc\"")
	}
	b, err := json.Marshal(d)
	if err != nil {
		return nil, badRequest("notes document is not valid")
	}
	if len(b) > 256<<10 {
		return nil, badRequest("notes document is too large")
	}
	return b, nil
}

// ListPeople implements listPeople.
func (s *Service) ListPeople(ctx context.Context, req relayapi.ListPeopleRequestObject) (relayapi.ListPeopleResponseObject, error) {
	after, err := afterID(req.Params.Cursor)
	if err != nil {
		return nil, err
	}
	limit := pageLimit(req.Params.Limit)
	q, _ := s.q(ctx)
	rows, err := q.ListPeople(ctx, catalogdb.ListPeopleParams{After: after, Q: text(req.Params.Q), MaxRows: int32(limit) + 1}) //nolint:gosec // limit <= 100
	if err != nil {
		return nil, fmt.Errorf("list people: %w", err)
	}
	rows, next := nextCursor(rows, limit, func(r catalogdb.CatalogPerson) any { return idCursor{r.ID} })
	out := relayapi.ListPeople200JSONResponse{Items: make([]relayapi.Person, 0, len(rows)), NextCursor: next}
	for _, r := range rows {
		out.Items = append(out.Items, toPerson(r))
	}
	return out, nil
}

// createPerson implements createPerson.
func (s *Service) createPerson(ctx context.Context, req relayapi.CreatePersonRequestObject) (relayapi.CreatePersonResponseObject, error) {
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	if err := validSlug(b.Slug); err != nil {
		return nil, err
	}
	if err := validText("displayName", b.DisplayName, 1, 200); err != nil {
		return nil, err
	}
	var bio []byte
	if b.BioDoc != nil {
		var err error
		if bio, err = marshalNotes(*b.BioDoc); err != nil {
			return nil, err
		}
	}
	if b.Href != nil {
		if err := validHTTPSURL("href", *b.Href); err != nil {
			return nil, err
		}
	}
	q, dbq := s.q(ctx)
	row, err := q.InsertPerson(ctx, catalogdb.InsertPersonParams{Slug: b.Slug, DisplayName: b.DisplayName, BioDoc: bio, Href: text(b.Href)})
	if err != nil {
		return nil, dbErr(err, "insert person")
	}
	if err := s.audit(ctx, dbq, "person.create", "person", row.ID, nil, map[string]any{"slug": row.Slug, "displayName": row.DisplayName}); err != nil {
		return nil, err
	}
	loc := "/v0/people/" + row.ID.String()
	return relayapi.CreatePerson201JSONResponse{Body: toPerson(row), Headers: relayapi.CreatePerson201ResponseHeaders{ETag: etag(row.Version), Location: &loc}}, nil
}

// GetPerson implements getPerson.
func (s *Service) GetPerson(ctx context.Context, req relayapi.GetPersonRequestObject) (relayapi.GetPersonResponseObject, error) {
	q, _ := s.q(ctx)
	row, err := found(q.GetPerson(ctx, req.PersonId))("person")
	if err != nil {
		return nil, err
	}
	return relayapi.GetPerson200JSONResponse{Body: toPerson(row), Headers: relayapi.GetPerson200ResponseHeaders{ETag: etag(row.Version)}}, nil
}

// updatePerson implements updatePerson.
func (s *Service) updatePerson(ctx context.Context, req relayapi.UpdatePersonRequestObject) (relayapi.UpdatePersonResponseObject, error) {
	want, err := expectedVersion(req.Params.IfMatch)
	if err != nil {
		return nil, err
	}
	b := req.Body
	if b == nil {
		return nil, badRequest("a body is required")
	}
	q, dbq := s.q(ctx)
	cur, err := found(q.GetPerson(ctx, req.PersonId))("person")
	if err != nil {
		return nil, err
	}
	if cur.Version != want {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	n := cur
	if b.Slug != nil {
		if err := validSlug(*b.Slug); err != nil {
			return nil, err
		}
		n.Slug = *b.Slug
	}
	if b.DisplayName != nil {
		if err := validText("displayName", *b.DisplayName, 1, 200); err != nil {
			return nil, err
		}
		n.DisplayName = *b.DisplayName
	}
	if b.BioDoc.IsSpecified() {
		n.BioDoc = nil
		if d, err := b.BioDoc.Get(); err == nil {
			if n.BioDoc, err = marshalNotes(d); err != nil {
				return nil, err
			}
		}
	}
	n.Href = nullText(b.Href, cur.Href)
	if n.Href.Valid {
		if err := validHTTPSURL("href", n.Href.String); err != nil {
			return nil, err
		}
	}
	n.ImageAssetID = nullUUID(b.ImageAssetId, cur.ImageAssetID)
	upd, err := q.UpdatePerson(ctx, catalogdb.UpdatePersonParams{
		ID: cur.ID, ExpectedVersion: want, Slug: n.Slug, DisplayName: n.DisplayName, BioDoc: n.BioDoc, Href: n.Href, ImageAssetID: n.ImageAssetID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, problem.Err(problem.PreconditionFailed())
	}
	if err != nil {
		return nil, dbErr(err, "update person")
	}
	before, after := map[string]any{}, map[string]any{}
	diff(before, after, "slug", cur.Slug, upd.Slug)
	diff(before, after, "displayName", cur.DisplayName, upd.DisplayName)
	if err := s.audit(ctx, dbq, "person.update", "person", upd.ID, before, after); err != nil {
		return nil, err
	}
	return relayapi.UpdatePerson200JSONResponse{Body: toPerson(upd), Headers: relayapi.UpdatePerson200ResponseHeaders{ETag: etag(upd.Version)}}, nil
}
