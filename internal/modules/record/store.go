package record

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
	"github.com/nikonikowuw/Zhulong/internal/platform/httputil"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 感知记录的三张表名。保留清理会直接拼进 SQL，因此必须是常量而非外部输入。
const (
	tableRecognitions = "recognitions"
	tableAlarms       = "alarms"
	tableCaptures     = "captures"
)

// batchInsertSize 是单条 INSERT 多值的行数上限。SQLite 的变量上限是 32766，
// 100 行足够摊薄事务开销，又不会让单条语句过长。
const batchInsertSize = 100

// Store provides persistence operations for perception and alarm records.
type Store struct {
	dbProvider database.DBProvider
}

// NewStore creates a new Store instance.
func NewStore(dbProvider database.DBProvider) *Store {
	return &Store{dbProvider: dbProvider}
}

func (s *Store) db(ctx context.Context) (*gorm.DB, error) {
	if s.dbProvider == nil {
		return nil, errors.New("database provider is nil")
	}
	db := s.dbProvider.DB()
	if db == nil {
		return nil, errors.New("database is not ready")
	}
	return db.WithContext(ctx), nil
}

// listInReadSnapshot 在同一个只读事务里执行 count 与分页查询。
//
// WAL 模式下读事务在第一条语句处建立快照，后续语句读同一版本：否则 Count 与
// Find 之间的并发写入会让 total 与当前页不自洽 —— 翻页时表现为重复行或漏行。
// 读事务不阻塞写者，代价只是一次 BEGIN/COMMIT。
//
// window 由调用方（HTTP 层）解析，这里只做零值/越界防御：GORM 的 Limit(0)
// 表示**不加 LIMIT**，一个漏填的 window 会把整表读进内存，在边缘设备上直接 OOM。
func listInReadSnapshot[T any](
	ctx context.Context,
	db *gorm.DB,
	build func(g gorm.ChainInterface[T]) gorm.ChainInterface[T],
	window httputil.PageWindow,
	findModifiers ...func(g gorm.ChainInterface[T]) gorm.ChainInterface[T],
) ([]T, int64, error) {
	window = normalizePageWindow(window)

	var total int64
	var items []T
	err := db.Transaction(func(tx *gorm.DB) error {
		g := build(gorm.G[T](tx).Scopes())
		var err error
		total, err = g.Count(ctx, "*")
		if err != nil {
			return err
		}
		findChain := g.
			Order("captured_at DESC, id DESC").
			Offset(window.Offset).
			Limit(window.PageSize)
		for _, mod := range findModifiers {
			findChain = mod(findChain)
		}
		items, err = findChain.Find(ctx)
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = []T{}
	}
	return items, total, nil
}

// normalizePageWindow 做零值/越界防御：GORM 的 Limit(0) 表示「不加 LIMIT」，
// 一个漏填 window 的内部调用者会把整表读进内存，在边缘设备上直接 OOM。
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
// 抽成一个函数是因为三张表 × 单条/批量共六处都走同一规则。
func normalizeTimestamps(capturedAt, createdAt, now time.Time) (time.Time, time.Time) {
	if capturedAt.IsZero() {
		capturedAt = now
	}
	if createdAt.IsZero() {
		createdAt = now
	}
	return capturedAt.UTC(), createdAt.UTC()
}

// =========================================================================
// Recognition Operations
// =========================================================================

// CreateRecognition inserts a single recognition record.
func (s *Store) CreateRecognition(ctx context.Context, rec *Recognition) error {
	if rec == nil {
		return nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	rec.StorageBackend = normalizeStorageBackend(rec.StorageBackend)
	rec.CapturedAt, rec.CreatedAt = normalizeTimestamps(rec.CapturedAt, rec.CreatedAt, time.Now().UTC())
	return gorm.G[Recognition](db).Create(ctx, rec)
}

// CreateRecognitionBatch inserts multiple recognition records in a batch.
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
	return s.createInBatches(ctx, valid)
}

// ListRecognitions returns filtered and paginated recognition records.
//
// Dedup 只影响本次返回结果：它在当前筛选条件命中的全部记录上，按
// 「相机 + 人员」只保留最新一条，不删除任何行。total 也是折叠后的条数，
// 保证分页与内容自洽。
func (s *Store) ListRecognitions(ctx context.Context, filter RecognitionFilter) ([]Recognition, int64, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, 0, err
	}
	if filter.Dedup {
		return s.listDedupedRecognitions(ctx, db, filter)
	}
	where, args := recognitionWhere(filter)
	return listInReadSnapshot(ctx, db, func(g gorm.ChainInterface[Recognition]) gorm.ChainInterface[Recognition] {
		return g.Where(where, args...)
	}, filter.Window, func(g gorm.ChainInterface[Recognition]) gorm.ChainInterface[Recognition] {
		return g.Omit("feature_vector")
	})
}

