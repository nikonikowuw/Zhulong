package person

// Face photo storage, enrollment, deletion, image serving, image search, and gallery sync.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"mime/multipart"
	"net/http"
	"path/filepath"
	"sort"
	"strings"

	"go.uber.org/zap"
	_ "golang.org/x/image/webp"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
	"github.com/nikonikowuw/Zhulong/internal/platform/idutil"
)

// removeFaceFile deletes an enrolled photo from disk. The database row is already
// gone by the time this runs, so a failure leaves an orphaned file rather than a
// dangling record: it is logged, not returned.
//
// The removal goes through an os.Root handle for the same reason reads do: a symlink
// planted inside the faces directory must not be able to steer the delete elsewhere.
// os.Remove only unlinks the link itself, but keeping every filesystem operation on the
// same containment path removes the need to reason about which ones are safe.
func (s *Service) removeFaceFile(imagePath string) {
	if imagePath == "" {
		return
	}
	key, err := s.faceObjectKey(imagePath)
	if err != nil {
		s.logger.Warn(
			"skipped deletion of face file outside faces namespace",
			zap.String("path", imagePath),
			zap.Error(err),
		)
		return
	}
	if err := s.fileStore.Delete(context.Background(), key); err != nil && !filestore.IsNotFound(err) {
		s.logger.Warn("failed to delete face file", zap.String("key", key), zap.Error(err))
	}
}

func (s *Service) storageBackend() string {
	if s.fileStore == nil {
		return filestore.BackendLocal
	}
	return s.fileStore.Backend()
}

func (s *Service) faceObjectKey(imagePath string) (string, error) {
	rel, err := s.faceStorageName(imagePath)
	if err != nil {
		return "", err
	}
	slashRel := strings.TrimPrefix(filepath.ToSlash(rel), "/")
	if !strings.HasPrefix(slashRel, filestore.NamespaceFaces+"/") {
		slashRel = filestore.NamespaceFaces + "/" + slashRel
	}
	return slashRel, nil
}

func (s *Service) putFaceObject(ctx context.Context, fileName string, data []byte) (string, error) {
	key, err := s.faceObjectKey(fileName)
	if err != nil {
		return "", err
	}
	opts := filestore.PutOptions{
		Size:        int64(len(data)),
		ContentType: filestore.ContentTypeForKey(key),
		Mode:        0o644,
	}
	putErr := s.fileStore.Put(
		ctx,
		key,
		bytes.NewReader(data),
		opts,
	)
	if putErr != nil {
		return "", putErr
	}
	return key, nil
}

func (s *Service) deleteFaceObject(ctx context.Context, key string) {
	if key == "" || s.fileStore == nil {
		return
	}
	if err := s.fileStore.Delete(ctx, key); err != nil && !filestore.IsNotFound(err) {
		s.logger.Warn("failed to clean up face object", zap.String("key", key), zap.Error(err))
	}
}

// broadcastUpsert publishes one gallery change to the algorithm runner.
//
// A failed broadcast is logged and swallowed deliberately: the enrollment is
// already committed locally, so failing the request would report an error for
// work that did happen. The runner keeps its gallery in memory, so a dropped
// update leaves that process matching against a stale snapshot until the next
// spawn: nothing re-sends the gallery to an already connected runner, and the
// cold-start sync is what repairs it.
func (s *Service) broadcastUpsert(ctx context.Context, item GalleryItem) {
	if s.galleryNotifier == nil {
		return
	}
	if err := s.galleryNotifier.BroadcastUpsert(ctx, item); err != nil {
		s.logger.Warn("failed to broadcast gallery upsert",
			zap.String("face_id", item.FaceID),
			zap.String("person_id", item.PersonID),
			zap.Error(err))
	}
}

