package record_test

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/contracts/aitypes"
	"github.com/nikonikowuw/Zhulong/internal/modules/record"
	"go.uber.org/zap"
)

type recordAlarmCollector struct {
	mu     sync.Mutex
	alarms []record.AlarmEvent
}

func (c *recordAlarmCollector) OnAlarm(_ context.Context, ev record.AlarmEvent) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.alarms = append(c.alarms, ev)
}

func (c *recordAlarmCollector) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.alarms)
}

func (c *recordAlarmCollector) get(index int) record.AlarmEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.alarms[index]
}

func TestAlarmListenerSnapshotJobObserver(t *testing.T) {
	store, _, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()

	svc := record.NewService(store, zap.NewNop())
	collector := &recordAlarmCollector{}
	if err := svc.AttachAlarmListener(collector); err != nil {
		t.Fatalf("attach alarm listener: %v", err)
	}
	svc.Start(ctx)
	defer svc.Stop()

	root := t.TempDir()
	provider := &fakeSnapshotProvider{
		images: []aitypes.SnapshotImage{
			{BoxIndex: -1, JPEG: []byte("full-jpeg")},
			{BoxIndex: 0, JPEG: []byte("crop-jpeg")},
		},
	}
	snapshots := record.NewSnapshotStore(
		provider,
		&fakeMediaRoot{root: root},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	snapshots.Start()
	defer snapshots.Stop()

	if err := svc.AttachSnapshotStore(snapshots); err != nil {
		t.Fatalf("AttachSnapshotStore: %v", err)
	}

	res := aitypes.InferenceResult{
		CameraID:    "cam_01",
		AlgorithmID: "algo_01",
		PTS:         1000,
		Timestamp:   time.Date(2026, 11, 3, 10, 0, 0, 0, time.UTC),
		TaskType:    aitypes.TaskTypeDetection,
		Detections: []aitypes.DetectionItem{
			{Box: [4]float64{0.1, 0.2, 0.3, 0.4}, Label: "no_helmet_alarm", Score: 0.95},
		},
	}

	if err := svc.ProcessInferenceResult(ctx, res); err != nil {
		t.Fatalf("ProcessInferenceResult: %v", err)
	}

	// 等待抓拍 worker 执行与回调
	deadline := time.Now().Add(3 * time.Second)
	for collector.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	if collector.count() != 1 {
		t.Fatalf("expected 1 alarm event, got %d", collector.count())
	}

	ev := collector.get(0)
	if !ev.ImageReady || !ev.CropReady {
		t.Fatalf("expected both images ready, got ImageReady=%v, CropReady=%v", ev.ImageReady, ev.CropReady)
	}
	if ev.ImagePath == "" || ev.CropPath == "" {
		t.Fatalf("expected non-empty paths, got ImagePath=%q, CropPath=%q", ev.ImagePath, ev.CropPath)
	}
	if ev.AlarmType != "no_helmet_alarm" || ev.CameraID != "cam_01" {
		t.Fatalf("unexpected alarm properties: %+v", ev)
	}
	// Extra/Attributes 必须是空 map 而不是 nil：下游（alertpush / SSE）不该
	// 为 null 与 {} 写两套分支，两者在 JSON 里是不同形状。
	if ev.Alarm == nil || ev.Alarm.Extra == nil {
		t.Fatalf("alarm extra must be a non-nil map, got %+v", ev.Alarm)
	}
}

func TestAlarmListenerPartialSnapshotFailure(t *testing.T) {
	store, _, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()

	svc := record.NewService(store, zap.NewNop())
	collector := &recordAlarmCollector{}
	if err := svc.AttachAlarmListener(collector); err != nil {
		t.Fatalf("attach alarm listener: %v", err)
	}
	svc.Start(ctx)
	defer svc.Stop()

	root := t.TempDir()
	// 只提供全幅图，缺少裁剪图 (boxIndex: 0)
	provider := &fakeSnapshotProvider{
		images: []aitypes.SnapshotImage{
			{BoxIndex: -1, JPEG: []byte("full-jpeg")},
		},
	}
	snapshots := record.NewSnapshotStore(
		provider,
		&fakeMediaRoot{root: root},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	snapshots.Start()
	defer snapshots.Stop()

	if err := svc.AttachSnapshotStore(snapshots); err != nil {
		t.Fatalf("AttachSnapshotStore: %v", err)
	}

	res := aitypes.InferenceResult{
		CameraID:    "cam_02",
		AlgorithmID: "algo_01",
		PTS:         2000,
		Timestamp:   time.Date(2026, 11, 3, 11, 0, 0, 0, time.UTC),
		TaskType:    aitypes.TaskTypeDetection,
		Detections: []aitypes.DetectionItem{
			{Box: [4]float64{0.1, 0.2, 0.3, 0.4}, Label: "no_helmet_alarm", Score: 0.95},
		},
	}

	if err := svc.ProcessInferenceResult(ctx, res); err != nil {
		t.Fatalf("ProcessInferenceResult: %v", err)
	}

	deadline := time.Now().Add(3 * time.Second)
	for collector.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}

	if collector.count() != 1 {
		t.Fatalf("expected 1 alarm event, got %d", collector.count())
	}

	ev := collector.get(0)
	if !ev.ImageReady {
		t.Errorf("expected ImageReady=true, got false")
	}
	if ev.CropReady {
		t.Errorf("expected CropReady=false, got true")
	}
	if ev.CropPath != "" {
		t.Errorf("expected CropPath to be cleared on failure, got %q", ev.CropPath)
	}
}

func TestAlarmListenerSweeperTimeoutFallback(t *testing.T) {
	store, _, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()

	svc := record.NewService(store, zap.NewNop())
	collector := &recordAlarmCollector{}
	if err := svc.AttachAlarmListener(collector); err != nil {
		t.Fatalf("attach alarm listener: %v", err)
	}
	svc.Start(ctx)
	defer svc.Stop()

	// 模拟抓拍挂起（不启动 SnapshotStore 的 worker，导致任务永远停留在队列中）
	provider := &fakeSnapshotProvider{}
	snapshots := record.NewSnapshotStore(
		provider,
		&fakeMediaRoot{root: t.TempDir()},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	// 刻意不调 snapshots.Start()
	if err := svc.AttachSnapshotStore(snapshots); err != nil {
		t.Fatalf("AttachSnapshotStore: %v", err)
	}

	res := aitypes.InferenceResult{
		CameraID:    "cam_01",
		AlgorithmID: "algo_01",
		PTS:         3000,
		Timestamp:   time.Date(2026, 11, 3, 12, 0, 0, 0, time.UTC),
		TaskType:    aitypes.TaskTypeDetection,
		Detections: []aitypes.DetectionItem{
			{Box: [4]float64{0.1, 0.2, 0.3, 0.4}, Label: "no_helmet_alarm", Score: 0.95},
		},
	}

	if err := svc.ProcessInferenceResult(ctx, res); err != nil {
		t.Fatalf("ProcessInferenceResult: %v", err)
	}

	// 5s 兜底 sweeper 触发，等待 6s
	deadline := time.Now().Add(7 * time.Second)
	for collector.count() == 0 && time.Now().Before(deadline) {
		time.Sleep(100 * time.Millisecond)
	}

	if collector.count() != 1 {
		t.Fatalf("expected 1 alarm event from sweeper timeout, got %d", collector.count())
	}

	ev := collector.get(0)
	if ev.ImageReady || ev.CropReady {
		t.Fatalf("expected both ready to be false on sweeper timeout, got ImageReady=%v, CropReady=%v",
			ev.ImageReady, ev.CropReady)
	}
}

func TestAlarmListenerFallbackClearsPathsWhenSnapshotEnqueueRejected(t *testing.T) {
	store, _, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()

	svc := record.NewService(store, zap.NewNop())
	collector := &recordAlarmCollector{}
	if err := svc.AttachAlarmListener(collector); err != nil {
		t.Fatalf("attach alarm listener: %v", err)
	}
	// 刻意不调用 svc.Start(ctx)，使 s.accepting == false，触发 dispatchOrEnqueueEvent 的降级分支。

	snapshots := record.NewSnapshotStore(
		&fakeSnapshotProvider{},
		&fakeMediaRoot{root: t.TempDir()},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	// 停止 SnapshotStore，使 Available() 为 true 但 Enqueue() 返回 false。
	snapshots.Stop()
	if err := svc.AttachSnapshotStore(snapshots); err != nil {
		t.Fatalf("AttachSnapshotStore: %v", err)
	}

	res := aitypes.InferenceResult{
		CameraID:    "cam_01",
		AlgorithmID: "algo_01",
		PTS:         4000,
		Timestamp:   time.Date(2026, 11, 3, 13, 0, 0, 0, time.UTC),
		TaskType:    aitypes.TaskTypeDetection,
		Detections: []aitypes.DetectionItem{
			{Box: [4]float64{0.1, 0.2, 0.3, 0.4}, Label: "no_helmet_alarm", Score: 0.95},
		},
	}

	if err := svc.ProcessInferenceResult(ctx, res); err != nil {
		t.Fatalf("ProcessInferenceResult: %v", err)
	}

	if collector.count() != 1 {
		t.Fatalf("expected 1 alarm event, got %d", collector.count())
	}
	ev := collector.get(0)
	if ev.ImageReady || ev.CropReady || ev.ImagePath != "" || ev.CropPath != "" {
		t.Fatalf("expected event without evidence on fallback rejection, got %+v", ev)
	}

	persisted, err := store.GetAlarmByID(ctx, ev.ID)
	if err != nil {
		t.Fatalf("GetAlarmByID(%q): %v", ev.ID, err)
	}
	if persisted == nil {
		t.Fatalf("expected persisted alarm row %q", ev.ID)
	}
	if persisted.ImagePath != "" || persisted.CropPath != "" {
		t.Fatalf(
			"expected snapshot paths cleared in DB when fallback enqueue rejected, got image=%q crop=%q",
			persisted.ImagePath,
			persisted.CropPath,
		)
	}
}
