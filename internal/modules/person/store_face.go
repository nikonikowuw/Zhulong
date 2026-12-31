package person

import (
	"context"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"
)

// AddFace inserts a new Face template for a person. If the person has no primary
// face assigned, the new face is automatically designated as primary.
// Note: callers that enforce maximum enrollment limits should use AddFaceWithLimit.
func (s *Store) AddFace(ctx context.Context, face *Face) error {
	if face == nil {
		return ErrNilFace
	}
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	face.CreatedAt = normalizeTimestamp(face.CreatedAt, time.Now())

	return db.Transaction(func(tx *gorm.DB) error {
		if err := gorm.G[Face](tx).Create(ctx, face); err != nil {
			return fmt.Errorf("create face template: %w", err)
		}

		// Proactively assign as primary face if person currently has none.
		p, err := gorm.G[Person](tx).Where("id = ?", face.PersonRowID).First(ctx)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}
		if p.PrimaryFaceID == nil || *p.PrimaryFaceID == "" {
			now := time.Now().UTC()
			if err := tx.Model(&Person{}).Where("id = ?", face.PersonRowID).Updates(map[string]any{
				"primary_face_id": face.ID,
				"updated_at":      now,
			}).Error; err != nil {
				return err
			}
		}
		return nil
	})
}

// AddFaceWithLimit inserts a new Face template for a person inside a transaction,
// checking that the current face count has not reached or exceeded limit.
//
// It also reports whether the inserted row became the person's primary face. That
// decision is made by the same transaction that inserts the row, so the answer is the
// one the database committed; callers must not re-derive it from a later read, which
// can observe a different primary face when two enrollments race.
func (s *Store) AddFaceWithLimit(ctx context.Context, face *Face, limit int) (bool, error) {
	if face == nil {
		return false, ErrNilFace
	}
	db, err := s.db(ctx)
	if err != nil {
		return false, err
	}
	face.CreatedAt = normalizeTimestamp(face.CreatedAt, time.Now())

	var isPrimary bool
	err = db.Transaction(func(tx *gorm.DB) error {
		p, err := gorm.G[Person](tx).Where("id = ?", face.PersonRowID).First(ctx)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}

		if limit > 0 {
			var count int64
			if err := tx.Model(&Face{}).Where("person_id = ?", face.PersonRowID).Count(&count).Error; err != nil {
				return err
			}
			if int(count) >= limit {
				return ErrFaceLimitExceeded
			}
		}

		if err := gorm.G[Face](tx).Create(ctx, face); err != nil {
			return fmt.Errorf("create face template: %w", err)
		}

		if p.PrimaryFaceID == nil || *p.PrimaryFaceID == "" {
			now := time.Now().UTC()
			if err := tx.Model(&Person{}).Where("id = ?", face.PersonRowID).Updates(map[string]any{
				"primary_face_id": face.ID,
				"updated_at":      now,
			}).Error; err != nil {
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

// ReplaceFaces atomically replaces all existing face templates of a person with a single new face,
// setting the person's primary_face_id to the new face, so the replacement is always
// primary once this returns nil.
// It returns the list of removed Face records so callers can clean up the corresponding files on disk.
func (s *Store) ReplaceFaces(ctx context.Context, personRowID string, face *Face) ([]Face, error) {
	if face == nil {
		return nil, ErrNilFace
	}
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	face.CreatedAt = normalizeTimestamp(face.CreatedAt, time.Now())

	removed := []Face{}
	err = db.Transaction(func(tx *gorm.DB) error {
		_, err := gorm.G[Person](tx).Where("id = ?", personRowID).First(ctx)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}

		if err := tx.Model(&Face{}).Where("person_id = ?", personRowID).Find(&removed).Error; err != nil {
			return err
		}

		if len(removed) > 0 {
			if err := tx.Where("person_id = ?", personRowID).Delete(&Face{}).Error; err != nil {
				return err
			}
		}

		face.PersonRowID = personRowID
		if err := gorm.G[Face](tx).Create(ctx, face); err != nil {
			return fmt.Errorf("create replacement face: %w", err)
		}

		now := time.Now().UTC()
		if err := tx.Model(&Person{}).Where("id = ?", personRowID).Updates(map[string]any{
			"primary_face_id": face.ID,
			"updated_at":      now,
		}).Error; err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}

// ClearFaces deletes all face templates associated with personRowID and clears the primary_face_id pointer.
// It returns the list of removed Face records for caller disk cleanup.
func (s *Store) ClearFaces(ctx context.Context, personRowID string) ([]Face, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}

	removed := []Face{}
	err = db.Transaction(func(tx *gorm.DB) error {
		_, err := gorm.G[Person](tx).Where("id = ?", personRowID).First(ctx)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}

		if err := tx.Model(&Face{}).Where("person_id = ?", personRowID).Find(&removed).Error; err != nil {
			return err
		}

		if len(removed) > 0 {
			if err := tx.Where("person_id = ?", personRowID).Delete(&Face{}).Error; err != nil {
				return err
			}
		}

		now := time.Now().UTC()
		return tx.Model(&Person{}).Where("id = ?", personRowID).Updates(map[string]any{
			"primary_face_id": nil,
			"updated_at":      now,
		}).Error
	})
	if err != nil {
		return nil, err
	}
	return removed, nil
}

// GetFace fetches a face template by ID.
func (s *Store) GetFace(ctx context.Context, id string) (*Face, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	f, err := gorm.G[Face](db).Where("id = ?", id).First(ctx)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	return &f, nil
}

// ListFacesByPerson returns all face templates registered for a person.
func (s *Store) ListFacesByPerson(ctx context.Context, personID string) ([]Face, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	list, err := gorm.G[Face](db).Where("person_id = ?", personID).Order("created_at ASC, id ASC").Find(ctx)
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []Face{}
	}
	return list, nil
}

// ListFacesByPersonPaged returns one page of a person's face templates together
// with the total count.
func (s *Store) ListFacesByPersonPaged(
	ctx context.Context,
	personID string,
	limit, offset int,
) ([]Face, int64, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, 0, err
	}

	total, err := gorm.G[Face](db).Where("person_id = ?", personID).Count(ctx, "*")
	if err != nil {
		return nil, 0, fmt.Errorf("count faces: %w", err)
	}

	limit, offset = clampPagination(limit, offset)

	list, err := gorm.G[Face](db).
		Where("person_id = ?", personID).
		Order("created_at ASC, id ASC").
		Limit(limit).
		Offset(offset).
		Find(ctx)
	if err != nil {
		return nil, 0, err
	}
	if list == nil {
		list = []Face{}
	}
	return list, total, nil
}

// SearchFaceItem is the database projection loaded for 1:N face feature search.
// It joins person_faces with persons to obtain template and owner metadata in a single pass.
// image_path is deliberately excluded so internal filesystem paths are never read into search memory.
type SearchFaceItem struct {
	FaceID           string  `gorm:"column:face_id"`
	PersonRowID      string  `gorm:"column:person_row_id"`
	PersonExternalID *string `gorm:"column:person_external_id"`
	PersonName       string  `gorm:"column:person_name"`
	FeatureVector    []byte  `gorm:"column:feature_vector"`
}

const searchFaceColumns = "f.id AS face_id, " +
	"f.person_id AS person_row_id, " +
	"p.person_id AS person_external_id, " +
	"p.name AS person_name, " +
	"f.feature_vector AS feature_vector"

// searchFaceQuery is the shared projection behind both 1:N search readers: it joins
// person_faces with persons so a candidate arrives with its template and owner
// metadata in a single pass.
func searchFaceQuery(db *gorm.DB) *gorm.DB {
	return db.Table("person_faces f").
		Select(searchFaceColumns).
		Joins("INNER JOIN persons p ON f.person_id = p.id")
}

// ListSearchFaceItems retrieves all enrolled face templates along with their owner's
// identifiers and names for in-memory 1:N similarity search.
func (s *Store) ListSearchFaceItems(ctx context.Context) ([]SearchFaceItem, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	var items []SearchFaceItem
	if err := searchFaceQuery(db).Find(&items).Error; err != nil {
		return nil, fmt.Errorf("list search face items: %w", err)
	}
	if items == nil {
		items = []SearchFaceItem{}
	}
	return items, nil
}

// ListSearchFaceItemsPaged retrieves a paged chunk of enrolled face templates
// to bound memory overhead during 1:N similarity search.
func (s *Store) ListSearchFaceItemsPaged(ctx context.Context, limit, offset int) ([]SearchFaceItem, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	var items []SearchFaceItem
	err = searchFaceQuery(db).
		Order("f.created_at ASC, f.id ASC").
		Limit(limit).
		Offset(offset).
		Find(&items).Error
	if err != nil {
		return nil, fmt.Errorf("list search face items paged: %w", err)
	}
	if items == nil {
		items = []SearchFaceItem{}
	}
	return items, nil
}

// FaceReextractTarget holds the metadata needed to re-extract features from an
// already-enrolled face photo on disk without loading old feature vectors.
type FaceReextractTarget struct {
	FaceID           string  `gorm:"column:face_id"`
	PersonRowID      string  `gorm:"column:person_row_id"`
	PersonExternalID *string `gorm:"column:person_external_id"`
	PersonName       string  `gorm:"column:person_name"`
	ImagePath        string  `gorm:"column:image_path"`
}

const reextractTargetColumns = "f.id AS face_id, " +
	"f.person_id AS person_row_id, " +
	"p.person_id AS person_external_id, " +
	"p.name AS person_name, " +
	"f.image_path AS image_path"

// ListFacesForReextract returns enrolled face targets for feature re-extraction.
// When personIDs is non-empty, only faces belonging to those person row IDs are
// returned; otherwise all enrolled faces in the gallery are returned.
func (s *Store) ListFacesForReextract(ctx context.Context, personIDs []string) ([]FaceReextractTarget, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}

	if len(personIDs) == 0 {
		var items []FaceReextractTarget
		err = db.Table("person_faces f").
			Select(reextractTargetColumns).
			Joins("INNER JOIN persons p ON f.person_id = p.id").
			Order("f.created_at ASC, f.id ASC").
			Find(&items).Error
		if err != nil {
			return nil, fmt.Errorf("list faces for reextract: %w", err)
		}
		if items == nil {
			items = []FaceReextractTarget{}
		}
		return items, nil
	}

	const chunkSize = 500
	items := []FaceReextractTarget{}
	for start := 0; start < len(personIDs); start += chunkSize {
		end := min(start+chunkSize, len(personIDs))
		var chunk []FaceReextractTarget
		err = db.Table("person_faces f").
			Select(reextractTargetColumns).
			Joins("INNER JOIN persons p ON f.person_id = p.id").
			Where("f.person_id IN ?", personIDs[start:end]).
			Order("f.created_at ASC, f.id ASC").
			Find(&chunk).Error
		if err != nil {
			return nil, fmt.Errorf("list faces for reextract by person ids: %w", err)
		}
		items = append(items, chunk...)
	}
	return items, nil
}

