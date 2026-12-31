package person

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/person/internal/sqlcgen"
)

const defaultStorageBackend = "local"

func normalizeStorageBackend(backend string) string {
	if backend == "" {
		return defaultStorageBackend
	}
	return backend
}

// AddFace inserts a new Face template for a person. If the person has no primary
// face assigned, the new face is automatically designated as primary.
func (s *Store) AddFace(ctx context.Context, face *Face) error {
	if face == nil {
		return ErrNilFace
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	face.CreatedAt = normalizeTimestamp(face.CreatedAt, time.Now())
	face.StorageBackend = normalizeStorageBackend(face.StorageBackend)

	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		if err := q.CreateFace(ctx, sqlcgen.CreateFaceParams{
			ID:             face.ID,
			PersonID:       face.PersonRowID,
			ImagePath:      face.ImagePath,
			FeatureVector:  face.FeatureVector,
			CreatedAt:      face.CreatedAt,
			StorageBackend: face.StorageBackend,
		}); err != nil {
			return fmt.Errorf("create face template: %w", err)
		}

		p, err := q.GetPersonByID(ctx, face.PersonRowID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		if !p.PrimaryFaceID.Valid || p.PrimaryFaceID.String == "" {
			if err := q.UpdatePersonPrimaryFace(ctx, sqlcgen.UpdatePersonPrimaryFaceParams{
				PrimaryFaceID: sql.NullString{String: face.ID, Valid: true},
				UpdatedAt:     time.Now().UTC(),
				ID:            face.PersonRowID,
			}); err != nil {
				return err
			}
		}
		return nil
	})
}

// AddFaceWithLimit inserts a new Face template for a person inside a transaction,
// checking that the current face count has not reached or exceeded limit.
func (s *Store) AddFaceWithLimit(ctx context.Context, face *Face, limit int) (bool, error) {
	if face == nil {
		return false, ErrNilFace
	}
	db, err := s.db()
	if err != nil {
		return false, err
	}
	face.CreatedAt = normalizeTimestamp(face.CreatedAt, time.Now())
	face.StorageBackend = normalizeStorageBackend(face.StorageBackend)

	var isPrimary bool
	err = database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		p, err := q.GetPersonByID(ctx, face.PersonRowID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		if limit > 0 {
			count, err := q.CountFacesByPerson(ctx, face.PersonRowID)
			if err != nil {
				return err
			}
			if int(count) >= limit {
				return ErrFaceLimitExceeded
			}
		}

		if err := q.CreateFace(ctx, sqlcgen.CreateFaceParams{
			ID:             face.ID,
			PersonID:       face.PersonRowID,
			ImagePath:      face.ImagePath,
			FeatureVector:  face.FeatureVector,
			CreatedAt:      face.CreatedAt,
			StorageBackend: face.StorageBackend,
		}); err != nil {
			return fmt.Errorf("create face template: %w", err)
		}

		if !p.PrimaryFaceID.Valid || p.PrimaryFaceID.String == "" {
			if err := q.UpdatePersonPrimaryFace(ctx, sqlcgen.UpdatePersonPrimaryFaceParams{
				PrimaryFaceID: sql.NullString{String: face.ID, Valid: true},
				UpdatedAt:     time.Now().UTC(),
				ID:            face.PersonRowID,
			}); err != nil {
				return err
			}
			isPrimary = true
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return isPrimary, nil
}

// ReplaceFaces atomically replaces all existing face templates of a person with a single new face.
func (s *Store) ReplaceFaces(ctx context.Context, personRowID string, face *Face) ([]Face, error) {
	if face == nil {
		return nil, ErrNilFace
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	face.CreatedAt = normalizeTimestamp(face.CreatedAt, time.Now())
	face.StorageBackend = normalizeStorageBackend(face.StorageBackend)

	removed := []Face{}
	err = database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		if _, err := q.GetPersonByID(ctx, personRowID); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}

		existingRows, err := q.ListFacesByPerson(ctx, personRowID)
		if err != nil {
			return err
		}
		removed = mapFaces(existingRows)

		if len(removed) > 0 {
			if err := q.DeleteFacesByPerson(ctx, personRowID); err != nil {
				return err
			}
		}

		face.PersonRowID = personRowID
		if err := q.CreateFace(ctx, sqlcgen.CreateFaceParams{
			ID:             face.ID,
			PersonID:       face.PersonRowID,
			ImagePath:      face.ImagePath,
			FeatureVector:  face.FeatureVector,
			CreatedAt:      face.CreatedAt,
			StorageBackend: face.StorageBackend,
		}); err != nil {
			return fmt.Errorf("create replacement face: %w", err)
		}

		return q.UpdatePersonPrimaryFace(ctx, sqlcgen.UpdatePersonPrimaryFaceParams{
			PrimaryFaceID: sql.NullString{String: face.ID, Valid: true},
			UpdatedAt:     time.Now().UTC(),
			ID:            personRowID,
		})
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}

// ClearFaces deletes all face templates associated with personRowID and clears the primary_face_id pointer.
func (s *Store) ClearFaces(ctx context.Context, personRowID string) ([]Face, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}

	removed := []Face{}
	err = database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		if _, err := q.GetPersonByID(ctx, personRowID); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}

		existingRows, err := q.ListFacesByPerson(ctx, personRowID)
		if err != nil {
			return err
		}
		removed = mapFaces(existingRows)

		if len(removed) > 0 {
			if err := q.DeleteFacesByPerson(ctx, personRowID); err != nil {
				return err
			}
		}

		return q.UpdatePersonPrimaryFace(ctx, sqlcgen.UpdatePersonPrimaryFaceParams{
			PrimaryFaceID: sql.NullString{},
			UpdatedAt:     time.Now().UTC(),
			ID:            personRowID,
		})
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}

