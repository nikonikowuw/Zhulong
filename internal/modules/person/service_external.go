package person

// External business-key provisioning operations used by the OpenAPI surface.

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/idutil"
)

// NormalizeExternalPersonID validates and trims an external person ID.
// It enforces 1-64 characters and rejects URI delimiters and control characters.
func NormalizeExternalPersonID(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 0 {
		return "", apperr.Invalid("PERSON_ID_REQUIRED", "person_id is required", nil)
	}
	if len(trimmed) > personExternalIDMaxLen {
		return "", apperr.Invalid("PERSON_ID_TOO_LONG", "person_id exceeds maximum length of 64 characters", nil)
	}
	for i := range len(trimmed) {
		b := trimmed[i]
		if b < 32 || b == 127 {
			return "", apperr.Invalid("PERSON_ID_INVALID_CHARS", "person_id cannot contain control characters", nil)
		}
		isURIDelimiter := b == '/' || b == '\\' || b == '?' || b == '#' || b == '%'
		if isURIDelimiter {
			return "", apperr.Invalid("PERSON_ID_INVALID_CHARS", "person_id cannot contain URI path or query delimiters", nil)
		}
	}
	return trimmed, nil
}

// UpsertPersonByExternalID provisions a person by their external business key.
// If the person exists, their name is updated (if changed) without touching source tracking.
// If the person does not exist, a new person is created with Source=API and SourceName=tokenName.
// Returns the person model, a boolean indicating whether a new row was created, and an error.
func (s *Service) UpsertPersonByExternalID(
	ctx context.Context,
	externalID, name, tokenName string,
) (*Person, bool, error) {
	normID, err := NormalizeExternalPersonID(externalID)
	if err != nil {
		return nil, false, err
	}
	trimmedName, err := normalizePersonName(name)
	if err != nil {
		return nil, false, err
	}

	p, err := s.store.GetPersonMetaByExternalID(ctx, normID)
	switch {
	case err == nil:
		updated, upErr := s.renameProvisionedPerson(ctx, p, trimmedName)
		return updated, false, upErr

	case errors.Is(err, ErrNotFound):
		now := time.Now().UTC()
		newPerson := &Person{
			ID:         idutil.New(),
			PersonID:   &normID,
			Name:       trimmedName,
			Source:     PersonSourceAPI,
			SourceName: strings.TrimSpace(tokenName),
			CreatedAt:  now,
			UpdatedAt:  now,
		}
		createErr := s.store.CreatePerson(ctx, newPerson)
		if createErr == nil {
			return newPerson, true, nil
		}
		// A concurrent provision of the same key may have won the insert: re-read and
		// fall back to the update path instead of reporting a spurious failure.
		if errors.Is(createErr, ErrDuplicatePersonID) {
			existing, getErr := s.store.GetPersonMetaByExternalID(ctx, normID)
			if getErr == nil {
				updated, upErr := s.renameProvisionedPerson(ctx, existing, trimmedName)
				return updated, false, upErr
			}
		}
		return nil, false, apperr.Internal("PERSON_CREATE_FAILED", "Failed to create person", createErr)

	default:
		return nil, false, apperr.Internal("DATABASE_ERROR", "Failed to query person", err)
	}
}

// renameProvisionedPerson brings an existing provisioned person's name in line with the
// caller's, reusing the ordinary update path so the gallery re-publish and the audit of
// a rename happen exactly once, wherever the rename came from.
//
// Both branches answer with the same projection: the update path reloads the person
// with its face summary, and the no-op path has to do the same or a repeated upsert
// would answer with an empty face list that the create path never returns.
func (s *Service) renameProvisionedPerson(ctx context.Context, p *Person, name string) (*Person, error) {
	if p.Name == name {
		return s.reloadPerson(ctx, p.ID, p)
	}
	return s.UpdatePerson(ctx, p.ID, UpdatePersonRequest{Name: &name})
}

// FaceEnrollment is the outcome of one enrollment: the stored template plus the two
// facts the caller cannot derive afterwards.
//
// IsPrimary is resolved by the transaction that inserted the row. Re-deriving it from a
// later read races with concurrent enrollments of the same person, and the loser of that
// race reports a primary face it did not get.
type FaceEnrollment struct {
	Face      *Face
	Replaced  bool
	IsPrimary bool
}

