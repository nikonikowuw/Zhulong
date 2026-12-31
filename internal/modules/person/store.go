package person

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/person/internal/sqlcgen"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
	"github.com/nikonikowuw/Zhulong/internal/platform/idutil"
)

var (
	ErrNotFound = errors.New("person or face not found")
	// ErrDatabaseClosed is an alias of the shared sentinel: callers outside this
	// package keep the domain-specific name, but there is only one error value.
	ErrDatabaseClosed = database.ErrClosed
	ErrDuplicateID    = errors.New("person with this ID already exists")
	// ErrDuplicatePersonID reports a collision on the external business key, which is
	// distinct from ErrDuplicateID so callers can name the offending field.
	ErrDuplicatePersonID = errors.New("person with this person_id already exists")
	// ErrFaceLimitExceeded is returned when adding a face would exceed the per-person template limit.
	ErrFaceLimitExceeded = errors.New("face limit exceeded")
	// ErrNilPerson and ErrNilFace guard the write paths against a caller that forgot to
	// build the row. They are package sentinels so a caller can assert on them with
	// errors.Is instead of matching an error string built at the call site.
	ErrNilPerson = errors.New("person is nil")
	ErrNilFace   = errors.New("face is nil")
)

// Store handles SQLite persistence for the personnel and face gallery domain.
type Store struct {
	dbProvider database.SQLProvider
}

// NewStore creates a new Store instance.
func NewStore(dbProvider database.SQLProvider) *Store {
	return &Store{dbProvider: dbProvider}
}

func (s *Store) db() (*sql.DB, error) {
	if s.dbProvider == nil {
		return nil, ErrDatabaseClosed
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, ErrDatabaseClosed
	}
	return db, nil
}

