package task

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/modules/task/schedule"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/modules/task/internal/sqlcgen"
	"github.com/nikonikowuw/Zhulong/internal/platform/idutil"
)

var (
	// ErrNotFound 表示按 ID 或 camera_id 均未命中分析任务。
	ErrNotFound = errors.New("analysis task not found")

	// ErrTaskAlreadyExists 表示该摄像头已存在分析任务。camera_id 上的唯一约束是权威判定，
	// 单事务内的预检查只是快速失败。
	ErrTaskAlreadyExists = errors.New("analysis task already exists for camera")

	// ErrComputeBudgetExceeded 表示本次写入后总算力点会超过预算池上限。
	ErrComputeBudgetExceeded = errors.New("compute budget exceeded")

	errStoreUnavailable = errors.New("analysis task store database is unavailable")
	errNilTask          = errors.New("analysis task is nil")
)

// Store handles persistence operations for analysis tasks.
type Store struct {
	dbProvider database.SQLProvider
}

// NewStore creates a new Task Store instance.
func NewStore(dbProvider database.SQLProvider) *Store {
	return &Store{dbProvider: dbProvider}
}

// CreateTask writes a task and its algorithms without any compute-budget check.
//
// 生产写入路径必须使用 CreateTaskWithinBudget 或 SaveTaskWithinBudget；本方法只服务于
// 种子数据与测试这类"无预算语义"的场景（例如引用尚未落库的算法行）。
func (s *Store) CreateTask(ctx context.Context, t *Task) error {
	if t == nil {
		return errNilTask
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	initTaskTimestamps(t)
	assignIDs(t)
	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		if err := insertTaskRow(ctx, q, t); err != nil {
			return fmt.Errorf("create analysis task: %w", err)
		}
		for i := range t.Algorithms {
			if err := insertTaskAlgorithm(ctx, q, &t.Algorithms[i]); err != nil {
				return fmt.Errorf("create analysis task algorithm %q: %w", t.Algorithms[i].AlgorithmID, err)
			}
		}
		return nil
	})
}

// CreateTaskWithinBudget creates a task ensuring total compute points do not exceed maxPoints.
func (s *Store) CreateTaskWithinBudget(ctx context.Context, task *Task, maxPoints int64) error {
	if task == nil {
		return errNilTask
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	initTaskTimestamps(task)

	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		assignIDs(task)
		if err := validateComputeBudget(ctx, q, task, "", maxPoints); err != nil {
			return err
		}
		if err := insertTaskRow(ctx, q, task); err != nil {
			if database.IsUniqueConstraintError(err) {
				if taken, probeErr := cameraTaskTaken(ctx, q, task.CameraID); probeErr == nil && taken {
					return ErrTaskAlreadyExists
				}
			}
			return fmt.Errorf("create analysis task: %w", err)
		}
		for i := range task.Algorithms {
			if err := insertTaskAlgorithm(ctx, q, &task.Algorithms[i]); err != nil {
				return fmt.Errorf("create analysis task algorithm %q: %w", task.Algorithms[i].AlgorithmID, err)
			}
		}
		return nil
	})
}

// SaveTaskWithinBudget upserts a channel task and syncs its algorithm rows inside one transaction,
// rejecting the write when the total compute points would exceed maxPoints.
//
// 定位顺序：显式 ID 优先，其次按 camera_id（单摄像头单任务）。
// 两种路径都不会把任务挪到已被其它任务占用的摄像头上。
func (s *Store) SaveTaskWithinBudget(ctx context.Context, task *Task, maxPoints int64) error {
	if task == nil {
		return errNilTask
	}
	db, err := s.db()
	if err != nil {
		return err
	}
	initTaskTimestamps(task)

	return database.WithTx(ctx, db, func(tx *sql.Tx) error {
		q := sqlcgen.New(tx)
		existing, err := locateTask(ctx, q, task)
		if err != nil {
			return err
		}
		if err := ensureCameraAvailable(ctx, q, task, existing); err != nil {
			return err
		}

		var excludeID string
		if existing != nil {
			excludeID = existing.ID
			task.ID = existing.ID
			task.CreatedAt = existing.CreatedAt
		}
		assignIDs(task)

		if err := validateComputeBudget(ctx, q, task, excludeID, maxPoints); err != nil {
			return err
		}

		now := time.Now().UTC()
		task.UpdatedAt = now
		if err := writeTaskRow(ctx, q, task, existing != nil); err != nil {
			return err
		}
		return syncTaskAlgorithms(ctx, q, task, now)
	})
}