// AddFaceByExternalID enrolls a face for the person identified by externalID. When
// upload.Replace is set, all existing faces are atomically replaced with the new one.
func (s *Service) AddFaceByExternalID(
	ctx context.Context,
	externalID string,
	upload FaceUpload,
) (*FaceEnrollment, error) {
	normID, err := NormalizeExternalPersonID(externalID)
	if err != nil {
		return nil, err
	}
	personMeta, err := s.store.GetPersonMetaByExternalID(ctx, normID)
	if err != nil {
		return nil, personLookupError(err, "Failed to verify person")
	}

	face, objectKey, err := s.enrollFace(ctx, personMeta, upload)
	if err != nil {
		return nil, err
	}

	if upload.Replace {
		removed, err := s.store.ReplaceFaces(ctx, personMeta.ID, face)
		if err != nil {
			s.deleteFaceObject(ctx, objectKey)
			return nil, apperr.Internal("FACE_REPLACE_FAILED", "Failed to replace face templates", err)
		}

		for _, f := range removed {
			s.removeFaceFile(f.ImagePath)
		}

		// Atomic IPC notification: broadcast delete for externalID, followed by upsert for new face
		s.broadcastDelete(ctx, "", normID)
		s.broadcastUpsert(ctx, newGalleryItem(*face, normID, personMeta.Name))

		// ReplaceFaces rewrites primary_face_id to the replacement inside its transaction.
		return &FaceEnrollment{Face: face, Replaced: true, IsPrimary: true}, nil
	}

	// Normal append enrollment
	isPrimary, err := s.addFaceRowWithLimit(ctx, face, objectKey)
	if err != nil {
		return nil, faceEnrollError(err, personMeta.Name)
	}

	s.broadcastUpsert(ctx, newGalleryItem(*face, normID, personMeta.Name))
	return &FaceEnrollment{Face: face, Replaced: false, IsPrimary: isPrimary}, nil
}

// ClearFacesByExternalID deletes all enrolled faces for the given externalID.
func (s *Service) ClearFacesByExternalID(ctx context.Context, externalID string) (int, error) {
	normID, err := NormalizeExternalPersonID(externalID)
	if err != nil {
		return 0, err
	}
	personMeta, err := s.store.GetPersonMetaByExternalID(ctx, normID)
	if err != nil {
		return 0, personLookupError(err, "Failed to verify person")
	}

	removed, err := s.store.ClearFaces(ctx, personMeta.ID)
	if err != nil {
		return 0, apperr.Internal("FACE_CLEAR_FAILED", "Failed to clear faces", err)
	}

	for _, f := range removed {
		s.removeFaceFile(f.ImagePath)
	}
	if len(removed) > 0 {
		s.broadcastDelete(ctx, "", normID)
	}
	return len(removed), nil
}

// DeletePersonByExternalID deletes a person and all their faces using the external business key.
func (s *Service) DeletePersonByExternalID(ctx context.Context, externalID string) error {
	normID, err := NormalizeExternalPersonID(externalID)
	if err != nil {
		return err
	}
	personMeta, err := s.store.GetPersonMetaByExternalID(ctx, normID)
	if err != nil {
		return personLookupError(err, "Failed to verify person")
	}
	return s.DeletePerson(ctx, personMeta.ID)
}

// DeleteFaceByExternalID deletes a specific face template under the person identified by externalID.
func (s *Service) DeleteFaceByExternalID(ctx context.Context, externalID, faceID string) error {
	normID, err := NormalizeExternalPersonID(externalID)
	if err != nil {
		return err
	}
	personMeta, err := s.store.GetPersonMetaByExternalID(ctx, normID)
	if err != nil {
		return personLookupError(err, "Failed to verify person")
	}

	face, err := s.store.GetFace(ctx, faceID)
	if err != nil {
		return faceLookupError(err, "Failed to verify face")
	}
	if face.PersonRowID != personMeta.ID {
		return apperr.NotFound("FACE_NOT_FOUND", "Face does not belong to this person", nil)
	}

	return s.DeleteFace(ctx, personMeta.ID, faceID)
}

// SetPrimaryFaceByExternalID designates faceID as the primary face for the person identified by externalID.
func (s *Service) SetPrimaryFaceByExternalID(ctx context.Context, externalID, faceID string) (*Person, error) {
	normID, err := NormalizeExternalPersonID(externalID)
	if err != nil {
		return nil, err
	}
	personMeta, err := s.store.GetPersonMetaByExternalID(ctx, normID)
	if err != nil {
		return nil, personLookupError(err, "Failed to verify person")
	}

	face, err := s.store.GetFace(ctx, faceID)
	if err != nil {
		return nil, faceLookupError(err, "Failed to verify face")
	}
	if face.PersonRowID != personMeta.ID {
		return nil, apperr.NotFound("FACE_NOT_FOUND", "Face does not belong to this person", nil)
	}

	return s.SetPrimaryFace(ctx, personMeta.ID, faceID)
}

// GetPersonByExternalID retrieves a person and their faces by external business key.
func (s *Service) GetPersonByExternalID(ctx context.Context, externalID string) (*Person, error) {
	normID, err := NormalizeExternalPersonID(externalID)
	if err != nil {
		return nil, err
	}
	p, err := s.store.GetPersonByExternalID(ctx, normID)
	if err != nil {
		return nil, personLookupError(err, "Failed to get person")
	}
	return p, nil
}
