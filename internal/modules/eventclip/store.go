package eventclip

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/eventclip/internal/sqlcgen"
)

// EventClip represents a persisted row in the event_clips table.
type EventClip struct {
	ID       string
	CameraID string
	// Path is relative to the media root: recordings/{camera}/{YYYY-MM-DD}/evt-{id}.mp4.
	Path           string
	Codec          string
	Status         ClipStatus
	Partial        bool
	StorageBackend string
	UploadStatus   UploadStatus
	StartedAt      time.Time
	EndedAt        *time.Time
	DurationMS     int64
	SizeBytes      int64
	CreatedAt      time.Time
}

// ClipResult is the terminal state written to a clip row.
type ClipResult struct {
	Status     ClipStatus
	Codec      string
	Partial    bool
	DurationMS int64
	SizeBytes  int64
	EndedAt    time.Time
}

// Store persists event clips and their association with event rows.
type Store struct {
	dbProvider database.SQLProvider
}

// NewStore creates a Store. Pure constructor.
func NewStore(dbProvider database.SQLProvider) *Store {
	return &Store{dbProvider: dbProvider}
}

func (s *Store) db() (*sql.DB, error) {
	if s == nil || s.dbProvider == nil {
		return nil, errors.New("database provider is nil")
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, errors.New("database is not ready")
	}
	return db, nil
}

// CreateClip inserts a new clip row.
func (s *Store) CreateClip(ctx context.Context, clip *EventClip) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if clip.CreatedAt.IsZero() {
		clip.CreatedAt = now
	}
	if clip.StartedAt.IsZero() {
		clip.StartedAt = now
	}
	if clip.StorageBackend == "" {
		clip.StorageBackend = "local"
	}
	if clip.UploadStatus == "" {
		if clip.StorageBackend == "local" {
			clip.UploadStatus = UploadStatusLocal
		} else {
			clip.UploadStatus = UploadStatusPending
		}
	}
	clip.StartedAt = clip.StartedAt.UTC()
	clip.CreatedAt = clip.CreatedAt.UTC()
	return sqlcgen.New(db).CreateEventClip(ctx, sqlcgen.CreateEventClipParams{
		ID:             clip.ID,
		CameraID:       clip.CameraID,
		Path:           clip.Path,
		Codec:          clip.Codec,
		Status:         string(clip.Status),
		Partial:        boolToInt64(clip.Partial),
		StartedAt:      clip.StartedAt,
		EndedAt:        toNullTime(clip.EndedAt),
		DurationMs:     clip.DurationMS,
		SizeBytes:      clip.SizeBytes,
		CreatedAt:      clip.CreatedAt,
		StorageBackend: clip.StorageBackend,
		UploadStatus:   string(clip.UploadStatus),
	})
}

// SetUploadStatus updates storage_backend and upload_status for a finished clip.
func (s *Store) SetUploadStatus(
	ctx context.Context,
	id string,
	storageBackend string,
	status UploadStatus,
) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	return sqlcgen.New(db).SetEventClipUploadStatus(ctx, sqlcgen.SetEventClipUploadStatusParams{
		StorageBackend: storageBackend,
		UploadStatus:   string(status),
		ID:             id,
	})
}

// PendingUploadClips lists completed/truncated remote clips awaiting upload recovery.
func (s *Store) PendingUploadClips(ctx context.Context, limit int) ([]EventClip, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultCleanupBatch
	}
	rows, err := sqlcgen.New(db).ListPendingUploadClips(ctx, int64(limit))
	if err != nil {
		return nil, err
	}
	return mapEventClips(rows), nil
}

// GetClip returns a clip by ID, or (nil, nil) when missing.
func (s *Store) GetClip(ctx context.Context, id string) (*EventClip, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	row, err := sqlcgen.New(db).GetEventClipByID(ctx, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return nil, err
	}
	clip := mapEventClip(row)
	return &clip, nil
}