// recognitionWhere 把过滤器翻译成 SQL 条件。所有片段都是常量，只有值走占位符；
// 普通列表与去重列表共用同一份条件，避免两条路径的筛选语义漂移。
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
		// The keyword is data, not a pattern: % and _ must match themselves.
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

// recognitionDedupCTE 在当前筛选结果上按「相机 + 人员」分组，每组只保留最新
// 的一条作为代表行；不再按时间窗口切分会话，同一个 key 在整个查询范围内只有
// 一条。
//
// 身份优先级与业务含义一致：人员档案 ID 最可靠；档案已删除时退回对外业务键
// 快照；未匹配的人只有宿主关联器生成的 track_id（还要带算法命名空间，避免不同
// 算法的 track 撞号）；三者都没有时用记录 ID 自成一组，绝不把陌生人误合并。
// 这里的 key 只用于列表分组展示，与写入侧 cooldown 的抑制键是两套东西。
//
// WHERE 由 recognitionWhere 生成（纯常量片段），%s 不接收外部输入。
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

func (s *Store) listDedupedRecognitions(ctx context.Context, db *gorm.DB, filter RecognitionFilter) ([]Recognition, int64, error) {
	window := normalizePageWindow(filter.Window)
	where, args := recognitionWhere(filter)
	cte := fmt.Sprintf(recognitionDedupCTE, where)

	var total int64
	var items []Recognition
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(cte+` SELECT COUNT(*) FROM representatives`, args...).Scan(&total).Error; err != nil {
			return err
		}
		pageIDs := tx.Raw(
			cte+` SELECT id FROM representatives ORDER BY captured_at DESC, id DESC LIMIT ? OFFSET ?`,
			append(append([]any{}, args...), window.PageSize, window.Offset)...,
		)
		found, err := gorm.G[Recognition](tx).
			Where("id IN (?)", pageIDs).
			Order("captured_at DESC, id DESC").
			Omit("feature_vector").
			Find(ctx)
		if err != nil {
			return err
		}
		items = found
		return nil
	})
	if err != nil {
		return nil, 0, err
	}
	if items == nil {
		items = []Recognition{}
	}
	return items, total, nil
}

// GetRecognitionByID retrieves a recognition by its primary key.
func (s *Store) GetRecognitionByID(ctx context.Context, id string) (*Recognition, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	rec, err := gorm.G[Recognition](db).Where("id = ?", id).First(ctx)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &rec, nil
}

// =========================================================================
// Alarm Operations
// =========================================================================

// CreateAlarm inserts a single alarm record.
func (s *Store) CreateAlarm(ctx context.Context, alarm *Alarm) error {
	if alarm == nil {
		return nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	alarm.StorageBackend = normalizeStorageBackend(alarm.StorageBackend)
	alarm.CapturedAt, alarm.CreatedAt = normalizeTimestamps(alarm.CapturedAt, alarm.CreatedAt, time.Now().UTC())
	return gorm.G[Alarm](db).Create(ctx, alarm)
}

// CreateAlarmBatch inserts multiple alarm records in a batch.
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
	return s.createInBatches(ctx, valid)
}