// broadcastDelete publishes a gallery removal. An empty faceID removes every face
// of personID; an empty personID removes the single face named by faceID.
func (s *Service) broadcastDelete(ctx context.Context, faceID, personID string) {
	if s.galleryNotifier == nil {
		return
	}
	if err := s.galleryNotifier.BroadcastDelete(ctx, faceID, personID); err != nil {
		s.logger.Warn("failed to broadcast gallery delete",
			zap.String("face_id", faceID),
			zap.String("person_id", personID),
			zap.Error(err))
	}
}

// newGalleryItem builds the IPC gallery entry for an enrolled face. It is the one
// place that assembles the payload, so the cold-start snapshot and the
// incremental upsert can never drift apart.
func newGalleryItem(f Face, personID, personName string) GalleryItem {
	var features []float32
	if len(f.FeatureVector) > 0 {
		features = bytesToFloat32(f.FeatureVector)
	}
	return GalleryItem{
		FaceID:     f.ID,
		PersonID:   personID,
		PersonName: personName,
		ImagePath:  f.ImagePath,
		Features:   features,
	}
}

// faceStorageName validates a stored image_path and returns it as a path relative to
// the faces directory, so it can be handed to an os.Root handle.
//
// Rows written by this service hold a bare file name. Rows restored from an older
// deployment may hold an absolute path; those are accepted only when they resolve
// inside the faces directory, and they are still converted back to a relative name so
// the open itself never re-traverses the path from the root.
func (s *Service) faceStorageName(imagePath string) (string, error) {
	if imagePath == "" {
		return "", apperr.NotFound("IMAGE_NOT_FOUND", "image path is empty", nil)
	}
	if strings.ContainsRune(imagePath, '\x00') {
		return "", apperr.Invalid("INVALID_IMAGE_PATH", "image path contains NUL bytes", nil)
	}

	clean := filepath.Clean(imagePath)
	if filepath.IsAbs(clean) {
		rel, err := filepath.Rel(filepath.Clean(s.facesDir), clean)
		escapesStorage := rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator))
		if err != nil || escapesStorage {
			return "", apperr.Invalid("INVALID_IMAGE_PATH", "image path escapes allowed storage directory", nil)
		}
		clean = rel
	}

	for _, segment := range strings.Split(clean, string(filepath.Separator)) {
		isInvalidSegment := segment == "" || segment == "." || segment == ".."
		if isInvalidSegment {
			return "", apperr.Invalid("INVALID_IMAGE_PATH", "image path must not contain relative segments", nil)
		}
	}
	return clean, nil
}

// faceFileName composes the stored file name for a newly enrolled face.
//
// personID arrives as a path parameter, so the characters that would turn the name
// into a nested path are rejected here instead of being assumed absent because the
// person lookup happened to succeed first.
func faceFileName(personID, faceID, ext string) (string, error) {
	name := personID + "_" + faceID + ext
	isNestedPath := name != filepath.Base(name)
	hasDelimiters := strings.ContainsAny(name, `/:\\`)
	hasNUL := strings.ContainsRune(name, '\x00')
	if isNestedPath || hasDelimiters || hasNUL {
		return "", apperr.Internal("STORAGE_ERROR", "Failed to compose face image file name", nil)
	}
	return name, nil
}

// invalidFileTypeError reports a rejected enrollment photo. The accepted set is
// stated once so the extension check and the content sniff cannot disagree.
func invalidFileTypeError() error {
	return apperr.Invalid("INVALID_FILE_TYPE", "only jpg, jpeg, png and webp images are allowed", nil)
}

// sniffImageExt identifies a supported image container from its leading bytes and
// returns the canonical extension, or "" when the bytes are none of them. The
// extension check and the content check therefore share one definition of
// "supported image" instead of two copies of the same magic numbers.
func sniffImageExt(data []byte) string {
	switch {
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return ".jpg" // JPEG
	case len(data) >= 8 && bytes.Equal(data[:8], []byte("\x89PNG\r\n\x1a\n")):
		return ".png" // PNG
	case len(data) >= 12 && string(data[0:4]) == "RIFF" && string(data[8:12]) == "WEBP":
		return ".webp" // WebP
	default:
		return ""
	}
}

