package record_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/contracts/aitypes"
	"github.com/nikonikowuw/Zhulong/internal/modules/record"
	"go.uber.org/zap"
)

// jpegStub 返回一段结构上像 JPEG 的字节（SOI + 任意负载 + EOI）。
// 写盘测试只关心「字节被原样落地」，不需要真实可解码的图像。
func jpegStub(tag byte) []byte {
	return []byte{0xFF, 0xD8, tag, 0x11, 0x22, 0xFF, 0xD9}
}

// fakeSnapshotProvider 记录收到的请求并返回预置图片。
type fakeSnapshotProvider struct {
	mu       sync.Mutex
	calls    int
	cameraID string
	options  aitypes.SnapshotOptions
	// images 为空时按请求的 boxes 自动生成：boxIndex -1 一张 + 每个框一张。
	images []aitypes.SnapshotImage
	err    error
	// delay 用于验证「Stop 会等在飞任务完成」。
	delay time.Duration
}

func (p *fakeSnapshotProvider) Snapshot(
	_ context.Context,
	cameraID string,
	options aitypes.SnapshotOptions,
) ([]aitypes.SnapshotImage, error) {
	if p.delay > 0 {
		time.Sleep(p.delay)
	}
	p.mu.Lock()
	p.calls++
	p.cameraID = cameraID
	p.options = options
	imgs := p.images
	err := p.err
	p.mu.Unlock()

	if err != nil {
		return nil, err
	}
	if imgs != nil {
		return imgs, nil
	}
	out := []aitypes.SnapshotImage{{BoxIndex: -1, Width: 64, Height: 48, JPEG: jpegStub(0xA0)}}
	for i := range options.Boxes {
		out = append(out, aitypes.SnapshotImage{
			BoxIndex: i, Width: 16, Height: 16, JPEG: jpegStub(byte(0xB0 + i)),
		})
	}
	return out, nil
}

func (p *fakeSnapshotProvider) snapshotCalls() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.calls
}

// lastOptions returns a copy of the most recent request under the same mutex
// the worker writes it with. Reading p.options directly from the test goroutine
// is a data race: Snapshot lands on the SnapshotStore worker goroutine, so the
// test must not touch the field without holding the lock.
func (p *fakeSnapshotProvider) lastOptions() aitypes.SnapshotOptions {
	p.mu.Lock()
	defer p.mu.Unlock()
	opts := p.options
	// Copy the slice header's backing array too: the worker may later reuse or
	// mutate it, and the caller compares element count and contents.
	if opts.Boxes != nil {
		opts.Boxes = append([]aitypes.SnapshotBox(nil), opts.Boxes...)
	}
	return opts
}

// fakeMediaRoot 返回固定媒体根。
type fakeMediaRoot struct {
	root string
	err  error
}

func (m *fakeMediaRoot) MediaRoot(context.Context) (string, error) {
	return m.root, m.err
}

// fakeGate 可切换写入门闸。
type fakeGate struct {
	allow bool
}

func (g *fakeGate) CanWrite() bool { return g.allow }

