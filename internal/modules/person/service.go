package person

// Core person service construction, lifecycle, CRUD, and error helpers.

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/modules/asyncjob"
	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
	"github.com/nikonikowuw/Zhulong/internal/platform/idutil"
)

const (
	// MaxFaceImageBytes caps an uploaded enrollment photo.
	MaxFaceImageBytes = 10 * 1024 * 1024 // 10MB
	// MaxFacesPerPerson is the maximum number of enrolled face templates per person.
	MaxFacesPerPerson = 10
	// faceFeatureDim is the embedding width every face extractor must produce.
	// It is persisted as faceFeatureDim*4 Little-Endian bytes.
	faceFeatureDim = 512
	// personNameMaxLen mirrors the max=64 binding on the create/update payloads. It is
	// compared against rune counts, so a CJK name is measured the way the user sees it.
	personNameMaxLen = 64
	// personExternalIDMaxLen mirrors the max=64 binding on the external business key.
	personExternalIDMaxLen = 64
	// searchFaceBatchSize bounds how many feature vectors one 1:N search query loads.
	searchFaceBatchSize = 500
	// gallerySyncPageSize bounds how many persons (each with every feature vector) are
	// materialised per query during a cold-start gallery sync. The assembled item slice is
	// inherently whole — sharding needs all of it — but the database round trip does not
	// have to be, and on an edge box with tens of thousands of faces that is the difference
	// between one 40MB read and a stream of small ones.
	gallerySyncPageSize = 200
)

// allowedFaceImageExts lists the accepted enrollment photo file extensions.
var allowedFaceImageExts = map[string]struct{}{
	".jpg":  {},
	".jpeg": {},
	".png":  {},
	".webp": {},
}

// ErrNoFaceDetected is the sentinel a FaceFeatureExtractor returns when the image
// decodes but contains no detectable face. Extractors must wrap it so the service
// can answer 422 instead of reporting an infrastructure failure as a bad photo.
var ErrNoFaceDetected = errors.New("no face detected in image")

// ErrMultipleFaces is the sentinel a FaceFeatureExtractor returns when the image is
// valid but contains more than one candidate face. Enrollment/matching only accepts a
// single portrait: answering "which face did you mean" by picking the highest-scoring
// one would silently store the wrong person, so the service answers 422
// MULTIPLE_FACES_DETECTED and lets a human re-upload a cropped photo.
var ErrMultipleFaces = errors.New("multiple candidate faces in image")

// ErrUnsupportedImageFormat is the sentinel a FaceFeatureExtractor returns when the
// image bytes cannot be decoded at all (unsupported format or corrupted file). It is
// the caller's input that is at fault, so the service answers 400 rather than 500 —
// unlike a genuine extractor failure, which must never be blamed on the upload.
var ErrUnsupportedImageFormat = errors.New("unsupported image format")

// FaceFeatureExtractor abstracts single-shot facial feature embedding generation.
type FaceFeatureExtractor interface {
	ExtractFaceFeature(ctx context.Context, imageBytes []byte) ([]float32, error)
}

// GalleryNotifier notifies running algorithm runners of face gallery changes.
type GalleryNotifier interface {
	BroadcastUpsert(ctx context.Context, item GalleryItem) error
	BroadcastDelete(ctx context.Context, faceID, personID string) error
}

// RecognitionKeyBackfiller fills in the business-key snapshot of recognitions that
// were captured before their person had an external key.
//
// It exists because the person domain owns the binding while the record domain owns
// the rows: binding a key retroactively is a person decision, but only the record
// store may touch recognitions. Implemented by the record domain; nil disables it.
type RecognitionKeyBackfiller interface {
	BackfillPersonExternalID(ctx context.Context, personRowID, externalID string) (int64, error)
}

// Options carries deployment policy and the cross-domain collaborator that the person
// domain cannot construct itself. Both are captured at construction time.
type Options struct {
	// Extractor turns an enrollment photo into the embedding that is persisted with the
	// face row. Nil disables every path that needs features (enrollment and search) and
	// surfaces FEATURE_EXTRACTOR_UNAVAILABLE instead of a generic failure.
	Extractor FaceFeatureExtractor

	// GalleryNotifier publishes gallery changes to the running algorithm runners. Nil
	// means "no runner to notify": every broadcast becomes a no-op.
	GalleryNotifier GalleryNotifier

	// RequirePersonIDForEnrollment rejects face enrollment for a person that has no
	// external business key yet.
	//
	// Enable it once recognitions are reported to an external system: a face whose
	// owner has no business key can only ever produce an unreportable record, so the
	// refusal belongs at enrollment instead of surfacing later as a recognition nobody
	// can hand to the business system.
	RequirePersonIDForEnrollment bool

	// RecognitionKeyBackfiller backfills historical recognitions when a person's
	// business key is bound for the first time. Nil disables the backfill.
	RecognitionKeyBackfiller RecognitionKeyBackfiller

	// AsyncJobs is the system-wide background task runner.
	AsyncJobs AsyncJobSubmitter

	// FileStore provides unified object storage under the "faces" namespace.
	// When nil (e.g. unit tests), NewService constructs a LocalDriver rooted at facesDir.
	FileStore filestore.Store
}

