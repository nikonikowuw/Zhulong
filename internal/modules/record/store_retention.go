package record

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type retentionCursor struct {
	CapturedAt time.Time
	ID         string
}

type retentionCandidate struct {
	ID            string
	CapturedAt    time.Time
	ImagePath     string
	SecondaryPath string
}

// retentionCandidatesBatch returns expired non-alarm rows in stable cursor order.
func (s *Store) retentionCandidatesBatch(
	ctx context.Context,
	table string,
	cutoff time.Time,
	after *retentionCursor,
	limit int,
) ([]retentionCandidate, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}

	query := db.Table(table)
	switch table {
	case tableRecognitions:
		query = query.Select("id, captured_at, image_path, face_image_path AS secondary_path")
	case tableCaptures:
		query = query.Select("id, captured_at, image_path, crop_path AS secondary_path")
	default:
		return nil, fmt.Errorf("unsupported retention table %q", table)
	}

	query = query.Where("captured_at < ?", cutoff.UTC())
	if after != nil {
		query = query.Where(
			"((captured_at > ?) OR (captured_at = ? AND id > ?))",
			after.CapturedAt.UTC(), after.CapturedAt.UTC(), after.ID,
		)
	}

	rows := []retentionCandidate{}
	if err := query.Order("captured_at ASC, id ASC").Limit(limit).Find(&rows).Error; err != nil {
		return nil, err
	}
	return rows, nil
}

// Pending media delete kinds stored in pending_media_deletes.
const (
	PendingMediaDeleteSnapshot = "snapshot"
	PendingMediaDeleteAlarm    = "alarm"
	PendingMediaDeleteClip     = "clip"
)

// pendingMediaDelete is the durable outbox entry for a snapshot, alarm, or
// event clip whose media files were deleted by the storage cleaner. The row is
// removed only after the corresponding DB reconciliation succeeds.
type pendingMediaDelete struct {
	Kind     string    `gorm:"primaryKey;column:kind"`
	ID       string    `gorm:"primaryKey;column:id"`
	QueuedAt time.Time `gorm:"column:queued_at;not null;default:CURRENT_TIMESTAMP"`
}

func (pendingMediaDelete) TableName() string {
	return "pending_media_deletes"
}

func (s *Store) enqueuePendingMediaDeletes(ctx context.Context, kind string, ids []string) (int64, error) {
	unique := uniqueNonEmpty(ids)
	if len(unique) == 0 {
		return 0, nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return 0, err
	}

	rows := make([]pendingMediaDelete, 0, len(unique))
	for _, id := range unique {
		rows = append(rows, pendingMediaDelete{Kind: kind, ID: id})
	}

	res := db.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(rows, pendingSnapshotDeleteBatchSize)
	if res.Error != nil {
		return 0, res.Error
	}

	return res.RowsAffected, nil
}

func (s *Store) pendingMediaDeleteIDs(ctx context.Context, kind string, limit int) ([]string, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}

	ids := []string{}
	query := db.Model(&pendingMediaDelete{}).Where("kind = ?", kind).Order("queued_at ASC, id ASC")
	if limit > 0 {
		query = query.Limit(limit)
	}
	if err := query.Pluck("id", &ids).Error; err != nil {
		return nil, err
	}

	return ids, nil
}

func (s *Store) clearPendingMediaDeletes(ctx context.Context, kind string, ids []string) (int64, error) {
	unique := uniqueNonEmpty(ids)
	if len(unique) == 0 {
		return 0, nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return 0, err
	}

	res := db.Where("kind = ? AND id IN ?", kind, unique).Delete(&pendingMediaDelete{})
	if res.Error != nil {
		return 0, res.Error
	}

	return res.RowsAffected, nil
}

// enqueuePendingSnapshotDeletes records deleted snapshot IDs before the DB
// cascade is attempted. Duplicate IDs are ignored, so retries are idempotent.
func (s *Store) enqueuePendingSnapshotDeletes(ctx context.Context, ids []string) (int64, error) {
	return s.enqueuePendingMediaDeletes(ctx, PendingMediaDeleteSnapshot, ids)
}

func (s *Store) pendingSnapshotDeleteIDs(ctx context.Context, limit int) ([]string, error) {
	return s.pendingMediaDeleteIDs(ctx, PendingMediaDeleteSnapshot, limit)
}

func (s *Store) clearPendingSnapshotDeletes(ctx context.Context, ids []string) (int64, error) {
	return s.clearPendingMediaDeletes(ctx, PendingMediaDeleteSnapshot, ids)
}