// GetFace fetches a face template by ID.
func (s *Store) GetFace(ctx context.Context, id string) (*Face, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetFaceByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	f := mapFace(row)
	return &f, nil
}

// ListFacesByPerson returns all face templates registered for a person.
func (s *Store) ListFacesByPerson(ctx context.Context, personID string) ([]Face, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListFacesByPerson(ctx, personID)
	if err != nil {
		return nil, err
	}
	return mapFaces(rows), nil
}

// ListFacesByPersonPaged returns one page of a person's face templates together with the total count.
func (s *Store) ListFacesByPersonPaged(
	ctx context.Context,
	personID string,
	limit, offset int,
) ([]Face, int64, error) {
	db, err := s.db()
	if err != nil {
		return nil, 0, err
	}
	q := sqlcgen.New(db)
	total, err := q.CountFacesByPerson(ctx, personID)
	if err != nil {
		return nil, 0, fmt.Errorf("count faces: %w", err)
	}

	limit, offset = clampPagination(limit, offset)
	rows, err := q.ListFacesByPersonPaged(ctx, sqlcgen.ListFacesByPersonPagedParams{
		PersonID: personID,
		Limit:    int64(limit),
		Offset:   int64(offset),
	})
	if err != nil {
		return nil, 0, err
	}
	return mapFaces(rows), total, nil
}

// SearchFaceItem is the database projection loaded for 1:N face feature search.
type SearchFaceItem struct {
	FaceID           string
	PersonRowID      string
	PersonExternalID *string
	PersonName       string
	FeatureVector    []byte
}

// ListSearchFaceItems retrieves all enrolled face templates along with their owner's metadata.
func (s *Store) ListSearchFaceItems(ctx context.Context) ([]SearchFaceItem, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListSearchFaceItems(ctx)
	if err != nil {
		return nil, fmt.Errorf("list search face items: %w", err)
	}
	items := make([]SearchFaceItem, len(rows))
	for i, r := range rows {
		items[i] = SearchFaceItem{
			FaceID:           r.FaceID,
			PersonRowID:      r.PersonRowID,
			PersonExternalID: fromNullString(r.PersonExternalID),
			PersonName:       r.PersonName,
			FeatureVector:    r.FeatureVector,
		}
	}
	return items, nil
}

