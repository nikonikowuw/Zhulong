package record

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/record/internal/sqlcgen"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
)

// 感知记录的三张表名。保留清理会直接拼进 SQL，因此必须是常量而非外部输入。
const (
	tableRecognitions = "recognitions"
	tableAlarms       = "alarms"
	tableCaptures     = "captures"
)

// Store provides persistence operations for perception and alarm records.
type Store struct {
	dbProvider database.SQLProvider
}

// NewStore creates a new Store instance.
func NewStore(dbProvider database.SQLProvider) *Store {
	return &Store{dbProvider: dbProvider}
}

func (s *Store) db() (*sql.DB, error) {
	if s.dbProvider == nil {
		return nil, errors.New("database provider is nil")
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, errors.New("database is not ready")
	}
	return db, nil
}

// normalizePageWindow 做零值/越界防御：一个漏填 window 的内部调用者会把整表读进内存。
func normalizePageWindow(window httputil.PageWindow) httputil.PageWindow {
	if window.PageSize <= 0 || window.PageSize > httputil.MaxPageSize {
		window.PageSize = httputil.DefaultPageSize
	}
	if window.Offset < 0 {
		window.Offset = 0
	}
	return window
}

// normalizeTimestamps 把可空的写入时间补成 UTC：零值表示「现在就写」，
// 非零值必须归一成 UTC，否则 SQLite 里会混进本地时区的时间戳。
func normalizeTimestamps(capturedAt, createdAt, now time.Time) (time.Time, time.Time) {
	if capturedAt.IsZero() {
		capturedAt = now
	}
	if createdAt.IsZero() {
		createdAt = now
	}
	return capturedAt.UTC(), createdAt.UTC()
}

func normalizeStorageBackend(backend string) string {
	if strings.TrimSpace(backend) == "" {
		return filestore.BackendLocal
	}
	return strings.TrimSpace(backend)
}