// waitFor 轮询直到条件成立或超时，避免用固定 sleep 猜时序。
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestSnapshotStoreWritesFullAndCrop(t *testing.T) {
	root := t.TempDir()
	provider := &fakeSnapshotProvider{}
	store := record.NewSnapshotStore(
		provider,
		&fakeMediaRoot{root: root},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	store.Start()
	defer store.Stop()

	fullRel := "snapshots/cam-01/2026-10-20/rec-1.jpg"
	cropRel := "snapshots/cam-01/2026-10-20/rec-1_face.jpg"
	const testTargetPTS = int64(987654321)

	if ok := store.Enqueue(record.NewSnapshotJobWithPTSForTest(
		"cam-01",
		testTargetPTS,
		[]aitypes.SnapshotBox{{0.1, 0.2, 0.4, 0.5}},
		[]record.SnapshotOutputForTest{
			{BoxIndex: -1, RelPath: fullRel},
			{BoxIndex: 0, RelPath: cropRel},
		},
	)); !ok {
		t.Fatal("enqueue rejected")
	}

	waitFor(t, "both files written", func() bool {
		_, errFull := os.Stat(filepath.Join(root, fullRel))
		_, errCrop := os.Stat(filepath.Join(root, cropRel))
		return errFull == nil && errCrop == nil
	})

	// 全幅图与裁剪图的内容必须各自独立：不能因为索引错位而写反。
	fullBytes, err := os.ReadFile(filepath.Join(root, fullRel))
	if err != nil {
		t.Fatalf("read full: %v", err)
	}
	cropBytes, err := os.ReadFile(filepath.Join(root, cropRel))
	if err != nil {
		t.Fatalf("read crop: %v", err)
	}
	if !bytes.Equal(fullBytes, jpegStub(0xA0)) {
		t.Errorf("full image content mismatch: %x", fullBytes)
	}
	if !bytes.Equal(cropBytes, jpegStub(0xB0)) {
		t.Errorf("crop image content mismatch: %x", cropBytes)
	}

	// 请求必须带上质量与裁剪框，且必须正确透传 PTS。
	opts := provider.lastOptions()
	if opts.Quality != 85 {
		t.Errorf("expected quality 85, got %d", opts.Quality)
	}
	if opts.PTS != testTargetPTS {
		t.Errorf("expected PTS %d, got %d", testTargetPTS, opts.PTS)
	}
	if len(opts.Boxes) != 1 {
		t.Errorf("expected 1 box, got %d", len(opts.Boxes))
	}
}

func TestSnapshotStoreSkipsWhenGateClosed(t *testing.T) {
	root := t.TempDir()
	provider := &fakeSnapshotProvider{}
	gate := &fakeGate{allow: false}
	store := record.NewSnapshotStore(
		provider,
		&fakeMediaRoot{root: root},
		gate,
		85,
		zap.NewNop(),
	)
	store.Start()
	defer store.Stop()

	rel := "snapshots/cam-01/2026-10-20/blocked.jpg"
	store.Enqueue(record.NewSnapshotJobForTest("cam-01", nil,
		[]record.SnapshotOutputForTest{{BoxIndex: -1, RelPath: rel}}))

	// 门闸关闭时根本不应该发起抓拍（连编码都不做），这才是真正的省资源。
	time.Sleep(150 * time.Millisecond)
	if provider.snapshotCalls() != 0 {
		t.Errorf("expected no snapshot calls when gate is closed, got %d", provider.snapshotCalls())
	}
	if _, err := os.Stat(filepath.Join(root, rel)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected no file, got err=%v", err)
	}
}

func TestSnapshotStoreSurvivesProviderFailure(t *testing.T) {
	root := t.TempDir()
	provider := &fakeSnapshotProvider{err: errors.New("no active AI stream")}
	store := record.NewSnapshotStore(
		provider,
		&fakeMediaRoot{root: root},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	store.Start()
	defer store.Stop()

	rel := "snapshots/cam-01/2026-10-20/missing.jpg"
	store.Enqueue(record.NewSnapshotJobForTest("cam-01", nil,
		[]record.SnapshotOutputForTest{{BoxIndex: -1, RelPath: rel}}))

	waitFor(t, "provider called once", func() bool { return provider.snapshotCalls() == 1 })
	if _, err := os.Stat(filepath.Join(root, rel)); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("expected no file after provider failure, got err=%v", err)
	}
}

func TestSnapshotStoreStopDrainsQueue(t *testing.T) {
	root := t.TempDir()
	provider := &fakeSnapshotProvider{delay: 30 * time.Millisecond}
	store := record.NewSnapshotStore(
		provider,
		&fakeMediaRoot{root: root},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	store.Start()

	rel := "snapshots/cam-01/2026-10-20/drained.jpg"
	if !store.Enqueue(record.NewSnapshotJobForTest("cam-01", nil,
		[]record.SnapshotOutputForTest{{BoxIndex: -1, RelPath: rel}})) {
		t.Fatal("enqueue rejected")
	}

	// Stop 必须等在飞任务写完，否则 DB 里会留下指向不存在文件的路径。
	store.Stop()

	if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
		t.Fatalf("expected file to be written before Stop returns: %v", err)
	}
}

// TestSnapshotStoreRejectsEnqueueAfterStop 钉住「停机后不得再入队」。
//
// 只靠 select 里的 <-s.stop 判定是不够的：队列有空位时两个 case 同时就绪，
// Go 会随机选一个，于是 Stop 之后仍可能入队成功，而 worker 已经退出 ——
// 记录里就留下一条永不落盘的路径。
func TestSnapshotStoreRejectsEnqueueAfterStop(t *testing.T) {
	root := t.TempDir()
	store := record.NewSnapshotStore(
		&fakeSnapshotProvider{},
		&fakeMediaRoot{root: root},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	store.Start()
	store.Stop()
	store.Stop() // 幂等：重复 Stop 不得 panic 或阻塞

	job := record.NewSnapshotJobForTest("cam-01", nil,
		[]record.SnapshotOutputForTest{{BoxIndex: -1, RelPath: "snapshots/cam-01/2026-10-20/late.jpg"}})
	for i := 0; i < 64; i++ {
		if store.Enqueue(job) {
			t.Fatalf("enqueue #%d accepted after Stop; the job would never be written", i)
		}
	}
}

func TestSnapshotStoreUnavailableWhenDependenciesMissing(t *testing.T) {
	store := record.NewSnapshotStore(
		nil,
		nil,
		nil,
		85,
		zap.NewNop(),
	)
	if store.Available() {
		t.Error("store with nil provider/media must report unavailable")
	}
	if store.Enqueue(record.NewSnapshotJobForTest("cam-01", nil,
		[]record.SnapshotOutputForTest{{BoxIndex: -1, RelPath: "snapshots/x.jpg"}})) {
		t.Error("enqueue must be rejected when dependencies are missing")
	}
}

func TestServiceDoesNotWriteSnapshotsWhenRecordBatchInsertFails(t *testing.T) {
	store, _, cleanup := setupTestStore(t)
	defer cleanup()
	root := t.TempDir()
	provider := &fakeSnapshotProvider{}
	snapshots := record.NewSnapshotStore(
		provider,
		&fakeMediaRoot{root: root},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	snapshots.Start()
	defer snapshots.Stop()

	svc := record.NewService(store, zap.NewNop())
	if err := svc.AttachSnapshotStore(snapshots); err != nil {
		t.Fatalf("AttachSnapshotStore: %v", err)
	}
	res := aitypes.InferenceResult{
		CameraID:    "cam_01",
		AlgorithmID: "missing-algorithm",
		Timestamp:   time.Now().UTC(),
		TaskType:    aitypes.TaskTypeDetection,
		Detections: []aitypes.DetectionItem{
			{Box: [4]float64{0.1, 0.1, 0.5, 0.8}, Label: "person", Score: 0.9},
		},
	}
	// 写库失败必须上抛：调用方（StreamHub）会连同 camera_id 记一条 Warn，
	// 这比 record 域内部悄悄记一行更有用。
	err := svc.ProcessInferenceResult(context.Background(), res)
	if err == nil {
		t.Fatal("expected persistence error for unknown algorithm foreign key")
	}

	if provider.snapshotCalls() != 0 {
		t.Fatalf("snapshot provider called despite failed record batch: %d", provider.snapshotCalls())
	}
	if _, statErr := os.Stat(filepath.Join(root, "snapshots")); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("unexpected snapshot output after failed record batch, err=%v", statErr)
	}
}

// TestServiceEnqueuesSnapshotOnRecord 验证落库路径确实会登记抓拍任务，
// 且记录的 imagePath 与写入的文件路径一致。
func TestServiceEnqueuesSnapshotOnRecord(t *testing.T) {
	store, dbStore, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()

	root := t.TempDir()
	provider := &fakeSnapshotProvider{}
	snapshots := record.NewSnapshotStore(
		provider,
		&fakeMediaRoot{root: root},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	snapshots.Start()
	defer snapshots.Stop()

	svc := record.NewService(store, zap.NewNop())
	if err := svc.AttachSnapshotStore(snapshots); err != nil {
		t.Fatalf("AttachSnapshotStore: %v", err)
	}

	captureTime := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	res := aitypes.InferenceResult{
		CameraID:    "cam_01",
		AlgorithmID: "algo_01",
		PTS:         1000,
		Timestamp:   captureTime,
		TaskType:    aitypes.TaskTypeDetection,
		Detections: []aitypes.DetectionItem{
			{Box: [4]float64{0.2, 0.3, 0.6, 0.8}, Label: "fire", Score: 0.91},
		},
	}

	if err := svc.ProcessInferenceResult(ctx, res); err != nil {
		t.Fatalf("ProcessInferenceResult: %v", err)
	}

	// 记录必须已经落库（抓拍是异步的，但落库是同步的）。
	var alarms []record.Alarm
	if err := dbStore.DB().Find(&alarms).Error; err != nil {
		t.Fatalf("query alarms: %v", err)
	}
	if len(alarms) != 1 {
		t.Fatalf("expected 1 alarm, got %d", len(alarms))
	}
	alarm := alarms[0]
	if alarm.ImagePath == "" {
		t.Fatal("alarm.ImagePath must not be empty")
	}

	// 抓拍任务应当被登记，最终文件与高价值保护标记都出现在记录声明的路径旁。
	waitFor(t, "alarm image and protection marker written", func() bool {
		_, imageErr := os.Stat(filepath.Join(root, alarm.ImagePath))
		_, markerErr := os.Stat(filepath.Join(root, alarm.ImagePath) + ".lock")
		return imageErr == nil && markerErr == nil
	})

	// 烟火类告警无目标裁剪框：只应出全幅图，不应请求任何裁剪。
	// 读之前必须走带锁的访问器：options 是 worker goroutine 写的。
	if opts := provider.lastOptions(); len(opts.Boxes) != 0 {
		t.Errorf("scene-wide alarm must not request crops, got %d boxes", len(opts.Boxes))
	}
}

// TestSnapshotStoreClearsPathsOnSnapshotFailure 验证当底层视频源截图失败时，
// 数据库中预填的图片路径会被自动清空，防止前端拿到死链。
func TestSnapshotStoreClearsPathsOnSnapshotFailure(t *testing.T) {
	store, dbStore, cleanup := setupTestStore(t)
	defer cleanup()
	ctx := context.Background()

	root := t.TempDir()
	provider := &fakeSnapshotProvider{err: errors.New("stream decoding unavailable")}
	snapshots := record.NewSnapshotStore(
		provider,
		&fakeMediaRoot{root: root},
		&fakeGate{allow: true},
		85,
		zap.NewNop(),
	)
	if err := snapshots.AttachPathCleaner(store); err != nil {
		t.Fatalf("AttachPathCleaner: %v", err)
	}
	snapshots.Start()
	defer snapshots.Stop()

	svc := record.NewService(store, zap.NewNop())
	if err := svc.AttachSnapshotStore(snapshots); err != nil {
		t.Fatalf("AttachSnapshotStore: %v", err)
	}

	captureTime := time.Date(2026, 10, 20, 9, 0, 0, 0, time.UTC)
	res := aitypes.InferenceResult{
		CameraID:    "cam_01",
		AlgorithmID: "algo_01",
		PTS:         1000,
		Timestamp:   captureTime,
		TaskType:    aitypes.TaskTypeVehicleStructure,
		Vehicles: []aitypes.VehicleItem{
			{
				TrackID:      101,
				VehicleBox:   [4]float64{0.1, 0.2, 0.5, 0.6},
				VehicleScore: 0.92,
				Plates: []aitypes.PlateSubItem{
					{
						Box:         [4]float64{0.2, 0.3, 0.4, 0.5},
						Score:       0.95,
						PlateNumber: "粤B12345",
					},
				},
			},
		},
	}

	if err := svc.ProcessInferenceResult(ctx, res); err != nil {
		t.Fatalf("ProcessInferenceResult: %v", err)
	}

	// 等待异步抓拍失败后清空路径
	waitFor(t, "capture snapshot paths cleared on failure", func() bool {
		var caps []record.Capture
		if err := dbStore.DB().Find(&caps).Error; err != nil || len(caps) != 1 {
			return false
		}
		return caps[0].ImagePath == "" && caps[0].CropPath == ""
	})
}

// TestSnapshotStoreVerifiesFrameIdentity 钉住「证据图与检测结果同帧」的自证：
// Worker 必须把结果携带的帧身份传给 Native，并把 Native 回报的**实际**帧身份与它
// 比对。不一致时计入 Mismatched 并告警，但图仍然照常落盘 —— 有图总比没图强，
// 缺的是「这张图能不能当证据」这个结论。
func TestSnapshotStoreVerifiesFrameIdentity(t *testing.T) {
	const (
		expectedPTS  = int64(1400)
		expectedTime = int64(5013)
	)
	cases := []struct {
		name         string
		jobPTS       int64
		jobTime      int64
		source       aitypes.SnapshotSource
		wantMismatch int64
	}{
		{
			name:    "exact match by capture time",
			jobPTS:  expectedPTS,
			jobTime: expectedTime,
			source: aitypes.SnapshotSource{
				PTS: expectedPTS, CaptureTimeMs: expectedTime, Exact: true,
			},
			wantMismatch: 0,
		},
		{
			name:    "capture time mismatch",
			jobPTS:  expectedPTS,
			jobTime: expectedTime,
			source: aitypes.SnapshotSource{
				PTS: expectedPTS, CaptureTimeMs: 5002, Exact: false,
			},
			wantMismatch: 1,
		},
		{
			name:    "identity matches but native refused to confirm it",
			jobPTS:  expectedPTS,
			jobTime: expectedTime,
			source: aitypes.SnapshotSource{
				PTS: expectedPTS, CaptureTimeMs: expectedTime, Exact: false,
			},
			wantMismatch: 1,
		},
		{
			name:    "pts only fallback",
			jobPTS:  expectedPTS,
			jobTime: 0,
			source: aitypes.SnapshotSource{
				PTS: expectedPTS, Exact: true,
			},
			wantMismatch: 0,
		},
		{
			name:    "pts only mismatch",
			jobPTS:  expectedPTS,
			jobTime: 0,
			source: aitypes.SnapshotSource{
				PTS: 1300, Exact: true,
			},
			wantMismatch: 1,
		},
		{
			name:    "result carries no frame identity",
			jobPTS:  0,
			jobTime: 0,
			source: aitypes.SnapshotSource{
				PTS: 1400, CaptureTimeMs: 5013, Exact: false,
			},
			wantMismatch: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rel := "snapshots/cam-01/2026-10-20/identity.jpg"
			provider := &fakeSnapshotProvider{images: []aitypes.SnapshotImage{{
				BoxIndex: -1, Width: 64, Height: 48, JPEG: jpegStub(0xA0), Source: tc.source,
			}}}
			root := t.TempDir()
			store := record.NewSnapshotStore(
				provider,
				&fakeMediaRoot{root: root},
				&fakeGate{allow: true},
				85,
				zap.NewNop(),
			)
			store.Start()

			if !store.Enqueue(record.NewSnapshotJobWithIdentityForTest("cam-01", tc.jobPTS, tc.jobTime,
				nil, []record.SnapshotOutputForTest{{BoxIndex: -1, RelPath: rel}})) {
				t.Fatal("enqueue rejected")
			}
			store.Stop()

			if got := store.Mismatched(); got != tc.wantMismatch {
				t.Fatalf("Mismatched() = %d, want %d", got, tc.wantMismatch)
			}
			// 身份不匹配也绝不能丢掉证据图：现场靠它判断「当时画面里到底有什么」。
			if _, err := os.Stat(filepath.Join(root, rel)); err != nil {
				t.Fatalf("evidence image must be written regardless of identity mismatch: %v", err)
			}
			if got := provider.lastOptions().CaptureTimeMs; got != tc.jobTime {
				t.Fatalf("CaptureTimeMs forwarded to native = %d, want %d", got, tc.jobTime)
			}
		})
	}
}