// ListSearchFaceItemsPaged retrieves a paged chunk of enrolled face templates.
func (s *Store) ListSearchFaceItemsPaged(ctx context.Context, limit, offset int) ([]SearchFaceItem, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListSearchFaceItemsPaged(ctx, sqlcgen.ListSearchFaceItemsPagedParams{
		Limit:  int64(limit),
		Offset: int64(offset),
	})
	if err != nil {
		return nil, fmt.Errorf("list search face items paged: %w", err)
	}
	items := make([]SearchFaceItem, len(rows))
	for i, r := range rows {
		items[i] = SearchFaceItem{
			FaceID:           r.FaceID,
			PersonRowID:      r.PersonRowID,
			PersonExternalID: fromNullString(r.PersonExternalID),
			PersonName:       r.PersonName,
			FeatureVector:    r.FeatureVector,
		}
	}
	return items, nil
}

// FaceReextractTarget holds the metadata needed to re-extract features from an
// already-enrolled face photo on disk without loading old feature vectors.
type FaceReextractTarget struct {
	FaceID           string
	PersonRowID      string
	PersonExternalID *string
	PersonName       string
	ImagePath        string
}

// ListFacesForReextract returns enrolled face targets for feature re-extraction.
func (s *Store) ListFacesForReextract(ctx context.Context, personIDs []string) ([]FaceReextractTarget, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)

	if len(personIDs) == 0 {
		rows, err := q.ListAllFacesForReextract(ctx)
		if err != nil {
			return nil, fmt.Errorf("list faces for reextract: %w", err)
		}
		items := make([]FaceReextractTarget, len(rows))
		for i, r := range rows {
			items[i] = FaceReextractTarget{
				FaceID:           r.FaceID,
				PersonRowID:      r.PersonRowID,
				PersonExternalID: fromNullString(r.PersonExternalID),
				PersonName:       r.PersonName,
				ImagePath:        r.ImagePath,
			}
		}
		return items, nil
	}

	const chunkSize = 500
	items := []FaceReextractTarget{}
	for start := 0; start < len(personIDs); start += chunkSize {
		end := min(start+chunkSize, len(personIDs))
		rows, err := q.ListFacesForReextractByPersonIDs(ctx, personIDs[start:end])
		if err != nil {
			return nil, fmt.Errorf("list faces for reextract by person ids: %w", err)
		}
		for _, r := range rows {
			items = append(items, FaceReextractTarget{
				FaceID:           r.FaceID,
				PersonRowID:      r.PersonRowID,
				PersonExternalID: fromNullString(r.PersonExternalID),
				PersonName:       r.PersonName,
				ImagePath:        r.ImagePath,
			})
		}
	}
	return items, nil
}

// UpdateFaceFeature replaces only the stored feature_vector for an existing face row.
func (s *Store) UpdateFaceFeature(ctx context.Context, faceID string, featureVector []byte) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	affected, err := sqlcgen.New(db).UpdateFaceFeature(ctx, sqlcgen.UpdateFaceFeatureParams{
		FeatureVector: featureVector,
		ID:            faceID,
	})
	if err != nil {
		return fmt.Errorf("update face feature: %w", err)
	}
	if affected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteFace deletes a specific face template, scoped to its owning person.