// ListAlarms returns filtered and paginated alarm records.
func (s *Store) ListAlarms(ctx context.Context, filter AlarmFilter) ([]Alarm, int64, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, 0, err
	}
	return listInReadSnapshot(ctx, db, func(g gorm.ChainInterface[Alarm]) gorm.ChainInterface[Alarm] {
		if filter.CameraID != "" {
			g = g.Where("camera_id = ?", filter.CameraID)
		}
		if filter.AlarmType != "" {
			g = g.Where("alarm_type = ?", filter.AlarmType)
		}
		if filter.StartTime != nil {
			g = g.Where("captured_at >= ?", filter.StartTime.UTC())
		}
		if filter.EndTime != nil {
			g = g.Where("captured_at <= ?", filter.EndTime.UTC())
		}
		return g
	}, filter.Window)
}

// GetAlarmByID retrieves an alarm by its primary key.
func (s *Store) GetAlarmByID(ctx context.Context, id string) (*Alarm, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	alarm, err := gorm.G[Alarm](db).Where("id = ?", id).First(ctx)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &alarm, nil
}

// =========================================================================
// Capture Operations
// =========================================================================

// CreateCapture inserts a single capture record.
func (s *Store) CreateCapture(ctx context.Context, cap *Capture) error {
	if cap == nil {
		return nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	cap.StorageBackend = normalizeStorageBackend(cap.StorageBackend)
	cap.CapturedAt, cap.CreatedAt = normalizeTimestamps(cap.CapturedAt, cap.CreatedAt, time.Now().UTC())
	return gorm.G[Capture](db).Create(ctx, cap)
}

// CreateCaptureBatch inserts multiple capture records in a batch.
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
	return s.createInBatches(ctx, valid)
}

func normalizeStorageBackend(backend string) string {
	if strings.TrimSpace(backend) == "" {
		return filestore.BackendLocal
	}
	return strings.TrimSpace(backend)
}

// createInBatches 是批量写入的唯一入口：空集合直接返回，避免为一个空事务去取连接。
func (s *Store) createInBatches[T any](ctx context.Context, rows []*T) error {
	if len(rows) == 0 {
		return nil
	}
	db, err := s.db(ctx)
	if err != nil {
		return err
	}
	return gorm.G[*T](db).CreateInBatches(ctx, &rows, batchInsertSize)
}

// ListCaptures returns filtered and paginated capture records.
func (s *Store) ListCaptures(ctx context.Context, filter CaptureFilter) ([]Capture, int64, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, 0, err
	}
	return listInReadSnapshot(ctx, db, func(g gorm.ChainInterface[Capture]) gorm.ChainInterface[Capture] {
		if filter.CameraID != "" {
			g = g.Where("camera_id = ?", filter.CameraID)
		}
		if filter.TargetType != "" {
			g = g.Where("target_type = ?", filter.TargetType)
		}
		if filter.StartTime != nil {
			g = g.Where("captured_at >= ?", filter.StartTime.UTC())
		}
		if filter.EndTime != nil {
			g = g.Where("captured_at <= ?", filter.EndTime.UTC())
		}
		return g
	}, filter.Window)
}

// GetCaptureByID retrieves a capture by its primary key.
func (s *Store) GetCaptureByID(ctx context.Context, id string) (*Capture, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	cap, err := gorm.G[Capture](db).Where("id = ?", id).First(ctx)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, nil
		}
		return nil, err
	}
	return &cap, nil
}

// ListDistinctAlarmTypes returns all unique non-empty alarm types sorted alphabetically.
func (s *Store) ListDistinctAlarmTypes(ctx context.Context) ([]string, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	types := []string{}
	err = db.Model(&Alarm{}).
		Where("alarm_type != ''").
		Distinct("alarm_type").
		Order("alarm_type ASC").
		Pluck("alarm_type", &types).
		Error
	if err != nil {
		return nil, err
	}
	return types, nil
}

// ListDistinctTargetTypes returns all unique non-empty capture target types sorted alphabetically.
func (s *Store) ListDistinctTargetTypes(ctx context.Context) ([]string, error) {
	db, err := s.db(ctx)
	if err != nil {
		return nil, err
	}
	types := []string{}
	err = db.Model(&Capture{}).
		Where("target_type != ''").
		Distinct("target_type").
		Order("target_type ASC").
		Pluck("target_type", &types).
		Error
	if err != nil {
		return nil, err
	}
	return types, nil
}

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