// EnqueueAlarmDeletes durably records emergency-evicted alarm IDs.
func (s *Store) EnqueueAlarmDeletes(ctx context.Context, ids []string) (int64, error) {
	return s.enqueuePendingMediaDeletes(ctx, PendingMediaDeleteAlarm, ids)
}

// EnqueueClipDeletes durably records emergency-evicted event clip IDs.
func (s *Store) EnqueueClipDeletes(ctx context.Context, ids []string) (int64, error) {
	return s.enqueuePendingMediaDeletes(ctx, PendingMediaDeleteClip, ids)
}

// ProcessPendingAlarmDeletes drains queued alarm deletions in FIFO order.
func (s *Store) ProcessPendingAlarmDeletes(ctx context.Context, limit int) (int64, error) {
	batchSize := limit
	if batchSize <= 0 {
		batchSize = pendingSnapshotDeleteBatchSize
	}

	var total int64
	for {
		ids, err := s.pendingMediaDeleteIDs(ctx, PendingMediaDeleteAlarm, batchSize)
		if err != nil {
			return total, err
		}
		if len(ids) == 0 {
			return total, nil
		}
		deleted, err := s.DeleteAlarmsByIDs(ctx, ids)
		if err != nil {
			return total, err
		}
		total += deleted
		if _, err := s.clearPendingMediaDeletes(ctx, PendingMediaDeleteAlarm, ids); err != nil {
			return total, err
		}
		if len(ids) < batchSize {
			return total, nil
		}
	}
}

// ProcessPendingClipDeletes drains queued event clip deletions via reconcile.
func (s *Store) ProcessPendingClipDeletes(
	ctx context.Context,
	limit int,
	reconcile func(context.Context, []string) error,
) (int64, error) {
	if reconcile == nil {
		return 0, nil
	}
	batchSize := limit
	if batchSize <= 0 {
		batchSize = pendingSnapshotDeleteBatchSize
	}

	var total int64
	for {
		ids, err := s.pendingMediaDeleteIDs(ctx, PendingMediaDeleteClip, batchSize)
		if err != nil {
			return total, err
		}
		if len(ids) == 0 {
			return total, nil
		}
		if err := reconcile(ctx, ids); err != nil {
			return total, err
		}
		total += int64(len(ids))
		if _, err := s.clearPendingMediaDeletes(ctx, PendingMediaDeleteClip, ids); err != nil {
			return total, err
		}
		if len(ids) < batchSize {
			return total, nil
		}
	}
}

// deleteRecordsByIDs removes captures and recognitions rows by primary key.
// The two deletes share one transaction so a failure cannot leave only one
// table cleaned.
func (s *Store) deleteRecordsByIDs(ctx context.Context, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return 0, err
	}

	var total int64
	err = db.Transaction(func(tx *gorm.DB) error {
		for _, table := range []string{tableCaptures, tableRecognitions} {
			stmt := fmt.Sprintf("DELETE FROM %s WHERE id IN ?", table)
			res := tx.Exec(stmt, ids)
			if res.Error != nil {
				return res.Error
			}
			total += res.RowsAffected
		}
		return nil
	})
	if err != nil {
		return 0, err
	}

	return total, nil
}

// ExistingAlarmIDs reports which IDs belong to alarm records. The storage
// evidence guard uses this to protect historical alarm images that predate the
// .lock sidecar convention.
func (s *Store) ExistingAlarmIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	if len(ids) == 0 {
		return map[string]bool{}, nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}

	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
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
		return map[string]bool{}, nil
	}

	found := make(map[string]bool, len(unique))
	rows := []string{}
	if err := db.Model(&Alarm{}).Where("id IN ?", unique).Pluck("id", &rows).Error; err != nil {
		return nil, err
	}
	for _, id := range rows {
		found[id] = true
	}

	return found, nil
}

// AlarmClipIDs maps each alarm ID to its optional event_clips.id.
func (s *Store) AlarmClipIDs(ctx context.Context, alarmIDs []string) (map[string]string, error) {
	unique := uniqueNonEmpty(alarmIDs)
	if len(unique) == 0 {
		return map[string]string{}, nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}

	result := make(map[string]string, len(unique))
	for start := 0; start < len(unique); start += pendingSnapshotDeleteBatchSize {
		end := min(start+pendingSnapshotDeleteBatchSize, len(unique))
		var rows []struct {
			ID     string  `gorm:"column:id"`
			ClipID *string `gorm:"column:clip_id"`
		}
		if err := db.Model(&Alarm{}).
			Select("id, clip_id").
			Where("id IN ? AND clip_id IS NOT NULL AND clip_id <> ''", unique[start:end]).
			Find(&rows).Error; err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.ClipID != nil && *row.ClipID != "" {
				result[row.ID] = *row.ClipID
			}
		}
	}
	return result, nil
}