// ClipsByIDs batch-loads event clips by ID (deduplicated, empty IDs skipped).
func (s *Store) ClipsByIDs(ctx context.Context, ids []string) (map[string]EventClip, error) {
	out := make(map[string]EventClip, len(ids))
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
		return out, nil
	}
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).GetEventClipsByIDs(ctx, unique)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		out[row.ID] = EventClip{
			ID:             row.ID,
			Path:           row.Path,
			Codec:          row.Codec,
			Status:         ClipStatus(row.Status),
			Partial:        row.Partial != 0,
			DurationMS:     row.DurationMs,
			StorageBackend: row.StorageBackend,
			UploadStatus:   UploadStatus(row.UploadStatus),
		}
	}
	return out, nil
}

// SumUploadedClipBytes returns total size in bytes of uploaded clips on the remote backend.
func (s *Store) SumUploadedClipBytes(ctx context.Context, backend string) (int64, error) {
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	return sqlcgen.New(db).SumUploadedClipBytes(ctx, sqlcgen.SumUploadedClipBytesParams{
		StorageBackend: backend,
		UploadStatus:   string(UploadStatusUploaded),
	})
}

// ListUploadedClipsAfter pages uploaded remote clips ordered by (started_at ASC, id ASC).
func (s *Store) ListUploadedClipsAfter(
	ctx context.Context,
	backend string,
	before *time.Time,
	afterStartedAt *time.Time,
	afterID string,
	limit int,
) ([]EventClip, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultCleanupBatch
	}
	conds := []string{"storage_backend = ?", "upload_status = ?"}
	args := []any{backend, string(UploadStatusUploaded)}
	if before != nil {
		conds = append(conds, "started_at < ?")
		args = append(args, before.UTC())
	}
	if afterStartedAt != nil && afterID != "" {
		t := afterStartedAt.UTC()
		conds = append(conds, "(started_at > ? OR (started_at = ? AND id > ?))")
		args = append(args, t, t, afterID)
	}
	args = append(args, limit)

	query := "SELECT id, path, size_bytes, started_at FROM event_clips WHERE " +
		strings.Join(conds, " AND ") +
		" ORDER BY started_at ASC, id ASC LIMIT ?"
	rows, err := db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []EventClip{}
	for rows.Next() {
		var clip EventClip
		if err := rows.Scan(&clip.ID, &clip.Path, &clip.SizeBytes, &clip.StartedAt); err != nil {
			return nil, err
		}
		out = append(out, clip)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// ListLocalFinishedClips returns completed or truncated clips still marked as local.
func (s *Store) ListLocalFinishedClips(ctx context.Context) ([]EventClip, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListLocalFinishedClips(ctx)
	if err != nil {
		return nil, fmt.Errorf("query local event clips: %w", err)
	}
	out := make([]EventClip, len(rows))
	for i, row := range rows {
		out[i] = EventClip{
			ID:   row.ID,
			Path: row.Path,
		}
	}
	return out, nil
}

// MarkClipMigrated transitions a local clip row to the remote backend as uploaded.
func (s *Store) MarkClipMigrated(ctx context.Context, id, backend string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	return sqlcgen.New(db).MarkEventClipMigrated(ctx, sqlcgen.MarkEventClipMigratedParams{
		StorageBackend: backend,
		UploadStatus:   string(UploadStatusUploaded),
		ID:             id,
	})
}

// FinishClip writes the terminal state of a clip that is still recording.
// Returns false when no recording row matched (already finished or deleted).
func (s *Store) FinishClip(ctx context.Context, id string, result ClipResult) (bool, error) {
	db, err := s.db()
	if err != nil {
		return false, err
	}
	affected, err := sqlcgen.New(db).FinishEventClip(ctx, sqlcgen.FinishEventClipParams{
		Status:     string(result.Status),
		Partial:    boolToInt64(result.Partial),
		DurationMs: result.DurationMS,
		SizeBytes:  result.SizeBytes,
		EndedAt:    sql.NullTime{Time: result.EndedAt.UTC(), Valid: true},
		Column6:    result.Codec,
		Codec:      result.Codec,
		ID:         id,
	})
	if err != nil {
		return false, fmt.Errorf("finish clip %q: %w", id, err)
	}
	return affected > 0, nil
}

// RecordingClips returns every row still marked recording (start-up repair input).
func (s *Store) RecordingClips(ctx context.Context) ([]EventClip, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	rows, err := sqlcgen.New(db).ListRecordingEventClips(ctx)
	if err != nil {
		return nil, err
	}
	return mapEventClips(rows), nil
}

// FinishedClipsAfter pages through completed/truncated clips ordered by id (cursor = afterID).
func (s *Store) FinishedClipsAfter(ctx context.Context, afterID string, limit int) ([]EventClip, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultCleanupBatch
	}
	rows, err := sqlcgen.New(db).ListFinishedEventClipsAfter(ctx, sqlcgen.ListFinishedEventClipsAfterParams{
		ID:    afterID,
		Limit: int64(limit),
	})
	if err != nil {
		return nil, err
	}
	return mapEventClips(rows), nil
}