func defaultJSON(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

// =========================================================================
// Recognition Operations
// =========================================================================

func toCreateRecognitionParams(rec *Recognition) sqlcgen.CreateRecognitionParams {
	return sqlcgen.CreateRecognitionParams{
		ID:               rec.ID,
		CameraID:         rec.CameraID,
		AlgorithmID:      toNullString(rec.AlgorithmID),
		AlgorithmName:    rec.AlgorithmName,
		AlgorithmVersion: rec.AlgorithmVersion,
		Pts:              rec.PTS,
		TrackID:          rec.TrackID,
		PersonID:         toNullString(rec.PersonID),
		PersonName:       rec.PersonName,
		MatchedFaceID:    rec.MatchedFaceID,
		Matched:          rec.Matched,
		Similarity:       rec.Similarity,
		CandidatesJson:   defaultJSON(rec.CandidatesJSON, "[]"),
		FaceImagePath:    rec.FaceImagePath,
		GalleryImagePath: rec.GalleryImagePath,
		ImagePath:        rec.ImagePath,
		BoxJson:          defaultJSON(rec.BoxJSON, "[]"),
		BodyBoxJson:      defaultJSON(rec.BodyBoxJSON, "[]"),
		AttributesJson:   defaultJSON(rec.AttributesJSON, "{}"),
		CapturedAt:       rec.CapturedAt,
		CreatedAt:        rec.CreatedAt,
		PersonExternalID: rec.PersonExternalID,
		FeatureVector:    rec.FeatureVector,
		LandmarksJson:    defaultJSON(rec.LandmarksJSON, "[]"),
		ClipID:           toNullString(rec.ClipID),
		ClipOffsetMs:     toNullInt64(rec.ClipOffsetMS),
		StorageBackend:   rec.StorageBackend,
	}
}

// CreateRecognition inserts a single recognition record.
func (s *Store) CreateRecognition(ctx context.Context, rec *Recognition) error {
	if rec == nil {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	rec.StorageBackend = normalizeStorageBackend(rec.StorageBackend)
	rec.CapturedAt, rec.CreatedAt = normalizeTimestamps(rec.CapturedAt, rec.CreatedAt, time.Now().UTC())
	return sqlcgen.New(db).CreateRecognition(ctx, toCreateRecognitionParams(rec))
}

// CreateRecognitionBatch inserts multiple recognition records in a single transaction.
func (s *Store) CreateRecognitionBatch(ctx context.Context, recs []*Recognition) error {
	valid := make([]*Recognition, 0, len(recs))
	now := time.Now().UTC()
	for _, r := range recs {
		if r == nil {
			continue
		}
		r.StorageBackend = normalizeStorageBackend(r.StorageBackend)
		r.CapturedAt, r.CreatedAt = normalizeTimestamps(r.CapturedAt, r.CreatedAt, now)
		valid = append(valid, r)
	}
	if len(valid) == 0 {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		for _, r := range valid {
			if err := q.CreateRecognition(ctx, toCreateRecognitionParams(r)); err != nil {
				return err
			}
		}
		return nil
	})
}

const recognitionListColumns = `id, camera_id, algorithm_id, algorithm_name, algorithm_version,
	pts, track_id, person_id, person_name, matched_face_id, matched,
	similarity, candidates_json, face_image_path, gallery_image_path,
	image_path, box_json, body_box_json, attributes_json,
	captured_at, created_at, person_external_id,
	landmarks_json, clip_id, clip_offset_ms, storage_backend`

func scanRecognitionSummary(rows *sql.Rows) (Recognition, error) {
	var (
		rec          Recognition
		algID        sql.NullString
		personID     sql.NullString
		clipID       sql.NullString
		clipOffsetMS sql.NullInt64
	)
	if err := rows.Scan(
		&rec.ID, &rec.CameraID, &algID, &rec.AlgorithmName, &rec.AlgorithmVersion,
		&rec.PTS, &rec.TrackID, &personID, &rec.PersonName, &rec.MatchedFaceID, &rec.Matched,
		&rec.Similarity, &rec.CandidatesJSON, &rec.FaceImagePath, &rec.GalleryImagePath,
		&rec.ImagePath, &rec.BoxJSON, &rec.BodyBoxJSON, &rec.AttributesJSON,
		&rec.CapturedAt, &rec.CreatedAt, &rec.PersonExternalID,
		&rec.LandmarksJSON, &clipID, &clipOffsetMS, &rec.StorageBackend,
	); err != nil {
		return Recognition{}, err
	}
	rec.AlgorithmID = fromNullString(algID)
	rec.PersonID = fromNullString(personID)
	rec.ClipID = fromNullString(clipID)
	rec.ClipOffsetMS = fromNullInt64(clipOffsetMS)
	return rec, nil
}

// ListRecognitions returns filtered and paginated recognition records.
func (s *Store) ListRecognitions(ctx context.Context, filter RecognitionFilter) ([]Recognition, int64, error) {
	db, err := s.db()
	if err != nil {
		return nil, 0, err
	}
	if filter.Dedup {
		return s.listDedupedRecognitions(ctx, db, filter)
	}
	window := normalizePageWindow(filter.Window)
	where, args := recognitionWhere(filter)

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var total int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM recognitions WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	queryArgs := append(append([]any{}, args...), window.PageSize, window.Offset)
	rows, err := tx.QueryContext(ctx,
		"SELECT "+recognitionListColumns+" FROM recognitions WHERE "+where+
			" ORDER BY captured_at DESC, id DESC LIMIT ? OFFSET ?",
		queryArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := []Recognition{}
	for rows.Next() {
		rec, err := scanRecognitionSummary(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// recognitionWhere 把过滤器翻译成 SQL 条件。所有片段都是常量，只有值走占位符。
func recognitionWhere(filter RecognitionFilter) (string, []any) {
	conditions := []string{"1=1"}
	args := make([]any, 0, 6)
	if filter.CameraID != "" {
		conditions = append(conditions, "camera_id = ?")
		args = append(args, filter.CameraID)
	}
	if filter.PersonID != "" {
		conditions = append(conditions, "person_id = ?")
		args = append(args, filter.PersonID)
	}
	if filter.PersonExternalID != "" {
		conditions = append(conditions, "person_external_id = ?")
		args = append(args, filter.PersonExternalID)
	}
	if filter.Search != "" {
		pattern := "%" + database.EscapeLike(filter.Search) + "%"
		conditions = append(conditions, `(person_name LIKE ? ESCAPE '\' OR person_external_id LIKE ? ESCAPE '\')`)
		args = append(args, pattern, pattern)
	}
	if filter.Matched != nil {
		conditions = append(conditions, "matched = ?")
		args = append(args, *filter.Matched)
	}
	if filter.StartTime != nil {
		conditions = append(conditions, "captured_at >= ?")
		args = append(args, filter.StartTime.UTC())
	}
	if filter.EndTime != nil {
		conditions = append(conditions, "captured_at <= ?")
		args = append(args, filter.EndTime.UTC())
	}
	return strings.Join(conditions, " AND "), args
}

// recognitionDedupCTE 在当前筛选结果上按「相机 + 人员」分组，每组只保留最新的一条作为代表行。
const recognitionDedupCTE = `
WITH filtered AS (
	SELECT id, camera_id, captured_at,
		CASE
			WHEN person_id IS NOT NULL AND person_id <> '' THEN 'p:' || camera_id || ':' || person_id
			WHEN person_external_id IS NOT NULL AND person_external_id <> '' THEN 'e:' || camera_id || ':' || person_external_id
			WHEN track_id > 0 THEN 't:' || camera_id || ':' || COALESCE(algorithm_id, '') || ':' || track_id
			ELSE 'id:' || id
		END AS dedup_key
	FROM recognitions
	WHERE %s
),
representatives AS (
	SELECT id, captured_at
	FROM (
		SELECT id, captured_at,
			ROW_NUMBER() OVER (
				PARTITION BY dedup_key
				ORDER BY captured_at DESC, id DESC
			) AS rn
		FROM filtered
	)
	WHERE rn = 1
)`

func (s *Store) listDedupedRecognitions(ctx context.Context, db *sql.DB, filter RecognitionFilter) ([]Recognition, int64, error) {
	window := normalizePageWindow(filter.Window)
	where, args := recognitionWhere(filter)
	cte := fmt.Sprintf(recognitionDedupCTE, where)

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var total int64
	if err := tx.QueryRowContext(ctx, cte+` SELECT COUNT(*) FROM representatives`, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	queryArgs := append(append([]any{}, args...), window.PageSize, window.Offset)
	rows, err := tx.QueryContext(ctx,
		cte+` SELECT `+recognitionListColumns+` FROM recognitions WHERE id IN (
			SELECT id FROM representatives ORDER BY captured_at DESC, id DESC LIMIT ? OFFSET ?
		) ORDER BY captured_at DESC, id DESC`,
		queryArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := []Recognition{}
	for rows.Next() {
		rec, err := scanRecognitionSummary(rows)
		if err != nil {
			return nil, 0, err
		}
		items = append(items, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// GetRecognitionByID retrieves a recognition by its primary key.
func (s *Store) GetRecognitionByID(ctx context.Context, id string) (*Recognition, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetRecognitionByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rec := mapRecognition(row)
	return &rec, nil
}

// =========================================================================
// Alarm Operations
// =========================================================================

func toCreateAlarmParams(alarm *Alarm) sqlcgen.CreateAlarmParams {
	return sqlcgen.CreateAlarmParams{
		ID:               alarm.ID,
		CameraID:         alarm.CameraID,
		AlgorithmID:      toNullString(alarm.AlgorithmID),
		AlgorithmName:    alarm.AlgorithmName,
		AlgorithmVersion: alarm.AlgorithmVersion,
		AlarmType:        alarm.AlarmType,
		Score:            alarm.Score,
		BoxJson:          defaultJSON(alarm.BoxJSON, "[]"),
		ImagePath:        alarm.ImagePath,
		CropPath:         alarm.CropPath,
		ExtraJson:        defaultJSON(alarm.ExtraJSON, "{}"),
		Pts:              alarm.PTS,
		CapturedAt:       alarm.CapturedAt,
		CreatedAt:        alarm.CreatedAt,
		ClipID:           toNullString(alarm.ClipID),
		ClipOffsetMs:     toNullInt64(alarm.ClipOffsetMS),
		StorageBackend:   alarm.StorageBackend,
	}
}

// CreateAlarm inserts a single alarm record.
func (s *Store) CreateAlarm(ctx context.Context, alarm *Alarm) error {
	if alarm == nil {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	alarm.StorageBackend = normalizeStorageBackend(alarm.StorageBackend)
	alarm.CapturedAt, alarm.CreatedAt = normalizeTimestamps(alarm.CapturedAt, alarm.CreatedAt, time.Now().UTC())
	return sqlcgen.New(db).CreateAlarm(ctx, toCreateAlarmParams(alarm))
}

// CreateAlarmBatch inserts multiple alarm records in a single transaction.
func (s *Store) CreateAlarmBatch(ctx context.Context, alarms []*Alarm) error {
	valid := make([]*Alarm, 0, len(alarms))
	now := time.Now().UTC()
	for _, a := range alarms {
		if a == nil {
			continue
		}
		a.StorageBackend = normalizeStorageBackend(a.StorageBackend)
		a.CapturedAt, a.CreatedAt = normalizeTimestamps(a.CapturedAt, a.CreatedAt, now)
		valid = append(valid, a)
	}
	if len(valid) == 0 {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		for _, a := range valid {
			if err := q.CreateAlarm(ctx, toCreateAlarmParams(a)); err != nil {
				return err
			}
		}
		return nil
	})
}

const alarmListColumns = `id, camera_id, algorithm_id, algorithm_name, algorithm_version,
	alarm_type, score, box_json, image_path, crop_path, extra_json,
	pts, captured_at, created_at, clip_id, clip_offset_ms, storage_backend`

// ListAlarms returns filtered and paginated alarm records.
func (s *Store) ListAlarms(ctx context.Context, filter AlarmFilter) ([]Alarm, int64, error) {
	db, err := s.db()
	if err != nil {
		return nil, 0, err
	}
	window := normalizePageWindow(filter.Window)

	conditions := []string{"1=1"}
	args := make([]any, 0, 4)
	if filter.CameraID != "" {
		conditions = append(conditions, "camera_id = ?")
		args = append(args, filter.CameraID)
	}
	if filter.AlarmType != "" {
		conditions = append(conditions, "alarm_type = ?")
		args = append(args, filter.AlarmType)
	}
	if filter.StartTime != nil {
		conditions = append(conditions, "captured_at >= ?")
		args = append(args, filter.StartTime.UTC())
	}
	if filter.EndTime != nil {
		conditions = append(conditions, "captured_at <= ?")
		args = append(args, filter.EndTime.UTC())
	}
	where := strings.Join(conditions, " AND ")

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var total int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM alarms WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	queryArgs := append(append([]any{}, args...), window.PageSize, window.Offset)
	rows, err := tx.QueryContext(ctx,
		"SELECT "+alarmListColumns+" FROM alarms WHERE "+where+
			" ORDER BY captured_at DESC, id DESC LIMIT ? OFFSET ?",
		queryArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := []Alarm{}
	for rows.Next() {
		var row sqlcgen.Alarm
		if err := rows.Scan(
			&row.ID, &row.CameraID, &row.AlgorithmID, &row.AlgorithmName, &row.AlgorithmVersion,
			&row.AlarmType, &row.Score, &row.BoxJson, &row.ImagePath, &row.CropPath, &row.ExtraJson,
			&row.Pts, &row.CapturedAt, &row.CreatedAt, &row.ClipID, &row.ClipOffsetMs, &row.StorageBackend,
		); err != nil {
			return nil, 0, err
		}
		items = append(items, mapAlarm(row))
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// GetAlarmByID retrieves an alarm by its primary key.
func (s *Store) GetAlarmByID(ctx context.Context, id string) (*Alarm, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetAlarmByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	alarm := mapAlarm(row)
	return &alarm, nil
}

// =========================================================================
// Capture Operations
// =========================================================================

func toCreateCaptureParams(cap *Capture) sqlcgen.CreateCaptureParams {
	return sqlcgen.CreateCaptureParams{
		ID:               cap.ID,
		CameraID:         cap.CameraID,
		TargetType:       cap.TargetType,
		TrackID:          cap.TrackID,
		Score:            cap.Score,
		BoxJson:          defaultJSON(cap.BoxJSON, "[]"),
		CropPath:         cap.CropPath,
		ImagePath:        cap.ImagePath,
		AttributesJson:   defaultJSON(cap.AttributesJSON, "{}"),
		Pts:              cap.PTS,
		CapturedAt:       cap.CapturedAt,
		CreatedAt:        cap.CreatedAt,
		AlgorithmID:      toNullString(cap.AlgorithmID),
		AlgorithmName:    cap.AlgorithmName,
		AlgorithmVersion: cap.AlgorithmVersion,
		LandmarksJson:    defaultJSON(cap.LandmarksJSON, "[]"),
		StorageBackend:   cap.StorageBackend,
	}
}

// CreateCapture inserts a single capture record.
func (s *Store) CreateCapture(ctx context.Context, cap *Capture) error {
	if cap == nil {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	cap.StorageBackend = normalizeStorageBackend(cap.StorageBackend)
	cap.CapturedAt, cap.CreatedAt = normalizeTimestamps(cap.CapturedAt, cap.CreatedAt, time.Now().UTC())
	return sqlcgen.New(db).CreateCapture(ctx, toCreateCaptureParams(cap))
}

// CreateCaptureBatch inserts multiple capture records in a single transaction.
func (s *Store) CreateCaptureBatch(ctx context.Context, caps []*Capture) error {
	valid := make([]*Capture, 0, len(caps))
	now := time.Now().UTC()
	for _, c := range caps {
		if c == nil {
			continue
		}
		c.StorageBackend = normalizeStorageBackend(c.StorageBackend)
		c.CapturedAt, c.CreatedAt = normalizeTimestamps(c.CapturedAt, c.CreatedAt, now)
		valid = append(valid, c)
	}
	if len(valid) == 0 {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		for _, c := range valid {
			if err := q.CreateCapture(ctx, toCreateCaptureParams(c)); err != nil {
				return err
			}
		}
		return nil
	})
}

const captureListColumns = `id, camera_id, target_type, track_id, score, box_json, crop_path,
	image_path, attributes_json, pts, captured_at, created_at,
	algorithm_id, algorithm_name, algorithm_version, landmarks_json, storage_backend`

// ListCaptures returns filtered and paginated capture records.
func (s *Store) ListCaptures(ctx context.Context, filter CaptureFilter) ([]Capture, int64, error) {
	db, err := s.db()
	if err != nil {
		return nil, 0, err
	}
	window := normalizePageWindow(filter.Window)

	conditions := []string{"1=1"}
	args := make([]any, 0, 4)
	if filter.CameraID != "" {
		conditions = append(conditions, "camera_id = ?")
		args = append(args, filter.CameraID)
	}
	if filter.TargetType != "" {
		conditions = append(conditions, "target_type = ?")
		args = append(args, filter.TargetType)
	}
	if filter.StartTime != nil {
		conditions = append(conditions, "captured_at >= ?")
		args = append(args, filter.StartTime.UTC())
	}
	if filter.EndTime != nil {
		conditions = append(conditions, "captured_at <= ?")
		args = append(args, filter.EndTime.UTC())
	}
	where := strings.Join(conditions, " AND ")

	tx, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var total int64
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM captures WHERE "+where, args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	queryArgs := append(append([]any{}, args...), window.PageSize, window.Offset)
	rows, err := tx.QueryContext(ctx,
		"SELECT "+captureListColumns+" FROM captures WHERE "+where+
			" ORDER BY captured_at DESC, id DESC LIMIT ? OFFSET ?",
		queryArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()

	items := []Capture{}
	for rows.Next() {
		var row sqlcgen.Capture
		if err := rows.Scan(
			&row.ID, &row.CameraID, &row.TargetType, &row.TrackID, &row.Score, &row.BoxJson, &row.CropPath,
			&row.ImagePath, &row.AttributesJson, &row.Pts, &row.CapturedAt, &row.CreatedAt,
			&row.AlgorithmID, &row.AlgorithmName, &row.AlgorithmVersion, &row.LandmarksJson, &row.StorageBackend,
		); err != nil {
			return nil, 0, err
		}
		items = append(items, mapCapture(row))
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	if err := tx.Commit(); err != nil {
		return nil, 0, err
	}
	return items, total, nil
}

// GetCaptureByID retrieves a capture by its primary key.
func (s *Store) GetCaptureByID(ctx context.Context, id string) (*Capture, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetCaptureByID(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	cap := mapCapture(row)
	return &cap, nil
}

// ListDistinctAlarmTypes returns all unique non-empty alarm types sorted alphabetically.
func (s *Store) ListDistinctAlarmTypes(ctx context.Context) ([]string, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	return sqlcgen.New(db).ListDistinctAlarmTypes(ctx)
}

// ListDistinctTargetTypes returns all unique non-empty capture target types sorted alphabetically.
func (s *Store) ListDistinctTargetTypes(ctx context.Context) ([]string, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	return sqlcgen.New(db).ListDistinctTargetTypes(ctx)
}

func mapRecognition(row sqlcgen.Recognition) Recognition {
	return Recognition{
		ID:               row.ID,
		CameraID:         row.CameraID,
		AlgorithmID:      fromNullString(row.AlgorithmID),
		AlgorithmName:    row.AlgorithmName,
		AlgorithmVersion: row.AlgorithmVersion,
		PTS:              row.Pts,
		TrackID:          row.TrackID,
		PersonID:         fromNullString(row.PersonID),
		PersonExternalID: row.PersonExternalID,
		PersonName:       row.PersonName,
		MatchedFaceID:    row.MatchedFaceID,
		Matched:          row.Matched,
		Similarity:       row.Similarity,
		CandidatesJSON:   row.CandidatesJson,
		FaceImagePath:    row.FaceImagePath,
		GalleryImagePath: row.GalleryImagePath,
		ImagePath:        row.ImagePath,
		BoxJSON:          row.BoxJson,
		BodyBoxJSON:      row.BodyBoxJson,
		LandmarksJSON:    row.LandmarksJson,
		AttributesJSON:   row.AttributesJson,
		FeatureVector:    row.FeatureVector,
		ClipID:           fromNullString(row.ClipID),
		ClipOffsetMS:     fromNullInt64(row.ClipOffsetMs),
		StorageBackend:   row.StorageBackend,
		CapturedAt:       row.CapturedAt,
		CreatedAt:        row.CreatedAt,
	}
}

func mapAlarm(row sqlcgen.Alarm) Alarm {
	return Alarm{
		ID:               row.ID,
		CameraID:         row.CameraID,
		AlgorithmID:      fromNullString(row.AlgorithmID),
		AlgorithmName:    row.AlgorithmName,
		AlgorithmVersion: row.AlgorithmVersion,
		AlarmType:        row.AlarmType,
		Score:            row.Score,
		BoxJSON:          row.BoxJson,
		ImagePath:        row.ImagePath,
		CropPath:         row.CropPath,
		ExtraJSON:        row.ExtraJson,
		PTS:              row.Pts,
		StorageBackend:   row.StorageBackend,
		CapturedAt:       row.CapturedAt,
		CreatedAt:        row.CreatedAt,
		ClipID:           fromNullString(row.ClipID),
		ClipOffsetMS:     fromNullInt64(row.ClipOffsetMs),
	}
}

func mapCapture(row sqlcgen.Capture) Capture {
	return Capture{
		ID:               row.ID,
		CameraID:         row.CameraID,
		AlgorithmID:      fromNullString(row.AlgorithmID),
		AlgorithmName:    row.AlgorithmName,
		AlgorithmVersion: row.AlgorithmVersion,
		TargetType:       row.TargetType,
		TrackID:          row.TrackID,
		Score:            row.Score,
		BoxJSON:          row.BoxJson,
		CropPath:         row.CropPath,
		ImagePath:        row.ImagePath,
		AttributesJSON:   row.AttributesJson,
		PTS:              row.Pts,
		LandmarksJSON:    row.LandmarksJson,
		StorageBackend:   row.StorageBackend,
		CapturedAt:       row.CapturedAt,
		CreatedAt:        row.CreatedAt,
	}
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

func toNullInt64(v *int64) sql.NullInt64 {
	if v == nil {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: *v, Valid: true}
}

func fromNullInt64(ni sql.NullInt64) *int64 {
	if !ni.Valid {
		return nil
	}
	v := ni.Int64
	return &v
}