// GetTask returns a task by its primary key ID with algorithms preloaded.
func (s *Store) GetTask(ctx context.Context, id string) (*Task, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	row, err := q.GetTaskByID(ctx, id)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrNotFound
	case err != nil:
		return nil, err
	}
	algRows, err := q.ListTaskAlgorithmsByTaskID(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	t := mapTask(row)
	t.Algorithms = mapTaskAlgorithms(algRows)
	return &t, nil
}

// GetTaskByCamera returns a task by its camera ID with algorithms preloaded.
func (s *Store) GetTaskByCamera(ctx context.Context, cameraID string) (*Task, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	row, err := q.GetTaskByCameraID(ctx, cameraID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, ErrNotFound
	case err != nil:
		return nil, err
	}
	algRows, err := q.ListTaskAlgorithmsByTaskID(ctx, row.ID)
	if err != nil {
		return nil, err
	}
	t := mapTask(row)
	t.Algorithms = mapTaskAlgorithms(algRows)
	return &t, nil
}

// ListTasks returns all tasks ordered by created_at with algorithms preloaded.
func (s *Store) ListTasks(ctx context.Context) ([]Task, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	rows, err := q.ListTasks(ctx)
	if err != nil {
		return nil, err
	}
	return attachTaskAlgorithms(ctx, q, rows)
}

// ListTasksByCamera returns tasks for a specific camera with algorithms preloaded.
func (s *Store) ListTasksByCamera(ctx context.Context, cameraID string) ([]Task, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	rows, err := q.ListTasksByCameraID(ctx, cameraID)
	if err != nil {
		return nil, err
	}
	return attachTaskAlgorithms(ctx, q, rows)
}

// ListTasksByAlgorithm returns tasks containing a specific algorithm with algorithms preloaded.
func (s *Store) ListTasksByAlgorithm(ctx context.Context, algorithmID string) ([]Task, error) {
	db, err := s.db()
	if err != nil {
		return nil, err
	}
	q := sqlcgen.New(db)
	rows, err := q.ListTasksByAlgorithmID(ctx, algorithmID)
	if err != nil {
		return nil, err
	}
	return attachTaskAlgorithms(ctx, q, rows)
}

// DeleteTask removes a task by ID (cascades to task_algorithms).
func (s *Store) DeleteTask(ctx context.Context, id string) error {
	db, err := s.db()
	if err != nil {
		return err
	}
	rows, err := sqlcgen.New(db).DeleteTaskByID(ctx, id)
	if err != nil {
		return err
	}
	if rows == 0 {
		return ErrNotFound
	}
	return nil
}

// CountEnabledTasks returns the count of enabled channel tasks that hold at least one enabled algorithm binding.
func (s *Store) CountEnabledTasks(ctx context.Context) (int, error) {
	db, err := s.db()
	if err != nil {
		return 0, err
	}
	count, err := sqlcgen.New(db).CountEnabledTasksWithActiveAlgorithm(ctx)
	if err != nil {
		return 0, fmt.Errorf("count enabled analysis tasks: %w", err)
	}
	return int(count), nil
}

func (s *Store) db() (*sql.DB, error) {
	if s.dbProvider == nil {
		return nil, errStoreUnavailable
	}
	db := s.dbProvider.SQLDB()
	if db == nil {
		return nil, errStoreUnavailable
	}
	return db, nil
}

// initTaskTimestamps 把主表与算法子项的时间戳统一收敛到 UTC，缺省时填当前时间。
func initTaskTimestamps(t *Task) {
	now := time.Now().UTC()
	t.CreatedAt = normalizeTimestamp(t.CreatedAt, now)
	t.UpdatedAt = normalizeTimestamp(t.UpdatedAt, now)
	for i := range t.Algorithms {
		t.Algorithms[i].CreatedAt = normalizeTimestamp(t.Algorithms[i].CreatedAt, now)
		t.Algorithms[i].UpdatedAt = normalizeTimestamp(t.Algorithms[i].UpdatedAt, now)
	}
}

func normalizeTimestamp(value, fallback time.Time) time.Time {
	if value.IsZero() {
		return fallback
	}
	return value.UTC()
}

// assignIDs 补全主表与算法子项的业务主键，并把父子关联钉死。
func assignIDs(t *Task) {
	if t.ID == "" {
		t.ID = idutil.New()
	}
	for i := range t.Algorithms {
		if t.Algorithms[i].ID == "" {
			t.Algorithms[i].ID = idutil.New()
		}
		t.Algorithms[i].TaskID = t.ID
	}
}

