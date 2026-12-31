package record

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/record/internal/sqlcgen"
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
	db, err := s.db()
	if err != nil {
		return nil, err
	}

	var selectCols string
	switch table {
	case tableRecognitions:
		selectCols = "id, captured_at, image_path, face_image_path"
	case tableCaptures:
		selectCols = "id, captured_at, image_path, crop_path"
	default:
		return nil, fmt.Errorf("unsupported retention table %q", table)
	}

	query := "SELECT " + selectCols + " FROM " + table + " WHERE captured_at < ?"
	args := []any{cutoff.UTC()}
	if after != nil {
		ts := after.CapturedAt.UTC()
		query += " AND ((captured_at > ?) OR (captured_at = ? AND id > ?))"
		args = append(args, ts, ts, after.ID)
	}
	query += " ORDER BY captured_at ASC, id ASC LIMIT ?"
	args = append(args, limit)

	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	out := []retentionCandidate{}
	for rows.Next() {
		var c retentionCandidate
		if err := rows.Scan(&c.ID, &c.CapturedAt, &c.ImagePath, &c.SecondaryPath); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// Pending media delete kinds stored in pending_media_deletes.
const (
	PendingMediaDeleteSnapshot = "snapshot"
	PendingMediaDeleteAlarm    = "alarm"
	PendingMediaDeleteClip     = "clip"
)

func (s *Store) enqueuePendingMediaDeletes(ctx context.Context, kind string, ids []string) (int64, error) {
	unique := uniqueNonEmpty(ids)
	if len(unique) == 0 {
		return 0, nil
	}
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	now := time.Now().UTC()
	var total int64
	err = database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		for _, id := range unique {
			affected, err := q.EnqueuePendingMediaDelete(ctx, sqlcgen.EnqueuePendingMediaDeleteParams{
				Kind:     kind,
				ID:       id,
				QueuedAt: now,
			})
			if err != nil {
				return err
			}
			total += affected
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

func (s *Store) pendingMediaDeleteIDs(ctx context.Context, kind string, limit int) ([]string, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	if limit > 0 {
		return q.ListPendingMediaDeleteIDsLimit(ctx, sqlcgen.ListPendingMediaDeleteIDsLimitParams{
			Kind:  kind,
			Limit: int64(limit),
		})
	}
	return q.ListPendingMediaDeleteIDs(ctx, kind)
}

func (s *Store) clearPendingMediaDeletes(ctx context.Context, kind string, ids []string) (int64, error) {
	unique := uniqueNonEmpty(ids)
	if len(unique) == 0 {
		return 0, nil
	}
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	return sqlcgen.New(db).ClearPendingMediaDeletes(ctx, sqlcgen.ClearPendingMediaDeletesParams{
		Kind: kind,
		Ids:  unique,
	})
}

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

// deleteRecordsByIDs removes captures and recognitions rows by primary key in one transaction.
func (s *Store) deleteRecordsByIDs(ctx context.Context, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	db, err := s.db()
	if err != nil {
		return 0, err
	}

	var total int64
	err = database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		c, err := q.DeleteCapturesByIDs(ctx, ids)
		if err != nil {
			return err
		}
		r, err := q.DeleteRecognitionsByIDs(ctx, ids)
		if err != nil {
			return err
		}
		total = c + r
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

// ExistingAlarmIDs reports which IDs belong to alarm records.
func (s *Store) ExistingAlarmIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	unique := uniqueNonEmpty(ids)
	if len(unique) == 0 {
		return map[string]bool{}, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ExistingAlarmIDs(ctx, unique)
	if err != nil {
		return nil, err
	}
	found := make(map[string]bool, len(rows))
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
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	result := make(map[string]string, len(unique))
	for start := 0; start < len(unique); start += pendingSnapshotDeleteBatchSize {
		end := min(start+pendingSnapshotDeleteBatchSize, len(unique))
		rows, err := q.ListAlarmClipIDs(ctx, unique[start:end])
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if row.ClipID.Valid && row.ClipID.String != "" {
				result[row.ID] = row.ClipID.String
			}
		}
	}
	return result, nil
}

// ReferencedClipIDs reports which clip IDs are still referenced by at least one
// alarm outside excludedAlarmIDs or by any recognition row.
func (s *Store) ReferencedClipIDs(
	ctx context.Context,
	clipIDs []string,
	excludedAlarmIDs map[string]bool,
) (map[string]bool, error) {
	unique := uniqueNonEmpty(clipIDs)
	if len(unique) == 0 {
		return map[string]bool{}, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	referenced := make(map[string]bool, len(unique))
	for start := 0; start < len(unique); start += pendingSnapshotDeleteBatchSize {
		end := min(start+pendingSnapshotDeleteBatchSize, len(unique))
		batch := unique[start:end]

		alarmRows, err := q.ListAlarmsByClipIDs(ctx, toNullStrings(batch))
		if err != nil {
			return nil, err
		}
		for _, row := range alarmRows {
			if excludedAlarmIDs[row.ID] {
				continue
			}
			if row.ClipID.Valid {
				referenced[row.ClipID.String] = true
			}
		}

		recClipIDs, err := q.ListRecognitionClipIDsByClipIDs(ctx, toNullStrings(batch))
		if err != nil {
			return nil, err
		}
		for _, clipID := range recClipIDs {
			if clipID.Valid && clipID.String != "" {
				referenced[clipID.String] = true
			}
		}
	}
	return referenced, nil
}

func toNullStrings(ss []string) []sql.NullString {
	out := make([]sql.NullString, len(ss))
	for i, s := range ss {
		out[i] = sql.NullString{String: s, Valid: true}
	}
	return out
}

// DeleteAlarmsByIDs deletes alarm rows by primary key in bounded batches.
func (s *Store) DeleteAlarmsByIDs(ctx context.Context, ids []string) (int64, error) {
	unique := uniqueNonEmpty(ids)
	if len(unique) == 0 {
		return 0, nil
	}
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	q := sqlcgen.New(db)
	var total int64
	for start := 0; start < len(unique); start += pendingSnapshotDeleteBatchSize {
		end := min(start+pendingSnapshotDeleteBatchSize, len(unique))
		affected, err := q.DeleteAlarmsByIDs(ctx, unique[start:end])
		if err != nil {
			return total, err
		}
		total += affected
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

// AlarmEvidencePaths returns every non-empty alarm image/crop path using cursor pagination.
func (s *Store) AlarmEvidencePaths(ctx context.Context) ([]string, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)

	const batchSize = 1000
	seen := map[string]struct{}{}
	paths := []string{}
	var lastID string

	for {
		var (
			rows []struct {
				ID        string
				ImagePath string
				CropPath  string
			}
			err error
		)
		if lastID == "" {
			first, qErr := q.ListAlarmEvidencePathsFirst(ctx, batchSize)
			err = qErr
			for _, r := range first {
				rows = append(rows, struct {
					ID        string
					ImagePath string
					CropPath  string
				}{ID: r.ID, ImagePath: r.ImagePath, CropPath: r.CropPath})
			}
		} else {
			next, qErr := q.ListAlarmEvidencePathsAfter(ctx, sqlcgen.ListAlarmEvidencePathsAfterParams{
				ID:    lastID,
				Limit: batchSize,
			})
			err = qErr
			for _, r := range next {
				rows = append(rows, struct {
					ID        string
					ImagePath string
					CropPath  string
				}{ID: r.ID, ImagePath: r.ImagePath, CropPath: r.CropPath})
			}
		}
		if err != nil {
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
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	q := sqlcgen.New(db)
	switch table {
	case tableRecognitions:
		return q.DeleteExpiredRecognitionsByIDs(ctx, sqlcgen.DeleteExpiredRecognitionsByIDsParams{
			CapturedAt: cutoff.UTC(),
			Ids:        ids,
		})
	case tableCaptures:
		return q.DeleteExpiredCapturesByIDs(ctx, sqlcgen.DeleteExpiredCapturesByIDsParams{
			CapturedAt: cutoff.UTC(),
			Ids:        ids,
		})
	default:
		return 0, fmt.Errorf("unsupported retention table %q", table)
	}
}