// clampPagination applies the shared page bounds as a second line of defence
// for callers that reach the store without going through a handler.
//
// The bounds reference the httputil constants rather than restating 20/100 here:
// a local copy would silently drift the day one side changes.
func clampPagination(limit, offset int) (int, int) {
	switch {
	case limit <= 0:
		limit = httputil.DefaultPageSize
	case limit > httputil.MaxPageSize:
		limit = httputil.MaxPageSize
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func normalizeTimestamp(t, fallback time.Time) time.Time {
	if t.IsZero() {
		return fallback.UTC()
	}
	return t.UTC()
}

// CreatePerson inserts a new Person record. It reports ErrDuplicateID or
// ErrDuplicatePersonID instead of surfacing a raw UNIQUE constraint error.
func (s *Store) CreatePerson(ctx context.Context, p *Person) error {
	if p == nil {
		return ErrNilPerson
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	p.CreatedAt = normalizeTimestamp(p.CreatedAt, now)
	p.UpdatedAt = normalizeTimestamp(p.UpdatedAt, now)
	if p.Source == "" {
		p.Source = PersonSourceLocal
	}
	q := sqlcgen.New(db)
	affected, err := q.CreatePersonIgnore(ctx, sqlcgen.CreatePersonIgnoreParams{
		ID:            p.ID,
		PersonID:      toNullString(p.PersonID),
		Name:          p.Name,
		PrimaryFaceID: toNullString(p.PrimaryFaceID),
		CreatedAt:     p.CreatedAt,
		UpdatedAt:     p.UpdatedAt,
		Source:        p.Source,
		SourceName:    p.SourceName,
	})
	if err != nil {
		return fmt.Errorf("create person: %w", err)
	}
	if affected == 0 {
		existing, err := q.CountPersonsByID(ctx, p.ID)
		if err != nil {
			return fmt.Errorf("resolve person conflict: %w", err)
		}
		if existing > 0 {
			return ErrDuplicateID
		}
		return ErrDuplicatePersonID
	}
	return nil
}

// ListPersonIDs returns the external keys from the supplied candidates that already exist.
func (s *Store) ListPersonIDs(ctx context.Context, candidates []string) (map[string]struct{}, error) {
	if len(candidates) == 0 {
		return map[string]struct{}{}, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	args := make([]sql.NullString, len(candidates))
	for i, c := range candidates {
		args[i] = sql.NullString{String: c, Valid: true}
	}
	rows, err := sqlcgen.New(db).ListExistingPersonIDs(ctx, args)
	if err != nil {
		return nil, fmt.Errorf("list existing person ids: %w", err)
	}
	existing := make(map[string]struct{}, len(rows))
	for _, personID := range rows {
		if personID.Valid {
			existing[personID.String] = struct{}{}
		}
	}
	return existing, nil
}

// CreatePersonImport inserts valid rows in one transaction and returns uniqueness conflicts per row.
func (s *Store) CreatePersonImport(
	ctx context.Context,
	entries []personImportEntry,
) ([]personImportCreateResult, error) {
	results := make([]personImportCreateResult, 0, len(entries))
	if len(entries) == 0 {
		return results, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	err = database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		now := time.Now().UTC()
		for _, entry := range entries {
			affected, err := q.CreatePersonIgnore(ctx, sqlcgen.CreatePersonIgnoreParams{
				ID:         idutil.New(),
				PersonID:   toNullString(entry.personID),
				Name:       entry.name,
				CreatedAt:  now,
				UpdatedAt:  now,
				Source:     PersonSourceLocal,
				SourceName: "",
			})
			if err != nil {
				return fmt.Errorf("create imported person: %w", err)
			}
			if affected == 0 {
				if entry.personID == nil {
					return ErrDuplicateID
				}
				count, err := q.CountPersonsByExternalID(ctx, sql.NullString{String: *entry.personID, Valid: true})
				if err != nil {
					return fmt.Errorf("resolve imported person conflict: %w", err)
				}
				if count == 0 {
					return ErrDuplicateID
				}
				results = append(results, personImportCreateResult{line: entry.line, err: ErrDuplicatePersonID})
				continue
			}
			results = append(results, personImportCreateResult{line: entry.line})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("create person import: %w", err)
	}
	return results, nil
}

// GetPerson fetches a person by ID along with all associated Face template summaries.
func (s *Store) GetPerson(ctx context.Context, id string) (*Person, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	row, err := q.GetPersonByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p := mapPerson(row)
	faces, err := q.ListFaceSummariesByPersonID(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	p.Faces = mapFaceSummaries(faces)
	return &p, nil
}

// GetPersonMeta fetches a person's own row without preloading Faces.
func (s *Store) GetPersonMeta(ctx context.Context, id string) (*Person, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetPersonByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p := mapPerson(row)
	return &p, nil
}

// ListPersonsParams contains pagination and filtering options for ListPersons.
type ListPersonsParams struct {
	Limit      int
	Offset     int
	Search     string
	FaceStatus string
}

func buildPersonFilterSQL(search, faceStatus string) (string, []any) {
	var clauses []string
	var args []any

	if trimmed := strings.TrimSpace(search); trimmed != "" {
		likePattern := "%" + database.EscapeLike(trimmed) + "%"
		clauses = append(clauses, `name LIKE ? ESCAPE '\' OR (person_id IS NOT NULL AND person_id LIKE ? ESCAPE '\')`)
		args = append(args, likePattern, likePattern)
	}
	switch strings.ToLower(strings.TrimSpace(faceStatus)) {
	case "enrolled":
		clauses = append(clauses, "EXISTS (SELECT 1 FROM person_faces WHERE person_faces.person_id = persons.id)")
	case "missing":
		clauses = append(clauses, "NOT EXISTS (SELECT 1 FROM person_faces WHERE person_faces.person_id = persons.id)")
	}
	if len(clauses) == 0 {
		return "", nil
	}
	return " WHERE (" + strings.Join(clauses, ") AND (") + ")", args
}

// ListPersons returns paginated persons with associated Face template summaries, optionally filtered by keyword and faceStatus.
func (s *Store) ListPersons(ctx context.Context, params ListPersonsParams) ([]Person, int64, error) {
	db, err := s.db()
	if err != nil {
		return nil, 0, err
	}
	whereSQL, whereArgs := buildPersonFilterSQL(params.Search, params.FaceStatus)

	var total int64
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM persons"+whereSQL, whereArgs...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count persons: %w", err)
	}

	limit, offset := clampPagination(params.Limit, params.Offset)
	queryArgs := append(append([]any{}, whereArgs...), limit, offset)
	rows, err := db.QueryContext(ctx,
		"SELECT id, person_id, name, primary_face_id, created_at, updated_at, source, source_name FROM persons"+
			whereSQL+" ORDER BY created_at ASC, id ASC LIMIT ? OFFSET ?",
		queryArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	list := []Person{}
	ids := []string{}
	for rows.Next() {
		var row sqlcgen.Person
		if err := rows.Scan(
			&row.ID, &row.PersonID, &row.Name, &row.PrimaryFaceID,
			&row.CreatedAt, &row.UpdatedAt, &row.Source, &row.SourceName,
		); err != nil {
			return nil, 0, err
		}
		list = append(list, mapPerson(row))
		ids = append(ids, row.ID)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if len(ids) == 0 {
		return list, total, nil
	}

	summaries, err := sqlcgen.New(db).ListFaceSummariesByPersonIDs(ctx, ids)
	if err != nil {
		return nil, 0, err
	}
	byPerson := make(map[string][]Face, len(ids))
	for _, s := range summaries {
		byPerson[s.PersonID] = append(byPerson[s.PersonID], Face{
			ID:          s.ID,
			PersonRowID: s.PersonID,
			ImagePath:   s.ImagePath,
			CreatedAt:   s.CreatedAt,
		})
	}
	for i := range list {
		if f, ok := byPerson[list[i].ID]; ok {
			list[i].Faces = f
		}
	}
	return list, total, nil
}

// PersonManifestRow is one row of the photo-manifest CSV export: identity fields plus the
// number of templates already enrolled.
type PersonManifestRow struct {
	Name      string
	PersonID  *string
	FaceCount int
}

// ListAllPersonsForExport returns every person matching the filter, unpaginated, together
// with its enrolled-template count.
func (s *Store) ListAllPersonsForExport(ctx context.Context, search, faceStatus string) ([]PersonManifestRow, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	whereSQL, whereArgs := buildPersonFilterSQL(search, faceStatus)
	rows, err := db.QueryContext(ctx,
		"SELECT id, name, person_id FROM persons"+whereSQL+" ORDER BY created_at ASC, id ASC",
		whereArgs...,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	type exportPerson struct {
		id       string
		name     string
		personID *string
	}
	persons := []exportPerson{}
	ids := []string{}
	for rows.Next() {
		var (
			id       string
			name     string
			personID sql.NullString
		)
		if err := rows.Scan(&id, &name, &personID); err != nil {
			return nil, err
		}
		persons = append(persons, exportPerson{
			id:       id,
			name:     name,
			personID: fromNullString(personID),
		})
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(persons) == 0 {
		return []PersonManifestRow{}, nil
	}

	counts, err := faceCountsByPerson(ctx, sqlcgen.New(db), ids)
	if err != nil {
		return nil, err
	}

	out := make([]PersonManifestRow, 0, len(persons))
	for _, p := range persons {
		out = append(out, PersonManifestRow{
			Name:      p.name,
			PersonID:  p.personID,
			FaceCount: counts[p.id],
		})
	}
	return out, nil
}

// faceCountsByPerson reads template counts for the given person row ids in one grouped
// query. Chunking keeps the IN list below SQLite's default 32766 bound-parameter ceiling.
func faceCountsByPerson(ctx context.Context, q *sqlcgen.Queries, ids []string) (map[string]int, error) {
	const chunkSize = 500
	counts := make(map[string]int, len(ids))
	for start := 0; start < len(ids); start += chunkSize {
		end := min(start+chunkSize, len(ids))
		rows, err := q.CountFacesGroupedByPersonIDs(ctx, ids[start:end])
		if err != nil {
			return nil, fmt.Errorf("count faces by person: %w", err)
		}
		for _, row := range rows {
			counts[row.PersonID] = int(row.Total)
		}
	}
	return counts, nil
}

// ListPersonsForGallery returns one page of persons with every face template, feature
// vectors included.
func (s *Store) ListPersonsForGallery(ctx context.Context, limit, offset int) ([]Person, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = httputil.DefaultPageSize
	}
	if offset < 0 {
		offset = 0
	}
	q := sqlcgen.New(db)
	rows, err := q.ListPersonsForGallery(ctx, sqlcgen.ListPersonsForGalleryParams{
		Limit:  int64(limit),
		Offset: int64(offset),
	})
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return []Person{}, nil
	}
	list := make([]Person, len(rows))
	ids := make([]string, len(rows))
	for i, row := range rows {
		list[i] = mapPerson(row)
		ids[i] = row.ID
	}
	faces, err := q.ListFacesByPersonIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	byPerson := make(map[string][]Face, len(ids))
	for _, f := range faces {
		byPerson[f.PersonID] = append(byPerson[f.PersonID], mapFace(f))
	}
	for i := range list {
		if f, ok := byPerson[list[i].ID]; ok {
			list[i].Faces = f
		}
	}
	return list, nil
}

// UpdatePerson updates an existing person's mutable scalar columns.
func (s *Store) UpdatePerson(ctx context.Context, p *Person) error {
	if p == nil {
		return ErrNilPerson
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	q := sqlcgen.New(db)
	now := time.Now().UTC()

	var (
		affected int64
		execErr  error
	)
	if p.PersonID != nil && *p.PersonID != "" {
		affected, execErr = q.UpdatePersonNameAndBackfillExternalID(ctx, sqlcgen.UpdatePersonNameAndBackfillExternalIDParams{
			Name:      p.Name,
			UpdatedAt: now,
			PersonID:  sql.NullString{String: *p.PersonID, Valid: true},
			ID:        p.ID,
		})
	} else {
		affected, execErr = q.UpdatePersonName(ctx, sqlcgen.UpdatePersonNameParams{
			Name:      p.Name,
			UpdatedAt: now,
			ID:        p.ID,
		})
	}
	if execErr != nil {
		if p.PersonID != nil && *p.PersonID != "" && database.IsUniqueConstraintError(execErr) {
			owners, probeErr := q.CountOtherPersonsByExternalID(ctx, sqlcgen.CountOtherPersonsByExternalIDParams{
				PersonID: sql.NullString{String: *p.PersonID, Valid: true},
				ID:       p.ID,
			})
			if probeErr == nil && owners > 0 {
				return ErrDuplicatePersonID
			}
		}
		return execErr
	}
	if affected == 0 {
		return ErrNotFound
	}
	p.UpdatedAt = now
	return nil
}

// DeletePerson deletes a person and cascades deletion to all their face templates.
func (s *Store) DeletePerson(ctx context.Context, id string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	rows, err := sqlcgen.New(db).DeletePersonByID(ctx, id)
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// GetPersonByExternalID retrieves a person by their external business key (person_id),
// preloading their face template summaries.
func (s *Store) GetPersonByExternalID(ctx context.Context, externalID string) (*Person, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	row, err := q.GetPersonByExternalID(ctx, sql.NullString{String: externalID, Valid: true})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p := mapPerson(row)
	faces, err := q.ListFaceSummariesByPersonID(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	p.Faces = mapFaceSummaries(faces)
	return &p, nil
}

// GetPersonMetaByExternalID retrieves a person's row by external business key without preloading Faces.
func (s *Store) GetPersonMetaByExternalID(ctx context.Context, externalID string) (*Person, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetPersonByExternalID(ctx, sql.NullString{String: externalID, Valid: true})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	p := mapPerson(row)
	return &p, nil
}

func mapPerson(row sqlcgen.Person) Person {
	return Person{
		ID:            row.ID,
		PersonID:      fromNullString(row.PersonID),
		Name:          row.Name,
		PrimaryFaceID: fromNullString(row.PrimaryFaceID),
		CreatedAt:     row.CreatedAt,
		UpdatedAt:     row.UpdatedAt,
		Source:        row.Source,
		SourceName:    row.SourceName,
	}
}

func mapFace(row sqlcgen.PersonFace) Face {
	return Face{
		ID:             row.ID,
		PersonRowID:    row.PersonID,
		ImagePath:      row.ImagePath,
		StorageBackend: row.StorageBackend,
		FeatureVector:  row.FeatureVector,
		CreatedAt:      row.CreatedAt,
	}
}

func mapFaces(rows []sqlcgen.PersonFace) []Face {
	out := make([]Face, len(rows))
	for i, row := range rows {
		out[i] = mapFace(row)
	}
	return out
}

func mapFaceSummaries(rows []sqlcgen.ListFaceSummariesByPersonIDRow) []Face {
	if len(rows) == 0 {
		return nil
	}
	out := make([]Face, len(rows))
	for i, row := range rows {
		out[i] = Face{
			ID:          row.ID,
			PersonRowID: row.PersonID,
			ImagePath:   row.ImagePath,
			CreatedAt:   row.CreatedAt,
		}
	}
	return out
}

func toNullString(s *string) sql.NullString {
	if s == nil {
		return sql.NullString{}
	}
	return sql.NullString{String: *s, Valid: true}
}

func fromNullString(ns sql.NullString) *string {
	if !ns.Valid {
		return nil
	}
	v := ns.String
	return &v
}
