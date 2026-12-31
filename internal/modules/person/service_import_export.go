package person

// Bulk CSV person import preview/commit and manifest CSV export.

import (
	"bytes"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
)

// --- Bulk Person Import ---

const (
	// PersonImportMaxBytes bounds the CSV payload independent of the wider upload group limit.
	PersonImportMaxBytes int64 = 2 * 1024 * 1024
	// PersonImportMaxRows keeps preview and commit payloads bounded on the edge host.
	PersonImportMaxRows = 1000
)

var (
	errPersonImportEmpty       = errors.New("person import file is empty")
	errPersonImportHeader      = errors.New("person import header is invalid")
	errPersonImportTooLarge    = errors.New("person import file is too large")
	errPersonImportTooManyRows = errors.New("person import has too many rows")
)

type personImportIssue struct {
	Field string
	Code  string
}

type personImportRow struct {
	line     int
	name     string
	personID string
	issues   []personImportIssue
}

type personImportEntry struct {
	line     int
	name     string
	personID *string
}

type personImportCreateResult struct {
	line int
	err  error
}

// PreviewPersonImport parses and validates a CSV without creating person rows.
func (s *Service) PreviewPersonImport(ctx context.Context, reader io.Reader) (*PersonImportPreviewResponse, error) {
	rows, err := parsePersonImportCSV(reader)
	if err != nil {
		return nil, personImportFileError(err)
	}
	_, validated, err := s.validatePersonImport(ctx, rows)
	if err != nil {
		return nil, err
	}

	items := importRowResponses(validated)
	var failed int
	for _, item := range items {
		if !item.CanImport {
			failed++
		}
	}
	return &PersonImportPreviewResponse{
		Items:      items,
		Total:      len(items),
		Importable: len(items) - failed,
		Failed:     failed,
	}, nil
}

// CommitPersonImport parses and validates a CSV again, then creates valid rows in one transaction.
func (s *Service) CommitPersonImport(ctx context.Context, reader io.Reader) (*PersonImportCommitResponse, error) {
	rows, err := parsePersonImportCSV(reader)
	if err != nil {
		return nil, personImportFileError(err)
	}
	entries, validated, err := s.validatePersonImport(ctx, rows)
	if err != nil {
		return nil, err
	}

	created, err := s.store.CreatePersonImport(ctx, entries)
	if err != nil {
		return nil, apperr.Internal("PERSON_IMPORT_FAILED", "Failed to import persons", err)
	}
	createdByLine := make(map[int]personImportCreateResult, len(created))
	for _, result := range created {
		createdByLine[result.line] = result
	}

	items := make([]PersonImportRowResponse, 0, len(validated))
	var imported int
	for _, row := range validated {
		item := importRowResponse(row)
		if len(row.issues) == 0 {
			result := createdByLine[row.line]
			switch {
			case errors.Is(result.err, ErrDuplicatePersonID):
				item.Issues = []PersonImportIssueResponse{{Field: "personId", Code: "PERSON_ID_ALREADY_EXISTS"}}
				item.CanImport = false
			case result.err != nil:
				return nil, apperr.Internal("PERSON_IMPORT_FAILED", "Failed to import persons", result.err)
			default:
				item.CanImport = true
				item.Imported = true
				imported++
			}
		}
		items = append(items, item)
	}
	return &PersonImportCommitResponse{
		Items:    items,
		Total:    len(items),
		Imported: imported,
		Failed:   len(items) - imported,
	}, nil
}

func (s *Service) validatePersonImport(
	ctx context.Context,
	rows []personImportRow,
) ([]personImportEntry, []personImportRow, error) {
	candidates := make([]string, 0, len(rows))
	seen := make(map[string]struct{}, len(rows))
	for _, row := range rows {
		if row.personID == "" {
			continue
		}
		if _, exists := seen[row.personID]; exists {
			continue
		}
		seen[row.personID] = struct{}{}
		candidates = append(candidates, row.personID)
	}
	existing, err := s.store.ListPersonIDs(ctx, candidates)
	if err != nil {
		return nil, nil, apperr.Internal("DATABASE_ERROR", "Failed to validate person import", err)
	}
	entries, validated := validatePersonImportRows(rows, existing)
	return entries, validated, nil
}

