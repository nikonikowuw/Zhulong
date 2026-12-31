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
