package person

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/modules/asyncjob"
	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
	"github.com/nikonikowuw/Zhulong/internal/platform/idutil"
)

// isArchiveMetadata reports the entries an archiver adds for its own bookkeeping. They
// are dropped before extraction so they cannot be mistaken for enrollment material.
func isArchiveMetadata(name string) bool {
	inMacOSXDir := strings.HasPrefix(name, "__MACOSX/")
	isFinderJunk := strings.HasSuffix(name, ".DS_Store") || strings.HasSuffix(name, "Thumbs.db")
	isDesktopIni := strings.HasSuffix(name, "desktop.ini")
	return inMacOSXDir || isFinderJunk || isDesktopIni
}

// safeExtractZip unpacks a zip archive into destDir with Zip Slip and Zip Bomb defenses.
func safeExtractZip(zipPath, destDir string) error {
	r, err := zip.OpenReader(zipPath)
	if err != nil {
		return fmt.Errorf("open zip: %w", err)
	}
	defer r.Close()

	if len(r.File) > maxZipFiles {
		return ErrTooManyFiles
	}

	cleanDest := filepath.Clean(destDir) + string(os.PathSeparator)
	var totalExtracted int64

	for _, f := range r.File {
		if isArchiveMetadata(filepath.ToSlash(f.Name)) {
			continue
		}

		targetPath := filepath.Clean(filepath.Join(destDir, f.Name))

		if !strings.HasPrefix(targetPath, cleanDest) && targetPath != filepath.Clean(destDir) {
			return ErrZipSlip
		}

		if f.FileInfo().IsDir() {
			if err := os.MkdirAll(targetPath, 0755); err != nil {
				return fmt.Errorf("mkdir: %w", err)
			}
			continue
		}

		if err := os.MkdirAll(filepath.Dir(targetPath), 0755); err != nil {
			return fmt.Errorf("mkdir parent: %w", err)
		}

		rc, err := f.Open()
		if err != nil {
			return fmt.Errorf("open zip file %q: %w", f.Name, err)
		}

		out, err := os.OpenFile(targetPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, f.Mode()|0600)
		if err != nil {
			rc.Close()
			return fmt.Errorf("create target %q: %w", targetPath, err)
		}

		remainingAllowed := maxDecompressedBytes - totalExtracted
		if remainingAllowed <= 0 {
			out.Close()
			rc.Close()
			return ErrZipBomb
		}

		lr := io.LimitReader(rc, remainingAllowed+1)
		written, copyErr := io.Copy(out, lr)
		out.Close()
		rc.Close()

		if copyErr != nil {
			return fmt.Errorf("extract %q: %w", f.Name, copyErr)
		}
		if written > remainingAllowed {
			return ErrZipBomb
		}
		totalExtracted += written
	}

	return nil
}

// parseFaceImportManifest parses manifest.csv or falls back to scanning filenames.
func parseFaceImportManifest(destDir string) ([]faceImportEntry, error) {
	manifestPath := filepath.Join(destDir, "manifest.csv")
	if _, err := os.Stat(manifestPath); err == nil {
		return parseManifestCSV(manifestPath)
	}
	return scanImagesFallback(destDir)
}

// manifestColumns is the resolved column layout of a manifest header. -1 means absent:
// only name and imagePath are mandatory, because a person can be created from a row that
// carries no business key.
type manifestColumns struct {
	name     int
	personID int
	image    int
	primary  int
}

// parseManifestColumns maps a header row onto manifestColumns. The accepted spellings are
// the English ones the exporter writes plus the Chinese ones a human operator types.
func parseManifestColumns(headers []string) (manifestColumns, error) {
	columns := manifestColumns{name: -1, personID: -1, image: -1, primary: -1}
	for index, header := range headers {
		switch strings.ToLower(strings.TrimSpace(header)) {
		case "name", "姓名":
			columns.name = index
		case "personid", "person_id", "工号", "人员编号":
			columns.personID = index
		case "imagepath", "image_path", "image", "file", "photo", "图片路径":
			columns.image = index
		case "isprimary", "is_primary", "primary", "主人脸":
			columns.primary = index
		}
	}
	if columns.name < 0 || columns.image < 0 {
		return manifestColumns{}, apperr.Invalid("FACE_IMPORT_MANIFEST_INVALID",
			"manifest.csv must contain the name and imagePath columns", nil)
	}
	return columns, nil
}

// manifestField reads one column out of a record, tolerating a short row instead of
// indexing past its end.
func manifestField(record []string, index int) string {
	if index < 0 || index >= len(record) {
		return ""
	}
	return strings.TrimSpace(record[index])
}