// AsyncJobSubmitter abstracts job submission and lifecycle inspection against the system background task runner.
type AsyncJobSubmitter interface {
	SubmitJob(ctx context.Context, jobType string, metadataJSON string) (*asyncjob.Job, error)
	GetJob(ctx context.Context, id string) (*asyncjob.Job, error)
	ListJobs(ctx context.Context, jobType string, limit, offset int) ([]asyncjob.Job, int64, error)
	CancelJob(ctx context.Context, id string) error
}

// Service provides high-level business logic for personnel and face gallery.
type Service struct {
	store                        *Store
	extractor                    FaceFeatureExtractor
	galleryNotifier              GalleryNotifier
	keyBackfiller                RecognitionKeyBackfiller
	asyncJobs                    AsyncJobSubmitter
	fileStore                    filestore.Store
	facesDir                     string
	tempDir                      string
	logger                       *zap.Logger
	requirePersonIDForEnrollment bool
}

// NewService creates a Service instance. Every collaborator and policy flag is
// captured here and never swapped afterwards.
func NewService(store *Store, facesDir string, logger *zap.Logger, opts Options) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	tempDir := filepath.Join(filepath.Dir(facesDir), "tmp")
	fileStore := opts.FileStore
	if fileStore == nil {
		fileStore = filestore.NewLocalDriver(filestore.LocalConfig{
			NamespaceRoots: map[string]string{
				filestore.NamespaceFaces: facesDir,
			},
			Logger: logger,
		})
	}

	return &Service{
		store:                        store,
		extractor:                    opts.Extractor,
		galleryNotifier:              opts.GalleryNotifier,
		keyBackfiller:                opts.RecognitionKeyBackfiller,
		asyncJobs:                    opts.AsyncJobs,
		fileStore:                    fileStore,
		facesDir:                     facesDir,
		tempDir:                      tempDir,
		logger:                       logger.Named("person.service"),
		requirePersonIDForEnrollment: opts.RequirePersonIDForEnrollment,
	}
}

// Start prepares filesystem prerequisites and cleans up stale artifacts left by prior runs.
func (s *Service) Start(_ context.Context) error {
	if err := os.MkdirAll(s.tempDir, 0755); err != nil {
		s.logger.Warn("failed to create person service temp directory",
			zap.String("dir", s.tempDir),
			zap.Error(err),
		)
		return err
	}
	cleanStaleFaceImportDirs(s.tempDir, s.logger)
	return nil
}

func cleanStaleFaceImportDirs(tempDir string, logger *zap.Logger) {
	entries, err := os.ReadDir(tempDir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		if entry.IsDir() && strings.HasPrefix(entry.Name(), "face_import_") {
			fullPath := filepath.Join(tempDir, entry.Name())
			if err := os.RemoveAll(fullPath); err != nil && logger != nil {
				logger.Warn("failed to clean up stale face import directory", zap.String("path", fullPath), zap.Error(err))
			}
		}
	}
}

// normalizePersonName trims a display name and rejects the blank or over-long result.
//
// Every entry point that writes a person name goes through it, so the CSV import, the
// REST handler and the machine API cannot disagree about what a valid name is (they did:
// one path counted bytes, the others counted runes).
func normalizePersonName(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", apperr.Invalid("NAME_REQUIRED", "Name is required", nil)
	}
	if utf8.RuneCountInString(trimmed) > personNameMaxLen {
		return "", apperr.Invalid("NAME_TOO_LONG", "Name is too long", nil)
	}
	return trimmed, nil
}