// isSupportedImageContent reports whether data is a JPEG, PNG or WebP payload. The
// magic bytes come first because they are exact; http.DetectContentType is only the
// fallback for payloads whose leading bytes alone are inconclusive.
func isSupportedImageContent(data []byte) bool {
	if sniffImageExt(data) != "" {
		return true
	}
	switch http.DetectContentType(data) {
	case "image/jpeg", "image/png", "image/webp":
		return true
	default:
		return false
	}
}

// isSearchableImageFormat reports whether a decoded container may be searched. Animated
// containers are excluded: a single embedding cannot describe a moving subject.
func isSearchableImageFormat(format string) bool {
	switch format {
	case "jpeg", "png", "webp":
		return true
	default:
		return false
	}
}

// tooLargeError reports an upload over MaxFaceImageBytes. It is shared so every
// enrollment path answers 413 with the same code instead of one path saying 413 and
// another saying 422.
func tooLargeError() error {
	return apperr.PayloadTooLarge("FILE_TOO_LARGE", "file size exceeds the 10MB limit", nil)
}

// addFaceRowWithLimit persists an enrolled face row and removes the image file it was
// written from when the row cannot be created. Writing the file and writing the row are
// two separate steps, so the compensating delete belongs with the step that failed —
// every enrollment path shares it instead of repeating the same five lines.
//
// The returned flag says whether the row became the person's primary face, as decided
// inside the inserting transaction.
func (s *Service) addFaceRowWithLimit(ctx context.Context, face *Face, objectKey string) (bool, error) {
	isPrimary, err := s.store.AddFaceWithLimit(ctx, face, MaxFacesPerPerson)
	if err == nil {
		return isPrimary, nil
	}
	s.deleteFaceObject(ctx, objectKey)
	return false, err
}

// faceEnrollError maps a failed face insert onto the API contract.
func faceEnrollError(err error, personName string) error {
	if errors.Is(err, ErrFaceLimitExceeded) {
		return apperr.Conflict("FACE_LIMIT_EXCEEDED",
			fmt.Sprintf("Person %q has reached the maximum of %d enrolled faces", personName, MaxFacesPerPerson),
			err)
	}
	return apperr.Internal("FACE_ADD_FAILED", "Failed to add face template", err)
}

// AddFace validates and enrolls a face template from an uploaded multipart file header.
func (s *Service) AddFace(ctx context.Context, personID string, file *multipart.FileHeader) (*Face, error) {
	if file == nil {
		return nil, apperr.Invalid("FILE_REQUIRED", "file is required", nil)
	}
	if file.Size > MaxFaceImageBytes {
		return nil, tooLargeError()
	}
	src, err := file.Open()
	if err != nil {
		return nil, apperr.Invalid("FILE_READ_FAILED", "Failed to open uploaded file", err)
	}
	defer src.Close()

	return s.AddFaceWithReader(
		ctx,
		personID,
		file.Filename,
		src,
	)
}

// AddFaceWithReader saves uploaded image file into data directory and enrolls face template.
func (s *Service) AddFaceWithReader(
	ctx context.Context,
	personID string,
	filename string,
	r io.Reader,
) (*Face, error) {
	personMeta, err := s.store.GetPersonMeta(ctx, personID)
	if err != nil {
		return nil, personLookupError(err, "Failed to verify person")
	}

	// An enrolled photo is the anchor a recognition is attributed by, and attribution
	// travels as the external business key. Refusing here keeps unreportable faces out
	// of the gallery instead of surfacing them later as records nobody can deliver.
	if s.requirePersonIDForEnrollment && (personMeta.PersonID == nil || *personMeta.PersonID == "") {
		return nil, apperr.Conflict("PERSON_ID_REQUIRED_FOR_ENROLLMENT",
			"Person must be assigned a personId before faces can be enrolled", nil)
	}

	face, savePath, err := s.enrollFace(ctx, personMeta, FaceUpload{
		Filename:   filename,
		Content:    r,
		RequireExt: true,
	})
	if err != nil {
		return nil, err
	}

	if _, err := s.addFaceRowWithLimit(ctx, face, savePath); err != nil {
		return nil, faceEnrollError(err, personMeta.Name)
	}

	var personIDKey string
	if personMeta.PersonID != nil {
		personIDKey = *personMeta.PersonID
	}
	s.broadcastUpsert(ctx, newGalleryItem(*face, personIDKey, personMeta.Name))

	return face, nil
}