func insertTaskRow(ctx context.Context, q *sqlcgen.Queries, task *Task) error {
	if task.CropJSON == "" {
		task.CropJSON = defaultConfigJSON
	}
	return q.CreateTask(ctx, sqlcgen.CreateTaskParams{
		ID:        task.ID,
		CameraID:  task.CameraID,
		Enabled:   task.Enabled,
		Name:      task.Name,
		CropJson:  task.CropJSON,
		CreatedAt: task.CreatedAt,
		UpdatedAt: task.UpdatedAt,
	})
}

func insertTaskAlgorithm(ctx context.Context, q *sqlcgen.Queries, sub *TaskAlgorithm) error {
	if sub.SampleFPS == 0 {
		sub.SampleFPS = DefaultSampleFPS
	}
	if sub.ConfigJSON == "" {
		sub.ConfigJSON = defaultConfigJSON
	}
	if sub.RegionConfigJSON == "" {
		sub.RegionConfigJSON = defaultConfigJSON
	}
	if sub.ScheduleJSON == "" {
		sub.ScheduleJSON = defaultConfigJSON
	}
	if sub.ClipConfigJSON == "" {
		sub.ClipConfigJSON = defaultConfigJSON
	}
	return q.CreateTaskAlgorithm(ctx, sqlcgen.CreateTaskAlgorithmParams{
		ID:               sub.ID,
		TaskID:           sub.TaskID,
		AlgorithmID:      sub.AlgorithmID,
		Enabled:          sub.Enabled,
		SampleFps:        int64(sub.SampleFPS),
		ConfigJson:       sub.ConfigJSON,
		RegionConfigJson: sub.RegionConfigJSON,
		CreatedAt:        sub.CreatedAt,
		UpdatedAt:        sub.UpdatedAt,
		ScheduleJson:     sub.ScheduleJSON,
		ClipConfigJson:   sub.ClipConfigJSON,
	})
}

// locateTask 按显式 ID（优先）或 camera_id 定位待更新的既有任务，未命中返回 (nil, nil)。
func locateTask(ctx context.Context, q *sqlcgen.Queries, task *Task) (*Task, error) {
	var (
		row sqlcgen.AnalysisTask
		err error
	)
	if task.ID != "" {
		row, err = q.GetTaskByID(ctx, task.ID)
	} else {
		row, err = q.GetTaskByCameraID(ctx, task.CameraID)
	}
	switch {
	case err == nil:
		t := mapTask(row)
		return &t, nil
	case errors.Is(err, sql.ErrNoRows):
		return nil, nil
	}
	return nil, fmt.Errorf("locate analysis task: %w", err)
}

// ensureCameraAvailable 拦住"一对多"写入：目标 camera_id 已被另一个任务占用。
func ensureCameraAvailable(
	ctx context.Context,
	q *sqlcgen.Queries,
	task *Task,
	existing *Task,
) error {
	owner, err := q.GetTaskByCameraID(ctx, task.CameraID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("locate camera task owner: %w", err)
	case existing != nil && owner.ID == existing.ID:
		return nil
	}
	return ErrTaskAlreadyExists
}

// writeTaskRow 写主表行。
func writeTaskRow(
	ctx context.Context,
	q *sqlcgen.Queries,
	task *Task,
	update bool,
) error {
	if !update {
		if err := insertTaskRow(ctx, q, task); err != nil {
			return fmt.Errorf("insert analysis task: %w", err)
		}
		return nil
	}
	if task.CropJSON == "" {
		task.CropJSON = defaultConfigJSON
	}
	if err := q.UpdateTask(ctx, sqlcgen.UpdateTaskParams{
		CameraID:  task.CameraID,
		Enabled:   task.Enabled,
		Name:      task.Name,
		CropJson:  task.CropJSON,
		UpdatedAt: task.UpdatedAt,
		ID:        task.ID,
	}); err != nil {
		return fmt.Errorf("update analysis task: %w", err)
	}
	return nil
}