// UpdateFaceFeature replaces only the stored feature_vector for an existing face row,
// preserving its ID, image_path, created_at, and any primary_face_id reference.
func (s *Store) UpdateFaceFeature(ctx context.Context, faceID string, featureVector []byte) error {
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	res := db.Model(&Face{}).
		Where("id = ?", faceID).
		Update("feature_vector", featureVector)
	if res.Error != nil {
		return fmt.Errorf("update face feature: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteFace deletes a specific face template, scoped to its owning person so
// that a face cannot be removed through another person's path segment.
// If the deleted face was the person's primary face, the earliest remaining
// face is automatically promoted to primary, or primary_face_id is cleared if none remain.
func (s *Store) DeleteFace(ctx context.Context, personID, id string) error {
	db, err := s.db(ctx)
	if err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		p, err := gorm.G[Person](tx).Where("id = ?", personID).First(ctx)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}

		rows, err := gorm.G[Face](tx).Where("id = ? AND person_id = ?", id, personID).Delete(ctx)
		if err != nil {
			return err
		}
		if rows == 0 {
			return ErrNotFound
		}

		// If the deleted face was the primary face, promote the next available or clear it.
		if p.PrimaryFaceID != nil && *p.PrimaryFaceID == id {
			now := time.Now().UTC()
			nextFace, err := gorm.G[Face](tx).Where("person_id = ?", personID).Order("created_at ASC, id ASC").First(ctx)
			switch {
			case errors.Is(err, gorm.ErrRecordNotFound):
				// No more faces remain
				if err := tx.Model(&Person{}).Where("id = ?", personID).Updates(map[string]any{
					"primary_face_id": nil,
					"updated_at":      now,
				}).Error; err != nil {
					return err
				}
			case err != nil:
				return err
			default:
				// Promote earliest remaining face
				if err := tx.Model(&Person{}).Where("id = ?", personID).Updates(map[string]any{
					"primary_face_id": nextFace.ID,
					"updated_at":      now,
				}).Error; err != nil {
					return err
				}
			}
		}
		return nil
	})
}