// storeError converts a Store failure into the error the caller must return.
//
// notFoundCode/notFoundMessage describe the missing row, so callers keep naming the
// resource the user asked for; every other failure is a DATABASE_ERROR whose text is
// only ever seen in the server log. It exists because the same five-line mapping was
// repeated at every store call in this file, and a mapping that is copied is a mapping
// that drifts.
func storeError(
	err error,
	notFoundCode string,
	notFoundMessage string,
	operation string,
) error {
	if errors.Is(err, ErrNotFound) {
		return apperr.NotFound(notFoundCode, notFoundMessage, err)
	}
	return apperr.Internal("DATABASE_ERROR", operation, err)
}

// personLookupError maps a failed person lookup, the most common store failure in
// this service.
func personLookupError(err error, operation string) error {
	return storeError(
		err,
		"PERSON_NOT_FOUND",
		"Person not found",
		operation,
	)
}

// faceLookupError maps a failed face lookup.
func faceLookupError(err error, operation string) error {
	return storeError(
		err,
		"FACE_NOT_FOUND",
		"Face not found",
		operation,
	)
}

// CreatePerson creates a new person profile.
func (s *Service) CreatePerson(ctx context.Context, req CreatePersonRequest) (*Person, error) {
	name, err := normalizePersonName(req.Name)
	if err != nil {
		return nil, err
	}

	var personID *string
	if req.PersonID != nil {
		if trimmed := strings.TrimSpace(*req.PersonID); trimmed != "" {
			personID = &trimmed
		}
	}

	p := &Person{
		ID:         idutil.New(),
		PersonID:   personID,
		Name:       name,
		Source:     PersonSourceLocal,
		SourceName: "",
	}

	if err := s.store.CreatePerson(ctx, p); err != nil {
		if errors.Is(err, ErrDuplicateID) {
			return nil, apperr.Conflict("PERSON_ALREADY_EXISTS", "Person already exists", err)
		}
		if errors.Is(err, ErrDuplicatePersonID) {
			return nil, apperr.Conflict("PERSON_ID_ALREADY_EXISTS", "Person with this personId already exists", err)
		}
		return nil, apperr.Internal("PERSON_CREATE_FAILED", "Failed to create person", err)
	}

	return p, nil
}

// GetPerson returns a person by ID.
func (s *Service) GetPerson(ctx context.Context, id string) (*Person, error) {
	p, err := s.store.GetPerson(ctx, id)
	if err != nil {
		return nil, personLookupError(err, "Failed to get person")
	}
	return p, nil
}

// ListPersons returns one page of person profiles plus the total row count.
func (s *Service) ListPersons(ctx context.Context, params ListPersonsParams) ([]Person, int64, error) {
	list, total, err := s.store.ListPersons(ctx, params)
	if err != nil {
		return nil, 0, apperr.Internal("DATABASE_ERROR", "Failed to list persons", err)
	}
	return list, total, nil
}

// UpdatePerson updates an existing person's metadata.
func (s *Service) UpdatePerson(ctx context.Context, id string, req UpdatePersonRequest) (*Person, error) {
	p, err := s.store.GetPersonMeta(ctx, id)
	if err != nil {
		return nil, personLookupError(err, "Failed to get person")
	}

	var nameChanged bool
	var personIDChanged bool

	// person_id is the business key external systems correlate on. If not yet assigned (nil or empty),
	// it can be bound. Once assigned, attempts to change it are rejected with PERSON_ID_IMMUTABLE.
	if req.PersonID != nil {
		trimmed := strings.TrimSpace(*req.PersonID)
		switch {
		case p.PersonID == nil || *p.PersonID == "":
			if trimmed != "" {
				p.PersonID = &trimmed
				personIDChanged = true
			}
		case trimmed != *p.PersonID:
			return nil, apperr.Conflict("PERSON_ID_IMMUTABLE", "personId cannot be changed", nil)
		}
	}
	if req.Name != nil {
		name, err := normalizePersonName(*req.Name)
		if err != nil {
			return nil, err
		}
		if name != p.Name {
			p.Name = name
			nameChanged = true
		}
	}

	// A payload that repeats the stored values is not an update: writing it would
	// bump updated_at and re-broadcast the whole gallery entry of a person whose
	// identity did not change.
	if !nameChanged && !personIDChanged {
		return s.reloadPerson(ctx, id, p)
	}

	if err := s.store.UpdatePerson(ctx, p); err != nil {
		switch {
		case errors.Is(err, ErrDuplicatePersonID):
			return nil, apperr.Conflict("PERSON_ID_ALREADY_EXISTS", "Person with this personId already exists", err)
		default:
			return nil, personLookupError(err, "Failed to update person")
		}
	}

	// Binding the business key also retro-fills the identity snapshot of records that
	// were captured while the person had none, so they become reportable too.
	if personIDChanged {
		s.backfillRecognitionKeys(ctx, p)
	}

	// The gallery keys faces by personId and personName, so both must be re-published
	// whenever either changes.
	s.publishPersonFaces(ctx, p)

	return s.reloadPerson(ctx, id, p)
}

