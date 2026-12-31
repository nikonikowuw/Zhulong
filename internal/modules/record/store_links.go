package record

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/modules/record/internal/sqlcgen"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
)

// GalleryFaceRef is the local identity behind one enrolled face, resolved from the
// person domain via GalleryFaceReader.
type GalleryFaceRef struct {
	ImagePath        string
	PersonRowID      string
	PersonExternalID string
	PersonName       string
}

// BackfillPersonExternalID fills in the business-key snapshot of recognitions that
// were captured before their person had one.
func (s *Store) BackfillPersonExternalID(ctx context.Context, personRowID, externalID string) (int64, error) {
	if personRowID == "" || externalID == "" {
		return 0, nil
	}
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	rows, err := sqlcgen.New(db).BackfillRecognitionPersonExternalID(ctx, sqlcgen.BackfillRecognitionPersonExternalIDParams{
		PersonExternalID: externalID,
		PersonID:         sql.NullString{String: personRowID, Valid: true},
	})
	if err != nil {
		return 0, fmt.Errorf("backfill recognition person_external_id: %w", err)
	}
	return rows, nil
}

// ClearRecordSnapshotPaths clears image_path, crop_path, and face_image_path for a
// record when snapshot generation fails.
func (s *Store) ClearRecordSnapshotPaths(ctx context.Context, table, id string) error {
	if id == "" {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	q := sqlcgen.New(db)
	switch table {
	case tableCaptures:
		return q.ClearCaptureSnapshotPaths(ctx, id)
	case tableAlarms:
		return q.ClearAlarmSnapshotPaths(ctx, id)
	case tableRecognitions:
		return q.ClearRecognitionSnapshotPaths(ctx, id)
	default:
		return fmt.Errorf("clear snapshot paths: unsupported table %q", table)
	}
}

// ClearRecordSnapshotColumn clears a single failed output column on a record row.
func (s *Store) ClearRecordSnapshotColumn(ctx context.Context, table, id, column string) error {
	if id == "" {
		return nil
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	q := sqlcgen.New(db)
	switch table {
	case tableCaptures:
		switch column {
		case "image_path":
			return q.ClearCaptureImagePath(ctx, id)
		case "crop_path":
			return q.ClearCaptureCropPath(ctx, id)
		default:
			return fmt.Errorf("clear snapshot column: unsupported column %q for %s", column, table)
		}
	case tableAlarms:
		switch column {
		case "image_path":
			return q.ClearAlarmImagePath(ctx, id)
		case "crop_path":
			return q.ClearAlarmCropPath(ctx, id)
		default:
			return fmt.Errorf("clear snapshot column: unsupported column %q for %s", column, table)
		}
	case tableRecognitions:
		switch column {
		case "image_path":
			return q.ClearRecognitionImagePath(ctx, id)
		case "face_image_path":
			return q.ClearRecognitionFaceImagePath(ctx, id)
		default:
			return fmt.Errorf("clear snapshot column: unsupported column %q for %s", column, table)
		}
	default:
		return fmt.Errorf("clear snapshot column: unsupported table %q", table)
	}
}

// ErrClipEventNotFound reports that the target alarm or recognition row does not
// exist when attaching an event clip.
var ErrClipEventNotFound = errors.New("record: clip event not found")

// AttachClip binds an event_clips ID and offset to an alarm or recognition row.
func (s *Store) AttachClip(ctx context.Context, kind, eventID, clipID string, offsetMS int64) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	q := sqlcgen.New(db)
	var (
		affected int64
		execErr  error
	)
	switch kind {
	case tableAlarms, "alarm":
		affected, execErr = q.AttachAlarmClip(ctx, sqlcgen.AttachAlarmClipParams{
			ClipID:       sql.NullString{String: clipID, Valid: true},
			ClipOffsetMs: sql.NullInt64{Int64: offsetMS, Valid: true},
			ID:           eventID,
		})
	case tableRecognitions, "recognition":
		affected, execErr = q.AttachRecognitionClip(ctx, sqlcgen.AttachRecognitionClipParams{
			ClipID:       sql.NullString{String: clipID, Valid: true},
			ClipOffsetMs: sql.NullInt64{Int64: offsetMS, Valid: true},
			ID:           eventID,
		})
	default:
		return fmt.Errorf("attach clip: unknown event kind %q", kind)
	}
	if execErr != nil {
		return fmt.Errorf("attach clip to %s %q: %w", kind, eventID, execErr)
	}
	if affected == 0 {
		return fmt.Errorf("%w: %s %q", ErrClipEventNotFound, kind, eventID)
	}
	return nil
}

// ListRemoteRecognitions returns recognitions stored on backend, optionally captured before before.
func (s *Store) ListRemoteRecognitions(ctx context.Context, backend string, before *time.Time, limit int) ([]Recognition, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	if before != nil {
		rows, err := q.ListRemoteRecognitionsBefore(ctx, sqlcgen.ListRemoteRecognitionsBeforeParams{
			StorageBackend: backend,
			CapturedAt:     *before,
			Limit:          int64(limit),
		})
		if err != nil {
			return nil, err
		}
		out := make([]Recognition, len(rows))
		for i, r := range rows {
			out[i] = Recognition{ID: r.ID, ImagePath: r.ImagePath, FaceImagePath: r.FaceImagePath, CapturedAt: r.CapturedAt}
		}
		return out, nil
	}
	rows, err := q.ListRemoteRecognitions(ctx, sqlcgen.ListRemoteRecognitionsParams{
		StorageBackend: backend,
		Limit:          int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]Recognition, len(rows))
	for i, r := range rows {
		out[i] = Recognition{ID: r.ID, ImagePath: r.ImagePath, FaceImagePath: r.FaceImagePath, CapturedAt: r.CapturedAt}
	}
	return out, nil
}

// ListRemoteCaptures returns captures stored on backend, optionally captured before before.
func (s *Store) ListRemoteCaptures(ctx context.Context, backend string, before *time.Time, limit int) ([]Capture, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	if before != nil {
		rows, err := q.ListRemoteCapturesBefore(ctx, sqlcgen.ListRemoteCapturesBeforeParams{
			StorageBackend: backend,
			CapturedAt:     *before,
			Limit:          int64(limit),
		})
		if err != nil {
			return nil, err
		}
		out := make([]Capture, len(rows))
		for i, r := range rows {
			out[i] = Capture{ID: r.ID, ImagePath: r.ImagePath, CropPath: r.CropPath, CapturedAt: r.CapturedAt}
		}
		return out, nil
	}
	rows, err := q.ListRemoteCaptures(ctx, sqlcgen.ListRemoteCapturesParams{
		StorageBackend: backend,
		Limit:          int64(limit),
	})
	if err != nil {
		return nil, err
	}
	out := make([]Capture, len(rows))
	for i, r := range rows {
		out[i] = Capture{ID: r.ID, ImagePath: r.ImagePath, CropPath: r.CropPath, CapturedAt: r.CapturedAt}
	}
	return out, nil
}

// CountLocalSnapshots counts local recognition, capture, and alarm rows awaiting migration.
func (s *Store) CountLocalSnapshots(ctx context.Context) (int, error) {
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	q := sqlcgen.New(db)
	recCount, err := q.CountLocalRecognitions(ctx)
	if err != nil {
		return 0, fmt.Errorf("count local recognitions: %w", err)
	}
	capCount, err := q.CountLocalCaptures(ctx)
	if err != nil {
		return 0, fmt.Errorf("count local captures: %w", err)
	}
	almCount, err := q.CountLocalAlarms(ctx)
	if err != nil {
		return 0, fmt.Errorf("count local alarms: %w", err)
	}
	return int(recCount + capCount + almCount), nil
}

// ListLocalRecognitionsAfter returns up to limit local recognition rows after (afterAt, afterID).
func (s *Store) ListLocalRecognitionsAfter(
	ctx context.Context,
	afterAt *time.Time,
	afterID string,
	limit int,
) ([]Recognition, error) {
	if limit <= 0 {
		return nil, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	if afterAt == nil {
		rows, err := q.ListLocalRecognitions(ctx, int64(limit))
		if err != nil {
			return nil, fmt.Errorf("query local recognitions: %w", err)
		}
		out := make([]Recognition, len(rows))
		for i, r := range rows {
			out[i] = Recognition{
				ID:            r.ID,
				ImagePath:     r.ImagePath,
				FaceImagePath: r.FaceImagePath,
				CapturedAt:    r.CapturedAt,
			}
		}
		return out, nil
	}
	rows, err := q.ListLocalRecognitionsAfter(ctx, sqlcgen.ListLocalRecognitionsAfterParams{
		CapturedAt:   *afterAt,
		CapturedAt_2: *afterAt,
		ID:           afterID,
		Limit:        int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("query local recognitions after cursor: %w", err)
	}
	out := make([]Recognition, len(rows))
	for i, r := range rows {
		out[i] = Recognition{
			ID:            r.ID,
			ImagePath:     r.ImagePath,
			FaceImagePath: r.FaceImagePath,
			CapturedAt:    r.CapturedAt,
		}
	}
	return out, nil
}

// ListLocalCapturesAfter returns up to limit local capture rows after (afterAt, afterID).
func (s *Store) ListLocalCapturesAfter(
	ctx context.Context,
	afterAt *time.Time,
	afterID string,
	limit int,
) ([]Capture, error) {
	if limit <= 0 {
		return nil, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	if afterAt == nil {
		rows, err := q.ListLocalCaptures(ctx, int64(limit))
		if err != nil {
			return nil, fmt.Errorf("query local captures: %w", err)
		}
		out := make([]Capture, len(rows))
		for i, r := range rows {
			out[i] = Capture{
				ID:         r.ID,
				ImagePath:  r.ImagePath,
				CropPath:   r.CropPath,
				CapturedAt: r.CapturedAt,
			}
		}
		return out, nil
	}
	rows, err := q.ListLocalCapturesAfter(ctx, sqlcgen.ListLocalCapturesAfterParams{
		CapturedAt:   *afterAt,
		CapturedAt_2: *afterAt,
		ID:           afterID,
		Limit:        int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("query local captures after cursor: %w", err)
	}
	out := make([]Capture, len(rows))
	for i, r := range rows {
		out[i] = Capture{
			ID:         r.ID,
			ImagePath:  r.ImagePath,
			CropPath:   r.CropPath,
			CapturedAt: r.CapturedAt,
		}
	}
	return out, nil
}

// ListLocalAlarmsAfter returns up to limit local alarm rows after (afterAt, afterID).
func (s *Store) ListLocalAlarmsAfter(
	ctx context.Context,
	afterAt *time.Time,
	afterID string,
	limit int,
) ([]Alarm, error) {
	if limit <= 0 {
		return nil, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	if afterAt == nil {
		rows, err := q.ListLocalAlarms(ctx, int64(limit))
		if err != nil {
			return nil, fmt.Errorf("query local alarms: %w", err)
		}
		out := make([]Alarm, len(rows))
		for i, r := range rows {
			out[i] = Alarm{
				ID:         r.ID,
				ImagePath:  r.ImagePath,
				CropPath:   r.CropPath,
				CapturedAt: r.CapturedAt,
			}
		}
		return out, nil
	}
	rows, err := q.ListLocalAlarmsAfter(ctx, sqlcgen.ListLocalAlarmsAfterParams{
		CapturedAt:   *afterAt,
		CapturedAt_2: *afterAt,
		ID:           afterID,
		Limit:        int64(limit),
	})
	if err != nil {
		return nil, fmt.Errorf("query local alarms after cursor: %w", err)
	}
	out := make([]Alarm, len(rows))
	for i, r := range rows {
		out[i] = Alarm{
			ID:         r.ID,
			ImagePath:  r.ImagePath,
			CropPath:   r.CropPath,
			CapturedAt: r.CapturedAt,
		}
	}
	return out, nil
}

// MarkSnapshotMigrated transitions a local record row to the remote backend.
func (s *Store) MarkSnapshotMigrated(ctx context.Context, table, id, backend string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	q := sqlcgen.New(db)
	switch table {
	case tableRecognitions:
		return q.MarkRecognitionSnapshotMigrated(ctx, sqlcgen.MarkRecognitionSnapshotMigratedParams{
			StorageBackend: backend,
			ID:             id,
		})
	case tableCaptures:
		return q.MarkCaptureSnapshotMigrated(ctx, sqlcgen.MarkCaptureSnapshotMigratedParams{
			StorageBackend: backend,
			ID:             id,
		})
	case tableAlarms:
		return q.MarkAlarmSnapshotMigrated(ctx, sqlcgen.MarkAlarmSnapshotMigratedParams{
			StorageBackend: backend,
			ID:             id,
		})
	default:
		return fmt.Errorf("mark snapshot migrated: unsupported table %q", table)
	}
}

// TrajectoryPoint projects one capture or recognition hit for spatial trajectory reconstruction.
type TrajectoryPoint struct {
	CapturedAt time.Time
	CameraID   string
	CropPath   string
	ImagePath  string
	Details    string
	Score      float64
}

// QueryVehicleTrajectoryPoints retrieves vehicle captures matching the plate substring
// for the given cameras and inclusive UTC window. It uses parameterized database/sql
// because sqlc's SQLite parser rejects LIKE ? ESCAPE '\'.
func (s *Store) QueryVehicleTrajectoryPoints(
	ctx context.Context,
	cameraIDs []string,
	plateQuery string,
	start, end time.Time,
) ([]TrajectoryPoint, error) {
	if len(cameraIDs) == 0 {
		return []TrajectoryPoint{}, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	placeholders := make([]string, len(cameraIDs))
	args := make([]any, 0, len(cameraIDs)+3)
	for i, id := range cameraIDs {
		placeholders[i] = "?"
		args = append(args, id)
	}
	args = append(args, start, end, "%"+database.EscapeLike(plateQuery)+"%")
	query := `SELECT camera_id, score, crop_path, image_path,
		COALESCE(json_extract(attributes_json, '$.plate_number'), ''), captured_at
		FROM captures
		WHERE target_type = 'vehicle'
		  AND camera_id IN (` + strings.Join(placeholders, ",") + `)
		  AND captured_at >= ? AND captured_at <= ?
		  AND json_extract(attributes_json, '$.plate_number') LIKE ? ESCAPE '\'
		ORDER BY captured_at ASC`
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	points := []TrajectoryPoint{}
	for rows.Next() {
		var p TrajectoryPoint
		if err := rows.Scan(&p.CameraID, &p.Score, &p.CropPath, &p.ImagePath, &p.Details, &p.CapturedAt); err != nil {
			return nil, err
		}
		points = append(points, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return points, nil
}

// QueryPersonTrajectoryPoints retrieves matched person recognitions for the given
// cameras and inclusive UTC window.
func (s *Store) QueryPersonTrajectoryPoints(
	ctx context.Context,
	cameraIDs []string,
	personKey string,
	start, end time.Time,
) ([]TrajectoryPoint, error) {
	if len(cameraIDs) == 0 {
		return []TrajectoryPoint{}, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).QueryPersonTrajectoryPoints(ctx, sqlcgen.QueryPersonTrajectoryPointsParams{
		CameraIds:        cameraIDs,
		CapturedAt:       start,
		CapturedAt_2:     end,
		PersonID:         sql.NullString{String: personKey, Valid: true},
		PersonExternalID: personKey,
	})
	if err != nil {
		return nil, err
	}
	points := make([]TrajectoryPoint, len(rows))
	for i, r := range rows {
		points[i] = TrajectoryPoint{
			CameraID:   r.CameraID,
			Score:      r.Score,
			CropPath:   r.CropPath,
			ImagePath:  r.ImagePath,
			Details:    r.Details,
			CapturedAt: r.CapturedAt,
		}
	}
	return points, nil
}