// ReferencedClipIDs reports which clip IDs are still referenced by at least one
// alarm outside excludedAlarmIDs or by any recognition row. Filtering alarm
// exclusions in memory keeps SQL parameter counts bounded regardless of how
// many alarms were evicted.
func (s *Store) ReferencedClipIDs(
	ctx context.Context,
	clipIDs []string,
	excludedAlarmIDs map[string]bool,
) (map[string]bool, error) {
	unique := uniqueNonEmpty(clipIDs)
	if len(unique) == 0 {
		return map[string]bool{}, nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}

	referenced := make(map[string]bool, len(unique))
	for start := 0; start < len(unique); start += pendingSnapshotDeleteBatchSize {
		end := min(start+pendingSnapshotDeleteBatchSize, len(unique))
		batch := unique[start:end]

		var alarmRows []struct {
			ID     string `gorm:"column:id"`
			ClipID string `gorm:"column:clip_id"`
		}
		if err := db.Model(&Alarm{}).
			Select("id, clip_id").
			Where("clip_id IN ?", batch).
			Find(&alarmRows).Error; err != nil {
			return nil, err
		}
		for _, row := range alarmRows {
			if excludedAlarmIDs[row.ID] {
				continue
			}
			referenced[row.ClipID] = true
		}

		var recClipIDs []string
		if err := db.Model(&Recognition{}).
			Where("clip_id IN ?", batch).
			Pluck("clip_id", &recClipIDs).Error; err != nil {
			return nil, err
		}
		for _, clipID := range recClipIDs {
			if clipID != "" {
				referenced[clipID] = true
			}
		}
	}
	return referenced, nil
}

// DeleteAlarmsByIDs deletes alarm rows by primary key in bounded batches.
// It is intentionally separate from deleteRecordsByIDs so normal TTL/watermark
// pruning can never delete alarms.
func (s *Store) DeleteAlarmsByIDs(ctx context.Context, ids []string) (int64, error) {
	unique := uniqueNonEmpty(ids)
	if len(unique) == 0 {
		return 0, nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return 0, err
	}

	var total int64
	for start := 0; start < len(unique); start += pendingSnapshotDeleteBatchSize {
		end := min(start+pendingSnapshotDeleteBatchSize, len(unique))
		res := db.WithContext(ctx).Exec("DELETE FROM alarms WHERE id IN ?", unique[start:end])
		if res.Error != nil {
			return total, res.Error
		}
		total += res.RowsAffected
	}
	return total, nil
}

func uniqueNonEmpty(ids []string) []string {
	if len(ids) == 0 {
		return nil
	}
	unique := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	return unique
}

// AlarmEvidencePaths returns every non-empty alarm image/crop path, for the
// one-time lock backfill on upgrade. Uses cursor-based pagination so historical
// alarms do not exhaust memory on edge devices.
func (s *Store) AlarmEvidencePaths(ctx context.Context) ([]string, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}

	const batchSize = 1000
	seen := map[string]struct{}{}
	paths := []string{}
	var lastID string

	for {
		var rows []struct {
			ID        string `gorm:"column:id"`
			ImagePath string `gorm:"column:image_path"`
			CropPath  string `gorm:"column:crop_path"`
		}

		query := db.Model(&Alarm{}).
			Select("id, image_path, crop_path").
			Order("id ASC").
			Limit(batchSize)

		if lastID != "" {
			query = query.Where("id > ?", lastID)
		}

		if err := query.Find(&rows).Error; err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			break
		}

		for _, row := range rows {
			for _, p := range []string{row.ImagePath, row.CropPath} {
				if p == "" {
					continue
				}
				if _, ok := seen[p]; ok {
					continue
				}
				seen[p] = struct{}{}
				paths = append(paths, p)
			}
		}

		lastID = rows[len(rows)-1].ID
		if len(rows) < batchSize {
			break
		}
	}

	return paths, nil
}

func (s *Store) deleteRetentionRows(ctx context.Context, table string, cutoff time.Time, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return 0, err
	}
	if table != tableRecognitions && table != tableCaptures {
		return 0, fmt.Errorf("unsupported retention table %q", table)
	}

	stmt := fmt.Sprintf("DELETE FROM %s WHERE captured_at < ? AND id IN ?", table)
	res := db.Exec(stmt, cutoff.UTC(), ids)
	if res.Error != nil {
		return 0, res.Error
	}
	return res.RowsAffected, nil
}