func (s *Store) DeleteFace(ctx context.Context, personID, id string) error {
	db, err := s.db()
	if err != nil {
		return err
	}

	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		p, err := q.GetPersonByID(ctx, personID)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}

		rows, err := q.DeleteFaceByIDAndPerson(ctx, sqlcgen.DeleteFaceByIDAndPersonParams{
			ID:       id,
			PersonID: personID,
		})
		if err != nil {
			return err
		}
		if rows == 0 {
			return ErrNotFound
		}

		if p.PrimaryFaceID.Valid && p.PrimaryFaceID.String == id {
			nextFace, err := q.GetEarliestFaceByPerson(ctx, personID)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return q.UpdatePersonPrimaryFace(ctx, sqlcgen.UpdatePersonPrimaryFaceParams{
					PrimaryFaceID: sql.NullString{},
					UpdatedAt:     time.Now().UTC(),
					ID:            personID,
				})
			case err != nil:
				return err
			default:
				return q.UpdatePersonPrimaryFace(ctx, sqlcgen.UpdatePersonPrimaryFaceParams{
					PrimaryFaceID: sql.NullString{String: nextFace.ID, Valid: true},
					UpdatedAt:     time.Now().UTC(),
					ID:            personID,
				})
			}
		}
		return nil
	})
}

// SetPrimaryFace points a person's primary_face_id at one of their own faces.
func (s *Store) SetPrimaryFace(ctx context.Context, personID, faceID string) error {
	db, err := s.db()
	if err != nil {
		return err
	}

	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		if _, err := q.GetPersonByID(ctx, personID); errors.Is(err, sql.ErrNoRows) {
			return ErrNotFound
		} else if err != nil {
			return err
		}

		count, err := q.CountFaceByIDAndPerson(ctx, sqlcgen.CountFaceByIDAndPersonParams{
			ID:       faceID,
			PersonID: personID,
		})
		if err != nil {
			return err
		}
		if count == 0 {
			return ErrNotFound
		}

		return q.UpdatePersonPrimaryFace(ctx, sqlcgen.UpdatePersonPrimaryFaceParams{
			PrimaryFaceID: sql.NullString{String: faceID, Valid: true},
			UpdatedAt:     time.Now().UTC(),
			ID:            personID,
		})
	})
}

// ListLocalFaces returns face templates whose image files are still marked as local.
func (s *Store) ListLocalFaces(ctx context.Context) ([]Face, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListLocalFaces(ctx)
	if err != nil {
		return nil, fmt.Errorf("query local person_faces: %w", err)
	}
	out := make([]Face, len(rows))
	for i, r := range rows {
		out[i] = Face{ID: r.ID, ImagePath: r.ImagePath}
	}
	return out, nil
}

// MarkFaceMigrated transitions a local face template row to the remote backend.
func (s *Store) MarkFaceMigrated(ctx context.Context, id, backend string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	return sqlcgen.New(db).MarkFaceMigrated(ctx, sqlcgen.MarkFaceMigratedParams{
		StorageBackend: backend,
		ID:             id,
	})
}

// GalleryFaceRef projects the enrolled face and owning person metadata needed
// by perception record ingestion without exposing person's tables directly.
type GalleryFaceRef struct {
	ImagePath        string
	PersonRowID      string
	PersonExternalID string
	PersonName       string
}

// ResolveGalleryFaces maps runner-reported face IDs onto their owning person.
func (s *Store) ResolveGalleryFaces(ctx context.Context, faceIDs []string) (map[string]GalleryFaceRef, error) {
	refs := make(map[string]GalleryFaceRef, len(faceIDs))
	if len(faceIDs) == 0 {
		return refs, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	unique := make([]string, 0, len(faceIDs))
	seen := make(map[string]struct{}, len(faceIDs))
	for _, id := range faceIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	if len(unique) == 0 {
		return refs, nil
	}

	rows, err := sqlcgen.New(db).ResolveGalleryFaces(ctx, unique)
	if err != nil {
		return nil, fmt.Errorf("resolve gallery faces: %w", err)
	}
	for _, r := range rows {
		ref := GalleryFaceRef{
			ImagePath:   r.ImagePath,
			PersonRowID: r.PersonRowID,
			PersonName:  r.PersonName,
		}
		if r.PersonExternalID.Valid {
			ref.PersonExternalID = r.PersonExternalID.String
		}
		refs[r.FaceID] = ref
	}
	return refs, nil
}