const reconcileDeleteBatchSize = 200

// ReconcileDeletedClips deduplicates clipIDs and removes their DB rows in bounded
// batches via DeleteClips (which protects active status='recording' rows).
func (s *Store) ReconcileDeletedClips(ctx context.Context, clipIDs []string) (int64, error) {
	if s == nil || len(clipIDs) == 0 {
		return 0, nil
	}
	unique := make([]string, 0, len(clipIDs))
	seen := make(map[string]struct{}, len(clipIDs))
	for _, id := range clipIDs {
		if id == "" {
			continue
		}
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		unique = append(unique, id)
	}
	var total int64
	for start := 0; start < len(unique); start += reconcileDeleteBatchSize {
		end := min(start+reconcileDeleteBatchSize, len(unique))
		n, err := s.DeleteClips(ctx, unique[start:end])
		if err != nil {
			return total, err
		}
		total += n
	}
	return total, nil
}

// DeleteClips deletes clip rows by ID; event rows referencing them are set NULL by the FK.
func (s *Store) DeleteClips(ctx context.Context, ids []string) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	// 只删已确定状态的行：并发 Trigger 新建的 recording 行绝不能被清理误删。
	return sqlcgen.New(db).DeleteNonRecordingEventClips(ctx, ids)
}

// DeleteFailedClipsBefore deletes failed clip rows that started before cutoff.
func (s *Store) DeleteFailedClipsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	return sqlcgen.New(db).DeleteFailedEventClipsBefore(ctx, cutoff.UTC())
}

func mapEventClip(row sqlcgen.EventClip) EventClip {
	var endedAt *time.Time
	if row.EndedAt.Valid {
		t := row.EndedAt.Time
		endedAt = &t
	}
	return EventClip{
		ID:             row.ID,
		CameraID:       row.CameraID,
		Path:           row.Path,
		Codec:          row.Codec,
		Status:         ClipStatus(row.Status),
		Partial:        row.Partial != 0,
		StorageBackend: row.StorageBackend,
		UploadStatus:   UploadStatus(row.UploadStatus),
		StartedAt:      row.StartedAt,
		EndedAt:        endedAt,
		DurationMS:     row.DurationMs,
		SizeBytes:      row.SizeBytes,
		CreatedAt:      row.CreatedAt,
	}
}

func mapEventClips(rows []sqlcgen.EventClip) []EventClip {
	out := make([]EventClip, len(rows))
	for i, row := range rows {
		out[i] = mapEventClip(row)
	}
	return out
}

func boolToInt64(b bool) int64 {
	if b {
		return 1
	}
	return 0
}

func toNullTime(t *time.Time) sql.NullTime {
	if t == nil {
		return sql.NullTime{}
	}
	return sql.NullTime{Time: t.UTC(), Valid: true}
}