// FaceUpload is one enrollment photo plus the policy its entry point applies.
//
// The entry points disagree about the client-supplied filename: a multipart upload must
// carry an accepted extension, while the machine API only promises image bytes and gets
// its extension sniffed from the content. Grouping the payload with that policy keeps
// the signature readable instead of adding another positional bool.
type FaceUpload struct {
	// Filename is the name the client sent; only its extension is used.
	Filename string
	// Content is the image bytes. The reader is consumed once and not retained.
	Content io.Reader
	// Replace asks the machine API to drop the person's existing templates. It is
	// ignored by the multipart enrollment path, which always appends.
	Replace bool
	// RequireExt trusts the client extension instead of sniffing the content. Only the
	// multipart path sets it.
	RequireExt bool
}

func (s *Service) enrollFace(ctx context.Context, personMeta *Person, upload FaceUpload) (*Face, string, error) {
	r := upload.Content
	ext := strings.ToLower(filepath.Ext(upload.Filename))
	if upload.RequireExt {
		if _, ok := allowedFaceImageExts[ext]; !ok {
			return nil, "", invalidFileTypeError()
		}
	}

	headerBuf := make([]byte, 512)
	nHeader, err := io.ReadFull(r, headerBuf)
	isFatalReadErr := err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF)
	if isFatalReadErr {
		return nil, "", apperr.Invalid("FILE_READ_FAILED", "Failed to read file content", err)
	}
	if nHeader == 0 {
		return nil, "", apperr.Invalid("FILE_REQUIRED", "file is required", nil)
	}
	if !isSupportedImageContent(headerBuf[:nHeader]) {
		return nil, "", invalidFileTypeError()
	}

	if !upload.RequireExt {
		if _, ok := allowedFaceImageExts[ext]; !ok {
			ext = sniffImageExt(headerBuf[:nHeader])
			if ext == "" {
				return nil, "", invalidFileTypeError()
			}
		}
	}

	combinedReader := io.MultiReader(bytes.NewReader(headerBuf[:nHeader]), r)
	lr := io.LimitReader(combinedReader, MaxFaceImageBytes+1)
	fullBytes, err := io.ReadAll(lr)
	if err != nil {
		return nil, "", apperr.Invalid("FILE_READ_FAILED", "Failed to read file content", err)
	}
	if len(fullBytes) > MaxFaceImageBytes {
		return nil, "", tooLargeError()
	}

	if s.extractor == nil {
		return nil, "", apperr.Internal("FEATURE_EXTRACTOR_UNAVAILABLE",
			"Face feature extraction is not configured",
			nil,
		)
	}
	features, err := s.extractor.ExtractFaceFeature(ctx, fullBytes)
	if err != nil {
		if errors.Is(err, ErrNoFaceDetected) {
			return nil, "", apperr.BadRequest("NO_FACE_DETECTED", "No detectable face found in the uploaded photo", err)
		}
		if errors.Is(err, ErrMultipleFaces) {
			return nil, "", apperr.Invalid("MULTIPLE_FACES_DETECTED",
				"Multiple faces detected; gallery faces must be a single-person close-up", err)
		}
		if errors.Is(err, ErrUnsupportedImageFormat) {
			msg := "The uploaded image could not be decoded"
			if strings.Contains(err.Error(), "image dimensions") {
				msg = "Image dimensions exceed the size limit"
			}
			return nil, "", apperr.BadRequest("UNSUPPORTED_IMAGE_FORMAT", msg, err)
		}
		return nil, "", apperr.Internal("FEATURE_EXTRACT_FAILED", "Failed to extract facial features", err)
	}
	if len(features) != faceFeatureDim {
		return nil, "", apperr.Internal("FEATURE_DIM_MISMATCH", "Unexpected feature dimension", nil)
	}
	featBytes := float32ToBytes(features)

	faceID := idutil.New()
	fileName, err := faceFileName(personMeta.ID, faceID, ext)
	if err != nil {
		return nil, "", err
	}
	objectKey, err := s.putFaceObject(ctx, fileName, fullBytes)
	if err != nil {
		return nil, "", apperr.Internal("STORAGE_ERROR", "Failed to save face image", err)
	}

	face := &Face{
		ID:             faceID,
		PersonRowID:    personMeta.ID,
		ImagePath:      fileName,
		StorageBackend: s.storageBackend(),
		FeatureVector:  featBytes,
	}
	return face, objectKey, nil
}