func parseManifestCSV(csvPath string) ([]faceImportEntry, error) {
	data, err := os.ReadFile(csvPath)
	if err != nil {
		return nil, fmt.Errorf("read manifest: %w", err)
	}
	data = bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))

	r := csv.NewReader(bytes.NewReader(data))
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true

	headers, err := r.Read()
	if err != nil {
		return nil, fmt.Errorf("read manifest header: %w", err)
	}
	columns, err := parseManifestColumns(headers)
	if err != nil {
		return nil, err
	}

	entries := []faceImportEntry{}
	for {
		record, readErr := r.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			continue
		}

		name := manifestField(record, columns.name)
		imagePath := manifestField(record, columns.image)
		if name == "" || imagePath == "" {
			continue
		}

		line := len(entries) + 2
		if pos, _ := r.FieldPos(0); pos > 0 {
			line = pos
		}

		entries = append(entries, faceImportEntry{
			Line:      line,
			Name:      name,
			PersonID:  manifestField(record, columns.personID),
			ImagePath: imagePath,
			IsPrimary: manifestPrimary(manifestField(record, columns.primary)),
		})
	}

	return entries, nil
}

// manifestPrimary reads the optional primary-face flag. The accepted spellings cover the
// exports this importer is meant to consume rather than an invented schema.
func manifestPrimary(raw string) bool {
	switch strings.ToLower(raw) {
	case "true", "1", "yes", "是":
		return true
	default:
		return false
	}
}

var fileNameRegex = regexp.MustCompile(`(?i)^([^._]+)[._]([^.]+)\.(jpg|jpeg|png|webp)$`)

func scanImagesFallback(destDir string) ([]faceImportEntry, error) {
	entries := []faceImportEntry{}
	line := 1

	err := filepath.Walk(destDir, func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() {
			return nil
		}

		ext := strings.ToLower(filepath.Ext(info.Name()))
		if _, ok := allowedFaceImageExts[ext]; !ok {
			return nil
		}

		relPath, err := filepath.Rel(destDir, path)
		if err != nil {
			return nil
		}

		baseName := info.Name()
		matches := fileNameRegex.FindStringSubmatch(baseName)

		var name string
		var personID string

		if len(matches) == 4 {
			p1 := matches[1]
			p2 := matches[2]
			isAlphanumericP1 := isAlphaNumOrDash(p1)
			isAlphanumericP2 := isAlphaNumOrDash(p2)

			if !isAlphanumericP1 && isAlphanumericP2 {
				name = p1
				personID = p2
			} else {
				personID = p1
				name = p2
			}
		} else {
			name = strings.TrimSuffix(baseName, ext)
		}

		entries = append(entries, faceImportEntry{
			Line:      line,
			Name:      name,
			PersonID:  personID,
			ImagePath: relPath,
			IsPrimary: false,
		})
		line++
		return nil
	})

	return entries, err
}

func isAlphaNumOrDash(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		isDigit := r >= '0' && r <= '9'
		isLower := r >= 'a' && r <= 'z'
		isUpper := r >= 'A' && r <= 'Z'
		isAlphaNum := isDigit || isLower || isUpper
		if !isAlphaNum && r != '-' {
			return false
		}
	}
	return true
}

// StartFaceImportJob initializes an asynchronous face bulk import job and delegates to asyncjob service.
func (s *Service) StartFaceImportJob(ctx context.Context, fileHeader *multipart.FileHeader) (*asyncjob.Job, error) {
	if s.asyncJobs == nil {
		return nil, apperr.Internal("ASYNC_JOB_UNAVAILABLE", "System async job service is not available", nil)
	}
	if fileHeader == nil {
		return nil, apperr.Invalid("FILE_REQUIRED", "ZIP file is required", nil)
	}
	if fileHeader.Size > maxZipArchiveBytes {
		return nil, apperr.Invalid("FILE_TOO_LARGE", "ZIP file exceeds 200MB limit", nil)
	}

	ext := strings.ToLower(filepath.Ext(fileHeader.Filename))
	if ext != ".zip" {
		return nil, apperr.Invalid("INVALID_FILE_TYPE", "Only ZIP archive files are allowed", nil)
	}

	src, err := fileHeader.Open()
	if err != nil {
		return nil, apperr.Invalid("FILE_READ_FAILED", "Failed to open uploaded ZIP file", err)
	}
	defer src.Close()

	jobID := idutil.New()
	jobDir := filepath.Join(s.tempDir, "face_import_"+jobID)
	if err := os.MkdirAll(jobDir, 0755); err != nil {
		return nil, apperr.Internal("STORAGE_ERROR", "Failed to create temp job directory", err)
	}
	cleanupTemp := func() {
		if rmErr := os.RemoveAll(jobDir); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
			s.logger.Warn("failed to clean up temp job directory", zap.String("jobDir", jobDir), zap.Error(rmErr))
		}
	}

	zipSavePath := filepath.Join(jobDir, "upload.zip")
	if err := saveUploadedZip(zipSavePath, src); err != nil {
		cleanupTemp()
		return nil, err
	}

	meta := FaceImportMetadata{
		ZipPath:  zipSavePath,
		JobDir:   jobDir,
		Filename: fileHeader.Filename,
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		cleanupTemp()
		return nil, apperr.Internal("STORAGE_ERROR", "Failed to encode face import job metadata", err)
	}

	job, err := s.asyncJobs.SubmitJob(ctx, FaceImportJobType, string(metaJSON))
	if err != nil {
		cleanupTemp()
		return nil, err
	}

	return job, nil
}