// SetPrimaryFace points a person's primary_face_id at one of their own faces.
//
// The face must exist and belong to personID; callers that need to tell "person
// missing" apart from "face missing" resolve those separately first (see
// Service.SetPrimaryFace). Clearing the pointer is not a supported transition:
// the pointer is maintained by AddFace and DeleteFace as the person's face set
// changes.
func (s *Store) SetPrimaryFace(ctx context.Context, personID, faceID string) error {
	db, err := s.db(ctx)
	if err != nil {
		return err
	}

	return db.Transaction(func(tx *gorm.DB) error {
		_, err := gorm.G[Person](tx).Where("id = ?", personID).First(ctx)
		if err != nil {
			if errors.Is(err, gorm.ErrRecordNotFound) {
				return ErrNotFound
			}
			return err
		}

		count, err := gorm.G[Face](tx).Where("id = ? AND person_id = ?", faceID, personID).Count(ctx, "*")
		if err != nil {
			return err
		}
		if count == 0 {
			return ErrNotFound
		}

		return tx.Model(&Person{}).Where("id = ?", personID).Updates(map[string]any{
			"primary_face_id": faceID,
			"updated_at":      time.Now().UTC(),
		}).Error
	})
}

func (s *Store) ListLocalFaces(ctx context.Context) ([]Face, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := gorm.G[Face](db).
		Select("id", "image_path").
		Where("storage_backend = ?", "local").
		Order("created_at ASC, id ASC").
		Find(ctx)
	if err != nil {
		return nil, fmt.Errorf("query local person_faces: %w", err)
	}
	return rows, nil
}