// OpenFaceImage resolves the stored photo of a face template and returns it opened for
// reading, together with its metadata. The caller owns the file and must close it.
//
// The read goes through an os.Root handle rather than a validated absolute path. A
// prefix check followed by a separate open leaves exactly the window a symlink inside
// the faces directory needs: os.Root resolves relative to the directory handle and
// refuses anything that escapes it, absolute symlink targets included.
func (s *Service) OpenFaceImage(
	ctx context.Context,
	personID, faceID string,
) (filestore.ReadSeekCloser, filestore.ObjectInfo, error) {
	face, err := s.store.GetFace(ctx, faceID)
	if err != nil {
		return nil, filestore.ObjectInfo{}, faceLookupError(err, "Failed to load face")
	}
	if face.PersonRowID != personID {
		return nil, filestore.ObjectInfo{}, apperr.NotFound("FACE_NOT_FOUND", "Face not found", nil)
	}

	key, err := s.faceObjectKey(face.ImagePath)
	if err != nil {
		return nil, filestore.ObjectInfo{}, err
	}

	rc, info, err := s.fileStore.Open(ctx, key)
	if err != nil {
		return nil, filestore.ObjectInfo{}, mapFaceOpenError(err)
	}
	return rc, info, nil
}

func mapFaceOpenError(err error) error {
	if filestore.IsNotFound(err) || errors.Is(err, filestore.ErrNotAFile) {
		return apperr.NotFound("IMAGE_NOT_FOUND", "Face image file not found on disk", err)
	}
	if errors.Is(err, filestore.ErrPathEscape) || errors.Is(err, filestore.ErrInvalidKey) ||
		errors.Is(err, filestore.ErrInvalidNamespace) {
		return apperr.Invalid("INVALID_IMAGE_PATH", "image path escapes allowed storage directory", err)
	}
	var appErr *apperr.Error
	if errors.As(err, &appErr) && appErr != nil {
		switch appErr.Code {
		case "MEDIA_PATH_ESCAPE", "MEDIA_PATH_INVALID", "MEDIA_KIND_INVALID":
			return apperr.Invalid("INVALID_IMAGE_PATH", appErr.Message, err)
		case "MEDIA_ROOT_UNAVAILABLE":
			return apperr.Internal("STORAGE_ERROR", "Failed to open faces directory", err)
		}
	}
	return apperr.Internal("STORAGE_ERROR", "Failed to read face image", err)
}

func isFinite(f float32) bool {
	return !math.IsNaN(float64(f)) && !math.IsInf(float64(f), 0)
}