// saveUploadedZip streams the uploaded archive to disk.
//
// Two things are deliberate: the copy is bounded instead of trusting the size the client
// advertised, and the Close is checked, because a buffered write that fails at flush would
// otherwise hand a truncated archive to a job that fails later for the wrong reason.
func saveUploadedZip(path string, src io.Reader) error {
	dst, err := os.Create(path)
	if err != nil {
		return apperr.Internal("STORAGE_ERROR", "Failed to save uploaded ZIP file", err)
	}

	written, copyErr := io.Copy(dst, io.LimitReader(src, maxZipArchiveBytes+1))
	closeErr := dst.Close()
	if copyErr != nil {
		return apperr.Invalid("FILE_READ_FAILED", "Failed to copy uploaded ZIP content", copyErr)
	}
	if closeErr != nil {
		return apperr.Internal("STORAGE_ERROR", "Failed to save uploaded ZIP file", closeErr)
	}
	if written > maxZipArchiveBytes {
		return apperr.Invalid("FILE_TOO_LARGE", "ZIP file exceeds the 200MB limit", nil)
	}
	return nil
}

// GetFaceImportJob retrieves the live state of an asynchronous face import job.
func (s *Service) GetFaceImportJob(ctx context.Context, jobID string) (*asyncjob.Job, error) {
	if s.asyncJobs == nil {
		return nil, apperr.Internal("ASYNC_JOB_UNAVAILABLE", "System async job service is not available", nil)
	}
	job, err := s.asyncJobs.GetJob(ctx, jobID)
	if err != nil {
		return nil, err
	}
	// The generic queue also carries jobs owned by other domains; this endpoint
	// must not become a cross-domain read of their metadata.
	if job.Type != FaceImportJobType {
		return nil, apperr.NotFound("FACE_IMPORT_JOB_NOT_FOUND", "Face import job not found", nil)
	}
	return job, nil
}

func isStaticDiagnosticMessage(msg string) bool {
	hasParens := strings.Contains(msg, "(")
	hasColon := strings.Contains(msg, ": ")
	hasQuotes := strings.Contains(msg, "\"") || strings.Contains(msg, "“")
	return !hasParens && !hasColon && !hasQuotes
}

// GetFaceImportFailedReportCSV generates a CSV diagnostic report for failed rows.
// When an Accept-Language header (or locale) is provided, static diagnostic messages
// are localized to match the caller's language.
func (s *Service) GetFaceImportFailedReportCSV(
	ctx context.Context,
	jobID string,
	acceptLanguages ...string,
) ([]byte, error) {
	job, err := s.GetFaceImportJob(ctx, jobID)
	if err != nil {
		return nil, err
	}

	var buf bytes.Buffer
	w := csv.NewWriter(&buf)

	if _, err := buf.Write([]byte("\xef\xbb\xbf")); err != nil {
		return nil, fmt.Errorf("write csv bom: %w", err)
	}
	if err := w.Write([]string{"line", "filePath", "name", "personId", "errorCode", "message"}); err != nil {
		return nil, fmt.Errorf("write csv header: %w", err)
	}

	if job.ResultJSON == "" || job.ResultJSON == "{}" {
		w.Flush()
		if err := w.Error(); err != nil {
			return nil, fmt.Errorf("flush csv writer: %w", err)
		}
		return buf.Bytes(), nil
	}

	var res FaceImportResult
	if err := json.Unmarshal([]byte(job.ResultJSON), &res); err != nil {
		w.Flush()
		if err := w.Error(); err != nil {
			return nil, fmt.Errorf("flush csv writer: %w", err)
		}
		return buf.Bytes(), nil
	}

	locale := "zh-Hans"
	if len(acceptLanguages) > 0 && acceptLanguages[0] != "" {
		locale = httputil.ResolveLocale(acceptLanguages[0])
	}
	for _, item := range res.FailedItems {
		msg := item.Message
		if localized, ok := httputil.LookupMessage(item.ErrorCode, locale); ok && localized != "" {
			if isStaticDiagnosticMessage(item.Message) {
				msg = localized
			}
		}
		if err := w.Write([]string{
			strconv.Itoa(item.Line),
			item.FilePath,
			item.Name,
			item.PersonID,
			item.ErrorCode,
			msg,
		}); err != nil {
			s.logger.Warn("failed to write failed-report row",
				zap.String("jobId", jobID),
				zap.Error(err),
			)
			break
		}
	}

	w.Flush()
	if err := w.Error(); err != nil {
		return nil, fmt.Errorf("flush csv writer: %w", err)
	}
	return buf.Bytes(), nil
}
