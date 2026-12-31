package task

import (
	"context"
	"testing"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
)

type stubAIStreamHub struct{}

func (stubAIStreamHub) ResolveAIStreamID(context.Context, string) (uint64, error) { return 0, nil }
func (stubAIStreamHub) ResolveAIStreamBrokerPath(context.Context, string) (string, error) {
	return "", nil
}
func (stubAIStreamHub) ReleaseUnsubscribedAIStream(string)       {}
func (stubAIStreamHub) AICameraIDs() []string                    { return nil }
func (stubAIStreamHub) AttachAIStreamSubscriber(string, string)  {}
func (stubAIStreamHub) ReleaseAIStreamSubscriber(string, string) {}
func (stubAIStreamHub) SetAIPublishRate(context.Context, string, uint32) error {
	return nil
}

// TestSyncBrokerSubscriptionsRequiresWiring guards the defensive path: an unwired
// resolver must not fabricate broker paths, otherwise the supervisor would pass
// bogus --broker arguments to the runner.
func TestSyncBrokerSubscriptionsRequiresWiring(t *testing.T) {
	resolver := NewBrokerSubscriptionResolver(nil, nil, nil)
	paths, err := resolver.SyncBrokerSubscriptions(context.Background(), "algo_a")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(paths) != 0 {
		t.Fatalf("expected no paths from an unwired resolver, got %v", paths)
	}
}

// TestSyncBrokerSubscriptionsPropagatesTaskLookupFailure guards that a task lookup
// error surfaces instead of degrading to "no broker" (which would let the
// runner exit 5 and trip the CRASH_LOOP breaker with the cause hidden).
func TestSyncBrokerSubscriptionsPropagatesTaskLookupFailure(t *testing.T) {
	dataDir := t.TempDir()
	dbStore := database.New(dataDir, zap.NewNop())
	if err := dbStore.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("open database: %v", err)
	}
	if err := dbStore.Close(); err != nil {
		t.Fatalf("close database: %v", err)
	}

	// A closed database makes ListTasksByAlgorithm fail.
	taskStore := NewStore(dbStore)
	resolver := NewBrokerSubscriptionResolver(taskStore, stubAIStreamHub{}, zap.NewNop())

	if _, err := resolver.SyncBrokerSubscriptions(context.Background(), "algo_a"); err == nil {
		t.Fatal("expected SyncBrokerSubscriptions to fail when the task lookup fails")
	}
}

// TestPublishRateUsesCrossPackageMax covers AC10: one broker has a single
// publish rate, so the rate for a camera must be the max sample_fps across ALL
// enabled tasks on that camera, not just the package being resolved.
func TestPublishRateUsesCrossPackageMax(t *testing.T) {
	dataDir := t.TempDir()
	dbStore := database.New(dataDir, zap.NewNop())
	if err := dbStore.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer func() {
		if err := dbStore.Close(); err != nil {
			t.Logf("dbStore.Close error: %v", err)
		}
	}()

	taskStore := NewStore(dbStore)
	resolver := NewBrokerSubscriptionResolver(taskStore, nil, zap.NewNop())
	ctx := context.Background()

	for _, id := range []string{"algo_fast", "algo_slow"} {
		if _, err := dbStore.SQLDB().Exec(
			`INSERT INTO algorithms (
				id, name, version, task_type, category, target_arch, target_device,
				compute_cost, memory_mb, status, created_at, updated_at
			) VALUES (?, ?, '1.0.0', 'detection', 'safety', 'x86_64', 'onnx', 1, 64, 'active', CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
			id, id,
		); err != nil {
			t.Fatalf("seed algorithm %s: %v", id, err)
		}
	}

	for _, camID := range []string{"cam_1", "cam_2"} {
		if _, err := dbStore.SQLDB().Exec(
			`INSERT INTO cameras (id, name, enabled, revision, created_at, updated_at)
			 VALUES (?, ?, 1, 1, CURRENT_TIMESTAMP, CURRENT_TIMESTAMP)`,
			camID, camID,
		); err != nil {
			t.Fatalf("seed camera %s: %v", camID, err)
		}
	}

	tasks := []*Task{
		{
			ID:       "t_cam1",
			CameraID: "cam_1",
			Enabled:  true,
			Algorithms: []TaskAlgorithm{
				{ID: "sub_slow", AlgorithmID: "algo_slow", Enabled: true, SampleFPS: 5},
				{ID: "sub_fast", AlgorithmID: "algo_fast", Enabled: true, SampleFPS: 25},
			},
		},
		{
			ID:       "t_cam2",
			CameraID: "cam_2",
			Enabled:  false,
			Algorithms: []TaskAlgorithm{
				{ID: "sub_disabled", AlgorithmID: "algo_slow", Enabled: true, SampleFPS: 100},
			},
		},
	}
	for _, tItem := range tasks {
		if err := taskStore.CreateTask(ctx, tItem); err != nil {
			t.Fatalf("create task %s: %v", tItem.ID, err)
		}
	}

	rates, err := resolver.publishRateByCamera(ctx)
	if err != nil {
		t.Fatalf("publishRateByCamera: %v", err)
	}
	if got := rates["cam_1"]; got != 25 {
		t.Fatalf("expected cross-package max 25 fps for cam_1, got %d", got)
	}
	if _, ok := rates["cam_2"]; ok {
		t.Fatalf("a disabled task must not produce a publish rate, got %v", rates)
	}
}