// SearchByImage extracts an embedding vector from the uploaded face photo,
// computes dot-product similarities against all valid enrolled face templates,
// aggregates candidate scores per person taking the maximum similarity and its corresponding
// face template, filters by threshold, and returns the top-K matches sorted descending by similarity.
//
// The query image resides strictly in ephemeral memory during request execution and is never persisted.
func (s *Service) SearchByImage(
	ctx context.Context,
	imgBytes []byte,
	threshold float32,
	topK int,
) (*ImageSearchResponse, error) {
	if len(imgBytes) == 0 {
		return nil, apperr.BadRequest("UNSUPPORTED_IMAGE_FORMAT", "Image is empty", nil)
	}
	if len(imgBytes) > MaxFaceImageBytes {
		return nil, tooLargeError()
	}

	// Validate static JPEG, PNG, or WebP and dimension <= 4096.
	cfg, format, err := image.DecodeConfig(bytes.NewReader(imgBytes))
	if err != nil {
		return nil, apperr.BadRequest("UNSUPPORTED_IMAGE_FORMAT", "Unsupported image format or corrupt image", err)
	}
	if !isSearchableImageFormat(format) {
		return nil, apperr.BadRequest("UNSUPPORTED_IMAGE_FORMAT", "Only static JPEG, PNG, and WebP are allowed", nil)
	}
	isInvalidDimension := cfg.Width <= 0 || cfg.Height <= 0 ||
		cfg.Width > maxImageDimension || cfg.Height > maxImageDimension
	if isInvalidDimension {
		return nil, apperr.BadRequest("UNSUPPORTED_IMAGE_FORMAT", "Image dimensions exceed the size limit", nil)
	}

	if s.extractor == nil {
		return nil, apperr.Internal("EXTRACTOR_ERROR", "Face feature extraction is not configured", nil)
	}

	features, err := s.extractor.ExtractFaceFeature(ctx, imgBytes)
	if err != nil {
		if errors.Is(err, ErrNoFaceDetected) {
			return nil, apperr.BadRequest("NO_FACE_DETECTED", "No face detected in image", err)
		}
		if errors.Is(err, ErrMultipleFaces) {
			return nil, apperr.Invalid("MULTIPLE_FACES_DETECTED",
				"Multiple faces detected; face search requires a single-person close-up", err)
		}
		if errors.Is(err, ErrUnsupportedImageFormat) {
			return nil, apperr.BadRequest("UNSUPPORTED_IMAGE_FORMAT", "Unsupported image format or corrupt image", err)
		}
		return nil, apperr.Internal("EXTRACTOR_ERROR", "Facial feature extraction failed", err)
	}

	if len(features) != faceFeatureDim {
		return nil, apperr.Internal("EXTRACTOR_ERROR", "Unexpected feature dimension", nil)
	}
	for _, v := range features {
		if !isFinite(v) {
			return nil, apperr.Internal("EXTRACTOR_ERROR", "Feature vector contains invalid numbers", nil)
		}
	}

	bestPerPerson := make(map[string]ImageSearchMatchInfo)
	for offset := 0; ; offset += searchFaceBatchSize {
		items, err := s.store.ListSearchFaceItemsPaged(ctx, searchFaceBatchSize, offset)
		if err != nil {
			return nil, apperr.Internal("DATABASE_ERROR", "Failed to list face templates", err)
		}

		for _, item := range items {
			if len(item.FeatureVector) != faceFeatureDim*4 {
				continue
			}
			gf := bytesToFloat32(item.FeatureVector)
			if len(gf) != faceFeatureDim {
				continue
			}
			valid := true
			for _, v := range gf {
				if !isFinite(v) {
					valid = false
					break
				}
			}
			if !valid {
				continue
			}

			var sim float32
			for i := range faceFeatureDim {
				sim += features[i] * gf[i]
			}
			sim = max(-1, min(1, sim))

			existing, ok := bestPerPerson[item.PersonRowID]
			isNewCandidate := !ok
			hasHigherSimilarity := sim > existing.Similarity
			isTieBreakWinner := sim == existing.Similarity && item.FaceID < existing.MatchedFaceID
			if isNewCandidate || hasHigherSimilarity || isTieBreakWinner {
				bestPerPerson[item.PersonRowID] = ImageSearchMatchInfo{
					PersonID:         item.PersonRowID,
					PersonExternalID: item.PersonExternalID,
					PersonName:       item.PersonName,
					MatchedFaceID:    item.FaceID,
					Similarity:       sim,
				}
			}
		}

		if len(items) < searchFaceBatchSize {
			break
		}
	}

	candidates := make([]ImageSearchMatchInfo, 0, len(bestPerPerson))
	for _, match := range bestPerPerson {
		if match.Similarity >= threshold {
			candidates = append(candidates, match)
		}
	}

	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Similarity != candidates[j].Similarity {
			return candidates[i].Similarity > candidates[j].Similarity
		}
		return candidates[i].PersonID < candidates[j].PersonID
	})

	if topK > 0 && len(candidates) > topK {
		candidates = candidates[:topK]
	}

	return &ImageSearchResponse{Matches: candidates}, nil
}