// reloadPerson re-reads a person with the face summary preloaded, so every write path
// answers with the same projection GET returns.
//
// A reload failure is logged rather than returned: the caller's write is already
// committed, and reporting an error would describe work that did happen as failed.
func (s *Service) reloadPerson(ctx context.Context, id string, fallback *Person) (*Person, error) {
	p, err := s.store.GetPerson(ctx, id)
	if err != nil {
		s.logger.Warn("failed to reload person after update", zap.String("person_id", id), zap.Error(err))
		return fallback, nil
	}
	return p, nil
}

// backfillRecognitionKeys asks the record domain to stamp the business key onto every
// recognition of this person that was captured before the key existed. A failure is
// logged and swallowed: the binding itself is committed and stays valid.
func (s *Service) backfillRecognitionKeys(ctx context.Context, p *Person) {
	if s.keyBackfiller == nil || p.PersonID == nil || *p.PersonID == "" {
		return
	}
	n, err := s.keyBackfiller.BackfillPersonExternalID(ctx, p.ID, *p.PersonID)
	if err != nil {
		s.logger.Warn("failed to backfill recognition business keys",
			zap.String("person_id", p.ID),
			zap.String("external_person_id", *p.PersonID),
			zap.Error(err))
		return
	}
	if n > 0 {
		s.logger.Info("backfilled recognition business keys",
			zap.String("person_id", p.ID),
			zap.Int64("rows", n))
	}
}

// publishPersonFaces re-broadcasts every face of a person to the algorithm runner
// so its gallery picks up a renamed or re-keyed person.
func (s *Service) publishPersonFaces(ctx context.Context, p *Person) {
	if s.galleryNotifier == nil {
		return
	}
	faces, err := s.store.ListFacesByPerson(ctx, p.ID)
	if err != nil {
		s.logger.Warn("failed to list faces for gallery re-publish", zap.String("person_id", p.ID), zap.Error(err))
		return
	}
	var personID string
	if p.PersonID != nil {
		personID = *p.PersonID
	}
	for _, f := range faces {
		s.broadcastUpsert(ctx, newGalleryItem(f, personID, p.Name))
	}
}

// SetPrimaryFace updates a person's primary face pointer. The person and the face
// are resolved separately so a missing person, a missing face and a face owned by
// someone else are reported as the distinct conditions they are.
func (s *Service) SetPrimaryFace(ctx context.Context, id, faceID string) (*Person, error) {
	faceID = strings.TrimSpace(faceID)
	if faceID == "" {
		return nil, apperr.Invalid("FACE_ID_REQUIRED", "Face ID is required", nil)
	}

	if _, err := s.store.GetPersonMeta(ctx, id); err != nil {
		return nil, personLookupError(err, "Failed to verify person")
	}

	face, err := s.store.GetFace(ctx, faceID)
	if err != nil {
		return nil, faceLookupError(err, "Failed to load face")
	}
	if face.PersonRowID != id {
		return nil, apperr.Invalid("INVALID_FACE_OWNER", "Face does not belong to this person", nil)
	}

	if err := s.store.SetPrimaryFace(ctx, id, faceID); err != nil {
		return nil, personLookupError(err, "Failed to set primary face")
	}

	// Reload so the caller sees the pointer as persisted, not the pre-update copy.
	p, err := s.store.GetPerson(ctx, id)
	if err != nil {
		return nil, personLookupError(err, "Failed to reload person")
	}
	return p, nil
}

// DeletePerson deletes a person and their faces.
func (s *Service) DeletePerson(ctx context.Context, id string) error {
	p, err := s.store.GetPerson(ctx, id)
	if err != nil {
		return personLookupError(err, "Failed to verify person")
	}

	// GetPerson preloads the face rows, so the enrolled photos are known without a
	// second query and the broadcast below can name each face individually.
	faces := p.Faces

	if err := s.store.DeletePerson(ctx, id); err != nil {
		return personLookupError(err, "Failed to delete person")
	}

	for _, f := range faces {
		s.removeFaceFile(f.ImagePath)
		s.broadcastDelete(ctx, f.ID, "")
	}
	if p.PersonID != nil && *p.PersonID != "" {
		s.broadcastDelete(ctx, "", *p.PersonID)
	}

	return nil
}