// syncTaskAlgorithms 先删除已移除的算法子项，再 upsert 保留下来的与新增的子项。
func syncTaskAlgorithms(
	ctx context.Context,
	q *sqlcgen.Queries,
	task *Task,
	now time.Time,
) error {
	keepIDs := make([]string, 0, len(task.Algorithms))
	for _, sub := range task.Algorithms {
		keepIDs = append(keepIDs, sub.AlgorithmID)
	}

	if len(keepIDs) > 0 {
		if err := q.DeleteTaskAlgorithmsExcluding(ctx, sqlcgen.DeleteTaskAlgorithmsExcludingParams{
			TaskID:  task.ID,
			KeepIds: keepIDs,
		}); err != nil {
			return fmt.Errorf("prune removed task algorithms: %w", err)
		}
	} else {
		if err := q.DeleteTaskAlgorithmsByTaskID(ctx, task.ID); err != nil {
			return fmt.Errorf("prune removed task algorithms: %w", err)
		}
	}

	existingList, err := q.ListTaskAlgorithmsByTaskID(ctx, task.ID)
	if err != nil {
		return fmt.Errorf("locate existing task algorithms: %w", err)
	}
	existingMap := make(map[string]sqlcgen.TaskAlgorithm, len(existingList))
	for _, item := range existingList {
		existingMap[item.AlgorithmID] = item
	}

	for i := range task.Algorithms {
		sub := &task.Algorithms[i]
		if existing, ok := existingMap[sub.AlgorithmID]; ok {
			sub.ID = existing.ID
			sub.CreatedAt = existing.CreatedAt
			sub.UpdatedAt = now
			if sub.ConfigJSON == "" {
				sub.ConfigJSON = defaultConfigJSON
			}
			if sub.RegionConfigJSON == "" {
				sub.RegionConfigJSON = defaultConfigJSON
			}
			if sub.ScheduleJSON == "" {
				sub.ScheduleJSON = defaultConfigJSON
			}
			if sub.ClipConfigJSON == "" {
				sub.ClipConfigJSON = defaultConfigJSON
			}
			if err := q.UpdateTaskAlgorithm(ctx, sqlcgen.UpdateTaskAlgorithmParams{
				Enabled:          sub.Enabled,
				SampleFps:        int64(sub.SampleFPS),
				ConfigJson:       sub.ConfigJSON,
				RegionConfigJson: sub.RegionConfigJSON,
				ScheduleJson:     sub.ScheduleJSON,
				ClipConfigJson:   sub.ClipConfigJSON,
				UpdatedAt:        sub.UpdatedAt,
				ID:               sub.ID,
			}); err != nil {
				return fmt.Errorf("update task algorithm %q: %w", sub.AlgorithmID, err)
			}
			continue
		}
		sub.CreatedAt = now
		sub.UpdatedAt = now
		if err := insertTaskAlgorithm(ctx, q, sub); err != nil {
			return fmt.Errorf("insert task algorithm %q: %w", sub.AlgorithmID, err)
		}
	}
	return nil
}

// cameraTaskTaken 报告该摄像头是否已存在分析任务。
func cameraTaskTaken(ctx context.Context, q *sqlcgen.Queries, cameraID string) (bool, error) {
	count, err := q.CountTasksByCameraID(ctx, cameraID)
	if err != nil {
		return false, err
	}
	return count > 0, nil
}

// validateComputeBudget 累加"其它启用中的任务"与"本次任务的启用子项"所需算力点，
// 并按时间切片校验瞬时峰值。
func validateComputeBudget(
	ctx context.Context,
	q *sqlcgen.Queries,
	task *Task,
	excludeTaskID string,
	maxPoints int64,
) error {
	items, err := otherTasksSchedulableItems(ctx, q, excludeTaskID)
	if err != nil {
		return err
	}
	currentItems, err := taskSchedulableItems(ctx, q, task)
	if err != nil {
		return err
	}
	items = append(items, currentItems...)

	if schedule.CalculatePeakPoints(items) > maxPoints {
		return fmt.Errorf("%w: budget limit is %d", ErrComputeBudgetExceeded, maxPoints)
	}
	return nil
}

func taskSchedulableItems(ctx context.Context, q *sqlcgen.Queries, task *Task) ([]schedule.SchedulableItem, error) {
	if !task.Enabled {
		return []schedule.SchedulableItem{}, nil
	}

	items := make([]schedule.SchedulableItem, 0, len(task.Algorithms))
	for _, sub := range task.Algorithms {
		if !sub.Enabled {
			continue
		}
		if sub.SampleFPS < 0 {
			return nil, fmt.Errorf("%w: sample_fps %d cannot be negative", errInvalidTaskConfig, sub.SampleFPS)
		}
		alg, err := q.GetAlgorithmComputeCost(ctx, sub.AlgorithmID)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil, ErrNotFound
		case err != nil:
			return nil, err
		}
		if alg.ComputeCost < 0 {
			return nil, fmt.Errorf("algorithm %q has negative compute_cost %d", sub.AlgorithmID, alg.ComputeCost)
		}
		items = append(items, schedule.SchedulableItem{
			Points:   alg.ComputeCost * int64(sub.SampleFPS),
			Schedule: parseScheduleOrAlwaysActive(sub.ScheduleJSON),
		})
	}
	return items, nil
}