// MarkFaceMigrated transitions a local face template row to the remote backend.
func (s *Store) MarkFaceMigrated(ctx context.Context, id, backend string) error {
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	return db.Model(&Face{}).
		Where("id = ? AND storage_backend = ?", id, "local").
		Update("storage_backend", backend).Error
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
// Missing face IDs are silently omitted from the returned map.
func (s *Store) ResolveGalleryFaces(ctx context.Context, faceIDs []string) (map[string]GalleryFaceRef, error) {
	refs := make(map[string]GalleryFaceRef, len(faceIDs))
	if len(faceIDs) == 0 {
		return refs, nil
	}
	db, err := s.db(ctx)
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

	type row struct {
		FaceID           string
		ImagePath        string
		PersonRowID      string
		PersonExternalID *string
		PersonName       string
	}
	var rows []row
	if err := db.Table("person_faces AS f").
		Select("f.id AS face_id, f.image_path, f.person_id AS person_row_id, "+
			"p.person_id AS person_external_id, p.name AS person_name").
		Joins("JOIN persons AS p ON p.id = f.person_id").
		Where("f.id IN ?", unique).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("resolve gallery faces: %w", err)
	}

	for _, r := range rows {
		ref := GalleryFaceRef{
			ImagePath:   r.ImagePath,
			PersonRowID: r.PersonRowID,
			PersonName:  r.PersonName,
		}
		if r.PersonExternalID != nil {
			ref.PersonExternalID = *r.PersonExternalID
		}
		refs[r.FaceID] = ref
	}
	return refs, nil
}
