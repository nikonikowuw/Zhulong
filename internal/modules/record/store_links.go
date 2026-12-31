package record

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
	"gorm.io/gorm"
)

// GalleryFaceRef is the local identity behind one enrolled face, resolved from the
// person domain via GalleryFaceReader. A zero value means the face is not (or no
// longer) in the local gallery.
type GalleryFaceRef struct {
	ImagePath        string
	PersonRowID      string
	PersonExternalID string
	PersonName       string
}

// BackfillPersonExternalID fills in the business-key snapshot of recognitions that
// were captured before their person had one.
//
// Only empty snapshots are written: a non-empty value records the identity as it was
// at capture time, and the person domain makes the business key immutable once set,
// so rewriting it is never legitimate. Returns the number of rows touched.
func (s *Store) BackfillPersonExternalID(ctx context.Context, personRowID, externalID string) (int64, error) {
	if personRowID == "" || externalID == "" {
		return 0, nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return 0, err
	}
	rows, err := gorm.G[Recognition](db).
		Where("person_id = ? AND person_external_id = ?", personRowID, "").
		Update(ctx, "person_external_id", externalID)
	if err != nil {
		return 0, fmt.Errorf("backfill recognition person_external_id: %w", err)
	}
	return int64(rows), nil
}

// ClearRecordSnapshotPaths clears image_path, crop_path, and face_image_path for a
// record when snapshot generation fails.
func (s *Store) ClearRecordSnapshotPaths(ctx context.Context, table, id string) error {
	if id == "" {
		return nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	switch table {
	case tableCaptures:
		return db.Model(&Capture{}).Where("id = ?", id).Updates(map[string]any{
			"image_path": "",
			"crop_path":  "",
		}).Error
	case tableAlarms:
		return db.Model(&Alarm{}).Where("id = ?", id).Updates(map[string]any{
			"image_path": "",
			"crop_path":  "",
		}).Error
	case tableRecognitions:
		return db.Model(&Recognition{}).Where("id = ?", id).Updates(map[string]any{
			"image_path":      "",
			"face_image_path": "",
		}).Error
	default:
		// 未知表名曾经静默返回 nil，等于「路径清空成功了」；调用方据此认为
		// 已没有悬空引用。这里必须报错，让误传的表名在日志里暴露。
		return fmt.Errorf("clear snapshot paths: unsupported table %q", table)
	}
}

// ClearRecordSnapshotColumn clears a single failed output column on a record
// row when snapshot capture partially succeeds (e.g., full frame saved, crop
// failed) so no dangling path remains in SQLite.
func (s *Store) ClearRecordSnapshotColumn(ctx context.Context, table, id, column string) error {
	if id == "" {
		return nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	switch table {
	case tableCaptures:
		if column != "image_path" && column != "crop_path" {
			return fmt.Errorf("clear snapshot column: unsupported column %q for %s", column, table)
		}
		return db.Model(&Capture{}).Where("id = ?", id).Update(column, "").Error
	case tableAlarms:
		if column != "image_path" && column != "crop_path" {
			return fmt.Errorf("clear snapshot column: unsupported column %q for %s", column, table)
		}
		return db.Model(&Alarm{}).Where("id = ?", id).Update(column, "").Error
	case tableRecognitions:
		if column != "image_path" && column != "face_image_path" {
			return fmt.Errorf("clear snapshot column: unsupported column %q for %s", column, table)
		}
		return db.Model(&Recognition{}).Where("id = ?", id).Update(column, "").Error
	default:
		return fmt.Errorf("clear snapshot column: unsupported table %q", table)
	}
}

// ErrClipEventNotFound reports that the target alarm or recognition row does not
// exist when attaching an event clip.
var ErrClipEventNotFound = errors.New("record: clip event not found")

// AttachClip binds an event_clips ID and offset to an alarm or recognition row.
func (s *Store) AttachClip(ctx context.Context, kind, eventID, clipID string, offsetMS int64) error {
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	var res *gorm.DB
	switch kind {
	case tableAlarms, "alarm":
		res = db.Model(&Alarm{}).Where("id = ?", eventID).Updates(map[string]any{
			"clip_id":        clipID,
			"clip_offset_ms": offsetMS,
		})
	case tableRecognitions, "recognition":
		res = db.Model(&Recognition{}).Where("id = ?", eventID).Updates(map[string]any{
			"clip_id":        clipID,
			"clip_offset_ms": offsetMS,
		})
	default:
		return fmt.Errorf("attach clip: unknown event kind %q", kind)
	}
	if res.Error != nil {
		return fmt.Errorf("attach clip to %s %q: %w", kind, eventID, res.Error)
	}
	if res.RowsAffected == 0 {
		return fmt.Errorf("%w: %s %q", ErrClipEventNotFound, kind, eventID)
	}
	return nil
}

// ListRemoteRecognitions returns recognitions stored on backend, optionally captured before before.
func (s *Store) ListRemoteRecognitions(ctx context.Context, backend string, before *time.Time, limit int) ([]Recognition, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	query := db.Model(&Recognition{}).
		Select("id, image_path, face_image_path, captured_at").
		Where("storage_backend = ?", backend)
	if before != nil {
		query = query.Where("captured_at < ?", *before)
	}
	var rows []Recognition
	if err := query.Order("captured_at ASC, id ASC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListRemoteCaptures returns captures stored on backend, optionally captured before before.
func (s *Store) ListRemoteCaptures(ctx context.Context, backend string, before *time.Time, limit int) ([]Capture, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	query := db.Model(&Capture{}).
		Select("id, image_path, crop_path, captured_at").
		Where("storage_backend = ?", backend)
	if before != nil {
		query = query.Where("captured_at < ?", *before)
	}
	var rows []Capture
	if err := query.Order("captured_at ASC, id ASC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// ListLocalRecognitions returns recognition rows whose snapshots are still marked as local.
func (s *Store) ListLocalRecognitions(ctx context.Context) ([]Recognition, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	var rows []Recognition
	if err := db.Model(&Recognition{}).
		Select("id, image_path, face_image_path").
		Where("storage_backend = ?", filestore.BackendLocal).
		Order("captured_at ASC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("query local recognitions: %w", err)
	}
	return rows, nil
}

// ListLocalCaptures returns capture rows whose snapshots are still marked as local.
func (s *Store) ListLocalCaptures(ctx context.Context) ([]Capture, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	var rows []Capture
	if err := db.Model(&Capture{}).
		Select("id, image_path, crop_path").
		Where("storage_backend = ?", filestore.BackendLocal).
		Order("captured_at ASC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("query local captures: %w", err)
	}
	return rows, nil
}

// ListLocalAlarms returns alarm rows whose snapshots are still marked as local.
func (s *Store) ListLocalAlarms(ctx context.Context) ([]Alarm, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	var rows []Alarm
	if err := db.Model(&Alarm{}).
		Select("id, image_path, crop_path").
		Where("storage_backend = ?", filestore.BackendLocal).
		Order("captured_at ASC, id ASC").
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("query local alarms: %w", err)
	}
	return rows, nil
}

// MarkSnapshotMigrated transitions a local record row to the remote backend.
func (s *Store) MarkSnapshotMigrated(ctx context.Context, table, id, backend string) error {
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	switch table {
	case tableRecognitions:
		return db.Model(&Recognition{}).
			Where("id = ? AND storage_backend = ?", id, filestore.BackendLocal).
			Update("storage_backend", backend).Error
	case tableCaptures:
		return db.Model(&Capture{}).
			Where("id = ? AND storage_backend = ?", id, filestore.BackendLocal).
			Update("storage_backend", backend).Error
	case tableAlarms:
		return db.Model(&Alarm{}).
			Where("id = ? AND storage_backend = ?", id, filestore.BackendLocal).
			Update("storage_backend", backend).Error
	default:
		return fmt.Errorf("mark snapshot migrated: unsupported table %q", table)
	}
}

// TrajectoryPoint projects one capture or recognition hit for spatial trajectory reconstruction.
type TrajectoryPoint struct {
	CapturedAt time.Time `gorm:"column:captured_at"`
	CameraID   string    `gorm:"column:camera_id"`
	CropPath   string    `gorm:"column:crop_path"`
	ImagePath  string    `gorm:"column:image_path"`
	Details    string    `gorm:"column:details"`
	Score      float64   `gorm:"column:score"`
}

// QueryVehicleTrajectoryPoints retrieves vehicle captures matching the plate substring
// for the given cameras and inclusive UTC window. It owns the attributes_json schema path.
func (s *Store) QueryVehicleTrajectoryPoints(
	ctx context.Context,
	cameraIDs []string,
	plateQuery string,
	start, end time.Time,
) ([]TrajectoryPoint, error) {
	if len(cameraIDs) == 0 {
		return []TrajectoryPoint{}, nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	pattern := "%" + database.EscapeLike(plateQuery) + "%"
	points := []TrajectoryPoint{}
	err = db.Table(tableCaptures).
		Select(
			"camera_id, score, crop_path, image_path, "+
				"COALESCE(json_extract(attributes_json, '$.plate_number'), '') AS details, captured_at",
		).
		Where("target_type = 'vehicle'").
		Where("camera_id IN (?)", cameraIDs).
		Where("captured_at >= ? AND captured_at <= ?", start, end).
		Where(`json_extract(attributes_json, '$.plate_number') LIKE ? ESCAPE '\'`, pattern).
		Order("captured_at ASC").
		Scan(&points).Error
	return points, err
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
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	points := []TrajectoryPoint{}
	err = db.Table(tableRecognitions).
		Select(
			"camera_id, similarity AS score, face_image_path AS crop_path, "+
				"image_path, person_name AS details, captured_at",
		).
		Where("camera_id IN (?)", cameraIDs).
		Where("captured_at >= ? AND captured_at <= ?", start, end).
		Where("(person_id = ? OR person_external_id = ?)", personKey, personKey).
		Where("matched = ?", true).
		Order("captured_at ASC").
		Scan(&points).Error
	return points, err
}