// otherTasksSchedulableItems 汇总除 excludeTaskID 之外、所有启用中任务的算力调度项。
func otherTasksSchedulableItems(
	ctx context.Context,
	q *sqlcgen.Queries,
	excludeTaskID string,
) ([]schedule.SchedulableItem, error) {
	if excludeTaskID != "" {
		rows, err := q.ListActiveAlgorithmAllocationsExcluding(ctx, excludeTaskID)
		if err != nil {
			return nil, err
		}
		items := make([]schedule.SchedulableItem, 0, len(rows))
		for _, a := range rows {
			items = append(items, schedule.SchedulableItem{
				Points:   a.ComputeCost * a.SampleFps,
				Schedule: parseScheduleOrAlwaysActive(a.ScheduleJson),
			})
		}
		return items, nil
	}
	rows, err := q.ListActiveAlgorithmAllocations(ctx)
	if err != nil {
		return nil, err
	}
	items := make([]schedule.SchedulableItem, 0, len(rows))
	for _, a := range rows {
		items = append(items, schedule.SchedulableItem{
			Points:   a.ComputeCost * a.SampleFps,
			Schedule: parseScheduleOrAlwaysActive(a.ScheduleJson),
		})
	}
	return items, nil
}

// parseScheduleOrAlwaysActive 解析时间计划；存量脏数据解析失败时回退为 nil（全时段激活），
// 按最保守的峰值核算算力，避免单条脏数据锁死整库预算写入。
func parseScheduleOrAlwaysActive(raw string) *schedule.WeekSchedule {
	sched, err := schedule.Parse(raw)
	if err != nil {
		return nil
	}
	return sched
}

func attachTaskAlgorithms(ctx context.Context, q *sqlcgen.Queries, rows []sqlcgen.AnalysisTask) ([]Task, error) {
	if len(rows) == 0 {
		return []Task{}, nil
	}
	taskIDs := make([]string, len(rows))
	tasks := make([]Task, len(rows))
	for i, row := range rows {
		tasks[i] = mapTask(row)
		taskIDs[i] = row.ID
	}
	algRows, err := q.ListTaskAlgorithmsByTaskIDs(ctx, taskIDs)
	if err != nil {
		return nil, err
	}
	algByTask := make(map[string][]TaskAlgorithm, len(rows))
	for _, aRow := range algRows {
		algByTask[aRow.TaskID] = append(algByTask[aRow.TaskID], mapTaskAlgorithm(aRow))
	}
	for i := range tasks {
		tasks[i].Algorithms = algByTask[tasks[i].ID]
	}
	return tasks, nil
}

func mapTask(row sqlcgen.AnalysisTask) Task {
	return Task{
		ID:        row.ID,
		CameraID:  row.CameraID,
		Enabled:   row.Enabled,
		Name:      row.Name,
		CropJSON:  row.CropJson,
		CreatedAt: row.CreatedAt,
		UpdatedAt: row.UpdatedAt,
	}
}

func mapTaskAlgorithm(row sqlcgen.TaskAlgorithm) TaskAlgorithm {
	return TaskAlgorithm{
		ID:               row.ID,
		TaskID:           row.TaskID,
		AlgorithmID:      row.AlgorithmID,
		Enabled:          row.Enabled,
		SampleFPS:        int(row.SampleFps),
		ConfigJSON:       row.ConfigJson,
		RegionConfigJSON: row.RegionConfigJson,
		ScheduleJSON:     row.ScheduleJson,
		ClipConfigJSON:   row.ClipConfigJson,
		CreatedAt:        row.CreatedAt,
		UpdatedAt:        row.UpdatedAt,
	}
}

func mapTaskAlgorithms(rows []sqlcgen.TaskAlgorithm) []TaskAlgorithm {
	out := make([]TaskAlgorithm, len(rows))
	for i, row := range rows {
		out[i] = mapTaskAlgorithm(row)
	}
	return out
}
