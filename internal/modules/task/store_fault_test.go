package task_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/nikonikowuw/Zhulong/internal/modules/task"
	"gorm.io/gorm"
)

// 本文件通过真实 SQLite 触发器（RAISE(ABORT/IGNORE)）或关闭连接来注入数据库故障，
// 断言写路径和读路径的错误正确向上传播。

func execSQLTrigger(t *testing.T, db *gorm.DB, name, ddl string) {
	t.Helper()
	if err := db.Exec("DROP TRIGGER IF EXISTS " + name).Error; err != nil {
		t.Fatalf("drop trigger %s: %v", name, err)
	}
	if err := db.Exec(ddl).Error; err != nil {
		t.Fatalf("create trigger %s: %v", name, err)
	}
	t.Cleanup(func() {
		_ = db.Exec("DROP TRIGGER IF EXISTS " + name).Error
	})
}

// seedTask 直接写一条任务（用 CreateTask，避免预算语义干扰）。
func seedTask(t *testing.T, store *task.Store, cameraID string, algorithmIDs ...string) *task.Task {
	t.Helper()
	tsk := &task.Task{
		CameraID:   cameraID,
		Enabled:    false,
		Name:       cameraID,
		Algorithms: make([]task.TaskAlgorithm, 0, len(algorithmIDs)),
	}
	for i, id := range algorithmIDs {
		tsk.Algorithms = append(tsk.Algorithms, task.TaskAlgorithm{
			AlgorithmID: id,
			Enabled:     true,
			SampleFPS:   5 + i,
			ConfigJSON:  "{}",
		})
	}
	if err := store.CreateTask(context.Background(), tsk); err != nil {
		t.Fatalf("seed task %s: %v", cameraID, err)
	}
	return tsk
}

func seedCamera(t *testing.T, db *gorm.DB, cameraID string) {
	t.Helper()
	if err := db.Exec(
		"INSERT OR IGNORE INTO cameras (id, name, enabled, revision, created_at, updated_at) VALUES (?, ?, 1, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)",
		cameraID, cameraID,
	).Error; err != nil {
		t.Fatalf("seed camera %s: %v", cameraID, err)
	}
}

func TestStoreCreateTaskPropagatesDriverFailure(t *testing.T) {
	store, db, cleanup := setupTestStore(t)
	defer cleanup()

	const msg = "injected: insert task"
	execSQLTrigger(t, db, "trg_fault_insert_task",
		`CREATE TRIGGER trg_fault_insert_task BEFORE INSERT ON analysis_tasks BEGIN SELECT RAISE(ABORT, '`+msg+`'); END`)

	err := store.CreateTask(context.Background(), &task.Task{CameraID: "cam_create_fail"})
	if err == nil || !strings.Contains(err.Error(), msg) {
		t.Fatalf("expected error containing %q, got %v", msg, err)
	}
}

func TestStoreCreateTaskWithinBudgetPropagatesDriverFailure(t *testing.T) {
	store, db, cleanup := setupTestStore(t)
	defer cleanup()

	const msg = "injected: insert budgeted task"
	execSQLTrigger(t, db, "trg_fault_insert_budget",
		`CREATE TRIGGER trg_fault_insert_budget BEFORE INSERT ON analysis_tasks BEGIN SELECT RAISE(ABORT, '`+msg+`'); END`)

	err := store.CreateTaskWithinBudget(context.Background(), &task.Task{CameraID: "cam_budget_fail"}, 100)
	if err == nil || !strings.Contains(err.Error(), msg) {
		t.Fatalf("expected error containing %q, got %v", msg, err)
	}
}