func parsePersonImportCSV(reader io.Reader) ([]personImportRow, error) {
	payload, err := io.ReadAll(io.LimitReader(reader, PersonImportMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read person import file: %w", err)
	}
	if int64(len(payload)) > PersonImportMaxBytes {
		return nil, errPersonImportTooLarge
	}

	csvReader := csv.NewReader(bytes.NewReader(payload))
	csvReader.FieldsPerRecord = -1
	csvReader.ReuseRecord = false

	headers, err := csvReader.Read()
	if errors.Is(err, io.EOF) {
		return nil, errPersonImportEmpty
	}
	if err != nil {
		return nil, fmt.Errorf("read person import header: %w", err)
	}
	if len(headers) > 0 {
		headers[0] = strings.TrimPrefix(headers[0], "\uFEFF")
	}
	nameIndex, personIDIndex, err := personImportHeaderIndexes(headers)
	if err != nil {
		return nil, err
	}

	rows := []personImportRow{}
	for {
		record, readErr := csvReader.Read()
		if errors.Is(readErr, io.EOF) {
			break
		}
		if readErr != nil {
			return nil, fmt.Errorf("read person import row: %w", readErr)
		}
		if len(record) == 0 {
			continue
		}
		// FieldPos returns (line, column) and reports 0/0 only when the record has no
		// field 0 — impossible here, because an empty record is skipped above — so the
		// arithmetic fallback is a belt-and-braces default rather than a real branch.
		row := personImportRow{line: len(rows) + 2}
		if line, _ := csvReader.FieldPos(0); line > 0 {
			row.line = line
		}

		if nameIndex < len(record) {
			row.name = strings.TrimSpace(record[nameIndex])
		}
		if personIDIndex < len(record) {
			row.personID = strings.TrimSpace(record[personIDIndex])
		}
		if len(record) != len(headers) {
			row.issues = append(row.issues, personImportIssue{Code: "IMPORT_COLUMN_COUNT"})
		}
		rows = append(rows, row)
		if len(rows) > PersonImportMaxRows {
			return nil, errPersonImportTooManyRows
		}
	}
	if len(rows) == 0 {
		return nil, errPersonImportEmpty
	}
	return rows, nil
}

func personImportHeaderIndexes(headers []string) (int, int, error) {
	if len(headers) != 2 {
		return 0, 0, errPersonImportHeader
	}
	nameIndex := -1
	personIDIndex := -1
	seen := make(map[string]struct{}, len(headers))
	for index, header := range headers {
		if _, exists := seen[header]; exists {
			return 0, 0, errPersonImportHeader
		}
		seen[header] = struct{}{}
		switch header {
		case "name":
			nameIndex = index
		case "personId":
			personIDIndex = index
		default:
			return 0, 0, errPersonImportHeader
		}
	}
	if nameIndex < 0 || personIDIndex < 0 {
		return 0, 0, errPersonImportHeader
	}
	return nameIndex, personIDIndex, nil
}

func validatePersonImportRows(
	rows []personImportRow,
	existing map[string]struct{},
) ([]personImportEntry, []personImportRow) {
	counts := make(map[string]int)
	for _, row := range rows {
		if row.personID != "" {
			counts[row.personID]++
		}
	}

	entries := make([]personImportEntry, 0, len(rows))
	validated := make([]personImportRow, 0, len(rows))
	for _, row := range rows {
		row.issues = slices.Clone(row.issues)
		switch {
		case row.name == "":
			row.issues = append(row.issues, personImportIssue{Field: "name", Code: "NAME_REQUIRED"})
		case utf8.RuneCountInString(row.name) > personNameMaxLen:
			row.issues = append(row.issues, personImportIssue{Field: "name", Code: "NAME_TOO_LONG"})
		}
		if utf8.RuneCountInString(row.personID) > personExternalIDMaxLen {
			row.issues = append(row.issues, personImportIssue{Field: "personId", Code: "PERSON_ID_TOO_LONG"})
		}
		if row.personID != "" {
			if counts[row.personID] > 1 {
				row.issues = append(row.issues, personImportIssue{Field: "personId", Code: "IMPORT_DUPLICATE_PERSON_ID"})
			}
			if _, exists := existing[row.personID]; exists {
				row.issues = append(row.issues, personImportIssue{Field: "personId", Code: "PERSON_ID_ALREADY_EXISTS"})
			}
		}

		validated = append(validated, row)
		if len(row.issues) == 0 {
			var personID *string
			if row.personID != "" {
				value := row.personID
				personID = &value
			}
			entries = append(entries, personImportEntry{line: row.line, name: row.name, personID: personID})
		}
	}
	return entries, validated
}

func personImportFileError(err error) error {
	switch {
	case errors.Is(err, errPersonImportEmpty):
		return apperr.Invalid("IMPORT_FILE_EMPTY", "Person import file is empty", err)
	case errors.Is(err, errPersonImportHeader):
		return apperr.Invalid("IMPORT_HEADER_INVALID", "Person import header is invalid", err)
	case errors.Is(err, errPersonImportTooLarge):
		return apperr.Invalid("IMPORT_FILE_TOO_LARGE", "Person import file is too large", err)
	case errors.Is(err, errPersonImportTooManyRows):
		return apperr.Invalid("IMPORT_TOO_MANY_ROWS", "Person import has too many rows", err)
	default:
		return apperr.Invalid("IMPORT_CSV_INVALID", "Person import CSV is invalid", err)
	}
}

func importRowResponse(row personImportRow) PersonImportRowResponse {
	return PersonImportRowResponse{
		Line:      row.line,
		Name:      row.name,
		PersonID:  row.personID,
		CanImport: len(row.issues) == 0,
		Issues:    importIssueResponses(row.issues),
	}
}

func importRowResponses(rows []personImportRow) []PersonImportRowResponse {
	items := make([]PersonImportRowResponse, 0, len(rows))
	for _, row := range rows {
		items = append(items, importRowResponse(row))
	}
	return items
}

func importIssueResponses(issues []personImportIssue) []PersonImportIssueResponse {
	out := make([]PersonImportIssueResponse, 0, len(issues))
	for _, issue := range issues {
		out = append(out, PersonImportIssueResponse{Field: issue.Field, Code: issue.Code})
	}
	return out
}

// ExportPersonsManifestCSV generates a manifest CSV for all persons matching the filter.
//
// The output is the round-trip companion of the ZIP importer: its columns are the ones
// parseManifestColumns accepts (name / personId / imagePath / isPrimary), and the
// suggested imagePath uses the `images/<personId>_<name>.jpg` shape that both the
// manifest reader and the manifest-less filename fallback can resolve.
func (s *Service) ExportPersonsManifestCSV(ctx context.Context, search, faceStatus string) ([]byte, string, error) {
	persons, err := s.store.ListAllPersonsForExport(ctx, search, faceStatus)
	if err != nil {
		return nil, "", apperr.Internal("DATABASE_ERROR", "Failed to list persons for export", err)
	}

	var buf bytes.Buffer
	if _, err := buf.Write([]byte("\xef\xbb\xbf")); err != nil {
		return nil, "", fmt.Errorf("write csv bom: %w", err)
	}

	w := csv.NewWriter(&buf)
	if err := w.Write([]string{"name", "personId", "imagePath", "isPrimary", "faceCount"}); err != nil {
		return nil, "", fmt.Errorf("write csv header: %w", err)
	}

	// Two operators may legitimately share a name and carry no business key, so the
	// suggested paths are de-duplicated: two rows pointing at one photo would enroll the
	// same face under two identities and poison the gallery.
	usedPaths := make(map[string]int, len(persons))

	for _, p := range persons {
		var personID string
		if p.PersonID != nil {
			personID = strings.TrimSpace(*p.PersonID)
		}

		// isPrimary stays false for a person that already owns a face: the import path
		// would otherwise silently replace a curated primary template with whatever
		// photo happens to come back. A brand-new person starts with its first face as
		// primary per the auto-provision contract.
		isPrimary := strconv.FormatBool(p.FaceCount == 0)

		record := []string{
			escapeCSVFormula(p.Name),
			escapeCSVFormula(personID),
			dedupeManifestImagePath(usedPaths, manifestImageStem(personID, p.Name)),
			isPrimary,
			strconv.Itoa(p.FaceCount),
		}
		if err := w.Write(record); err != nil {
			return nil, "", fmt.Errorf("write csv row: %w", err)
		}
	}
	w.Flush()
	if err := w.Error(); err != nil {
		return nil, "", fmt.Errorf("flush csv writer: %w", err)
	}

	now := time.Now().UTC().Format("20060102_150405")
	statusTag := "all"
	switch strings.ToLower(strings.TrimSpace(faceStatus)) {
	case "missing":
		statusTag = "missing"
	case "enrolled":
		statusTag = "enrolled"
	}
	filename := fmt.Sprintf("person_photo_manifest_%s_%s.csv", statusTag, now)

	return buf.Bytes(), filename, nil
}

// manifestImageStem builds the `images/<stem>` path suggested for one person, minus the
// collision suffix.
func manifestImageStem(personID, name string) string {
	namePart := sanitizeManifestPathSegment(name)
	if namePart == "" {
		namePart = "person"
	}
	personIDPart := sanitizeManifestPathSegment(personID)
	if personIDPart == "" {
		return "images/" + namePart
	}
	return "images/" + personIDPart + "_" + namePart
}

// sanitizeManifestPathSegment makes one filename segment safe for both consumers:
//
//   - the separator heuristic in scanImagesFallback splits on the FIRST `.` or `_`, so a
//     name carrying one of those would be cut in half (and a name like `张_三` with no
//     personId would even be re-imported with `张` as its business key);
//   - `/` and `\` would escape the `images/` directory or break unzipping on Windows.
func sanitizeManifestPathSegment(segment string) string {
	replacer := strings.NewReplacer(
		"_", "-",
		".", "-",
		"/", "-",
		"\\", "-",
		"\x00", "",
	)
	cleaned := strings.TrimSpace(replacer.Replace(segment))
	// A leading formula trigger would turn the path cell into a spreadsheet formula.
	if cleaned != "" && strings.ContainsRune("=+-@\t\r", rune(cleaned[0])) {
		cleaned = "_" + cleaned
	}
	return cleaned
}

// dedupeManifestImagePath appends `.ext`→`_2.ext` style suffixes so every row owns a
// distinct path. `used` is carried across rows by the caller.
func dedupeManifestImagePath(used map[string]int, stem string) string {
	used[stem]++
	if used[stem] == 1 {
		return stem + ".jpg"
	}
	return fmt.Sprintf("%s_%d.jpg", stem, used[stem])
}

// escapeCSVFormula prefixes a leading formula trigger so Excel/WPS evaluates the cell as
// text. Deliberately narrow — real names and business keys never start with one of these,
// so the round-trip through the importer stays faithful.
func escapeCSVFormula(val string) string {
	if val != "" && strings.ContainsRune("=+-@\t\r", rune(val[0])) {
		return "'" + val
	}
	return val
}