// DeleteFace deletes a specific face template belonging to the given person.
func (s *Service) DeleteFace(ctx context.Context, personID, faceID string) error {
	face, err := s.store.GetFace(ctx, faceID)
	if err != nil {
		return faceLookupError(err, "Failed to load face")
	}
	// Scoping to the owning person keeps the nested resource path meaningful: a
	// face is not addressable through another person's path segment.
	if face.PersonRowID != personID {
		return apperr.NotFound("FACE_NOT_FOUND", "Face not found", nil)
	}

	person, err := s.store.GetPersonMeta(ctx, personID)
	if err != nil {
		return personLookupError(err, "Failed to load person")
	}

	if err := s.store.DeleteFace(ctx, personID, faceID); err != nil {
		return faceLookupError(err, "Failed to delete face")
	}

	s.removeFaceFile(face.ImagePath)

	var personIDKey string
	if person.PersonID != nil {
		personIDKey = *person.PersonID
	}
	s.broadcastDelete(ctx, faceID, personIDKey)

	return nil
}

// ListFaces returns one page of face templates registered for a person plus the
// total count.
//
// A missing person is reported as 404 rather than as an empty list: returning 200 with no
// items would make "this person has no enrolled photos" indistinguishable from "this
// person does not exist", and would disagree with GET /persons/{id} and POST .../faces.
func (s *Service) ListFaces(ctx context.Context, personID string, limit, offset int) ([]Face, int64, error) {
	if _, err := s.store.GetPersonMeta(ctx, personID); err != nil {
		return nil, 0, personLookupError(err, "Failed to verify person")
	}

	faces, total, err := s.store.ListFacesByPersonPaged(
		ctx,
		personID,
		limit,
		offset,
	)
	if err != nil {
		return nil, 0, apperr.Internal("DATABASE_ERROR", "Failed to list faces", err)
	}
	return faces, total, nil
}

// GetGallerySyncData prepares all enrolled face templates for IPC downlinking to algorithm runners.
func (s *Service) GetGallerySyncData(ctx context.Context) ([]GalleryItem, error) {
	syncItems := []GalleryItem{}
	for offset := 0; ; offset += gallerySyncPageSize {
		persons, err := s.store.ListPersonsForGallery(ctx, gallerySyncPageSize, offset)
		if err != nil {
			return nil, apperr.Internal("DATABASE_ERROR", "Failed to list gallery persons", err)
		}
		for _, p := range persons {
			var personID string
			if p.PersonID != nil {
				personID = *p.PersonID
			}
			for _, f := range p.Faces {
				syncItems = append(syncItems, newGalleryItem(f, personID, p.Name))
			}
		}
		if len(persons) < gallerySyncPageSize {
			return syncItems, nil
		}
	}
}