func TestStoreSaveTaskPropagatesDriverFailures(t *testing.T) {
	t.Run("insert new task row", func(t *testing.T) {
		store, db, cleanup := setupTestStore(t)
		defer cleanup()

		const msg = "injected: save insert"
		execSQLTrigger(t, db, "trg_fault_save_insert",
			`CREATE TRIGGER trg_fault_save_insert BEFORE INSERT ON analysis_tasks BEGIN SELECT RAISE(ABORT, '`+msg+`'); END`)

		err := store.SaveTaskWithinBudget(context.Background(), &task.Task{CameraID: "cam_save_ins"}, 100)
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Fatalf("expected error containing %q, got %v", msg, err)
		}
	})

	t.Run("update task row", func(t *testing.T) {
		store, db, cleanup := setupTestStore(t)
		defer cleanup()

		seedCamera(t, db, "cam_save_upd")
		seeded := seedTask(t, store, "cam_save_upd")
		const msg = "injected: save update"
		execSQLTrigger(t, db, "trg_fault_save_update",
			`CREATE TRIGGER trg_fault_save_update BEFORE UPDATE ON analysis_tasks BEGIN SELECT RAISE(ABORT, '`+msg+`'); END`)

		seeded.Name = "renamed"
		err := store.SaveTaskWithinBudget(context.Background(), seeded, 100)
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Fatalf("expected error containing %q, got %v", msg, err)
		}
	})

	t.Run("prune removed algorithms", func(t *testing.T) {
		store, db, cleanup := setupTestStore(t)
		defer cleanup()

		insertMockAlgorithm(t, db, "algo_keep", "keep", 1)
		insertMockAlgorithm(t, db, "algo_drop", "drop", 1)
		seedCamera(t, db, "cam_save_prune")
		seeded := seedTask(t, store, "cam_save_prune", "algo_keep", "algo_drop")

		const msg = "injected: prune algo"
		execSQLTrigger(t, db, "trg_fault_prune_algo",
			`CREATE TRIGGER trg_fault_prune_algo BEFORE DELETE ON task_algorithms BEGIN SELECT RAISE(ABORT, '`+msg+`'); END`)

		seeded.Algorithms = []task.TaskAlgorithm{{AlgorithmID: "algo_keep", Enabled: true, SampleFPS: 5, ConfigJSON: "{}"}}
		err := store.SaveTaskWithinBudget(context.Background(), seeded, 100)
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Fatalf("expected error containing %q, got %v", msg, err)
		}
	})

	t.Run("update existing algorithm", func(t *testing.T) {
		store, db, cleanup := setupTestStore(t)
		defer cleanup()

		insertMockAlgorithm(t, db, "algo_upd", "upd", 1)
		seedCamera(t, db, "cam_save_algoupd")
		seeded := seedTask(t, store, "cam_save_algoupd", "algo_upd")

		const msg = "injected: update algo"
		execSQLTrigger(t, db, "trg_fault_upd_algo",
			`CREATE TRIGGER trg_fault_upd_algo BEFORE UPDATE ON task_algorithms BEGIN SELECT RAISE(ABORT, '`+msg+`'); END`)

		seeded.Algorithms[0].SampleFPS = 10
		err := store.SaveTaskWithinBudget(context.Background(), seeded, 100)
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Fatalf("expected error containing %q, got %v", msg, err)
		}
	})

	t.Run("insert new algorithm", func(t *testing.T) {
		store, db, cleanup := setupTestStore(t)
		defer cleanup()

		insertMockAlgorithm(t, db, "algo_new", "new", 1)
		seedCamera(t, db, "cam_save_algoins")
		seeded := seedTask(t, store, "cam_save_algoins")

		const msg = "injected: insert algo"
		execSQLTrigger(t, db, "trg_fault_ins_algo",
			`CREATE TRIGGER trg_fault_ins_algo BEFORE INSERT ON task_algorithms BEGIN SELECT RAISE(ABORT, '`+msg+`'); END`)

		seeded.Algorithms = []task.TaskAlgorithm{{AlgorithmID: "algo_new", Enabled: true, SampleFPS: 5, ConfigJSON: "{}"}}
		err := store.SaveTaskWithinBudget(context.Background(), seeded, 100)
		if err == nil || !strings.Contains(err.Error(), msg) {
			t.Fatalf("expected error containing %q, got %v", msg, err)
		}
	})
}

func TestStoreDeleteTaskPropagatesDriverFailure(t *testing.T) {
	store, db, cleanup := setupTestStore(t)
	defer cleanup()

	seedCamera(t, db, "cam_del_fail")
	seeded := seedTask(t, store, "cam_del_fail")
	const msg = "injected: delete task"
	execSQLTrigger(t, db, "trg_fault_del_task",
		`CREATE TRIGGER trg_fault_del_task BEFORE DELETE ON analysis_tasks BEGIN SELECT RAISE(ABORT, '`+msg+`'); END`)

	err := store.DeleteTask(context.Background(), seeded.ID)
	if err == nil || !strings.Contains(err.Error(), msg) {
		t.Fatalf("expected error containing %q, got %v", msg, err)
	}
}

func TestStoreListTasksReportsQueryFailure(t *testing.T) {
	for name, call := range map[string]func(context.Context, *task.Store) error{
		"ListTasks": func(ctx context.Context, s *task.Store) error {
			_, err := s.ListTasks(ctx)
			return err
		},
		"ListTasksByCamera": func(ctx context.Context, s *task.Store) error {
			_, err := s.ListTasksByCamera(ctx, "cam_1")
			return err
		},
		"ListTasksByAlgorithm": func(ctx context.Context, s *task.Store) error {
			_, err := s.ListTasksByAlgorithm(ctx, "algo_1")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, db, cleanup := setupTestStore(t)
			defer cleanup()
			closeUnderlyingDB(t, db)
			if err := call(context.Background(), store); err == nil {
				t.Fatal("expected query failure on closed database, got nil")
			}
		})
	}
}

func TestStoreBudgetDetectsExhaustedState(t *testing.T) {
	store, db, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()

	insertMockAlgorithm(t, db, "algo_exhaust", "exhaust_detector", 100)

	// 用无预算校验的 CreateTask 造出一个"已超额"的脏状态。
	if err := store.CreateTask(ctx, &task.Task{
		CameraID: "cam_exhausted",
		Enabled:  true,
		Algorithms: []task.TaskAlgorithm{
			{AlgorithmID: "algo_exhaust", Enabled: true, SampleFPS: 100, ConfigJSON: "{}"},
		},
	}); err != nil {
		t.Fatalf("seed exhausted task: %v", err)
	}

	// 任何后续写入都必须被拦下——哪怕本次任务本身是停用的。
	err := store.CreateTaskWithinBudget(ctx, &task.Task{CameraID: "cam_after_exhaust"}, 1000)
	if !errors.Is(err, task.ErrComputeBudgetExceeded) {
		t.Fatalf("expected ErrComputeBudgetExceeded, got %v", err)
	}
}
