package camera

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"testing"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"go.uber.org/zap"
)

func TestHealthSchedulerActivePacketTimeout(t *testing.T) {
	tempDir := t.TempDir()
	dbStore := database.New(tempDir, zap.NewNop())
	if err := dbStore.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("OpenAndMigrate failed: %v", err)
	}
	defer dbStore.Close()

	km := NewKeyManager(tempDir)
	cipher, err := km.InitOrLoadKey(false)
	if err != nil {
		t.Fatalf("InitOrLoadKey failed: %v", err)
	}
	store := NewCameraStore(dbStore)
	registry := NewStateRegistry()
	hub := NewEventHub(registry)
	defer hub.Close()

	scheduler := NewHealthScheduler(store, cipher, registry, hub, nil, zap.NewNop())

	// Create camera
	cam := &Camera{
		ID:      "cam_active_test",
		Name:    "Active Cam",
		Enabled: true,
	}
	if err := store.Create(context.Background(), cam, nil); err != nil {
		t.Fatalf("Create camera failed: %v", err)
	}
	registry.InitCameraState(cam)

	// Set stream to running, and simulate last packet arrived 5 seconds ago
	registry.UpdateSessionState("cam_active_test", StreamRoleMain, SessionStateRunning)
	registry.RecordStreamSuccess("cam_active_test", 0, StreamRoleMain, EvidencePacketActivity)

	// Inject old lastCheckedAt
	oldTime := time.Now().UTC().Add(-5 * time.Second)
	registry.mu.Lock()
	registry.states["cam_active_test"].Streams[StreamRoleMain].LastCheckedAt = &oldTime
	registry.mu.Unlock()

	// Run active monitor scan
	scheduler.monitorActiveStreams()

	state, ok := registry.GetState("cam_active_test")
	if !ok {
		t.Fatal("state not found")
	}

	mainStream := state.Streams[StreamRoleMain]
	if mainStream.Session != SessionStateReconnecting || mainStream.Health != HealthStateError {
		t.Fatalf("expected packet timeout to trigger reconnecting & error, got session=%s health=%s",
			mainStream.Session, mainStream.Health)
	}

	// When new video packets arrive, session must recover to running and health to online.
	recoveredState := registry.RecordStreamSuccess("cam_active_test", 0, StreamRoleMain, EvidencePacketActivity)
	if recoveredState.Health != HealthStateOnline || recoveredState.Session != SessionStateRunning {
		t.Fatalf("expected packet arrival to recover to online & running, got health=%s session=%s",
			recoveredState.Health, recoveredState.Session)
	}
}

func TestHealthSchedulerTriggerCheck(t *testing.T) {
	addr, cleanup := startMockRTSPServer(t, func(conn net.Conn) {
		defer conn.Close()
		r := bufio.NewReader(conn)
		_, _, cseq, _, err := readMockRTSPRequest(r)
		if err != nil {
			return
		}
		resp := fmt.Sprintf("RTSP/1.0 200 OK\r\nCSeq: %s\r\nContent-Type: application/sdp\r\nContent-Length: %d\r\n\r\n%s",
			cseq, len(sampleH264SDP), sampleH264SDP)
		if _, writeErr := conn.Write([]byte(resp)); writeErr != nil {
			t.Logf("mock rtsp write error: %v", writeErr)
		}
	})
	defer cleanup()

	tempDir := t.TempDir()
	dbStore := database.New(tempDir, zap.NewNop())
	if err := dbStore.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("OpenAndMigrate failed: %v", err)
	}
	defer dbStore.Close()

	km := NewKeyManager(tempDir)
	cipher, err := km.InitOrLoadKey(false)
	if err != nil {
		t.Fatalf("InitOrLoadKey failed: %v", err)
	}
	store := NewCameraStore(dbStore)
	registry := NewStateRegistry()
	hub := NewEventHub(registry)
	defer hub.Close()

	scheduler := NewHealthScheduler(store, cipher, registry, hub, NewDescribeClient(), zap.NewNop())

	rawURI := fmt.Sprintf("rtsp://%s/live/main", addr)
	aad := MakeAAD("cam_sched_01", StreamRoleMain)
	encrypted, err := cipher.Encrypt([]byte(rawURI), aad)
	if err != nil {
		t.Fatalf("cipher.Encrypt failed: %v", err)
	}

	cam := &Camera{
		ID:      "cam_sched_01",
		Name:    "Sched Cam",
		Enabled: true,
	}
	streams := []CameraStream{
		{
			Role:         StreamRoleMain,
			Protocol:     ProtocolRTSP,
			EncryptedURI: encrypted,
			Transport:    TransportTCP,
			Codec:        "h264",
			Width:        1920,
			Height:       1080,
		},
	}
	if err := store.Create(context.Background(), cam, streams); err != nil {
		t.Fatalf("store.Create failed: %v", err)
	}
	registry.InitCameraState(cam)

	// Trigger immediate check
	state, err := scheduler.TriggerCheck(context.Background(), "cam_sched_01")
	if err != nil {
		t.Fatalf("TriggerCheck failed: %v", err)
	}

	if state.Health != HealthStateOnline {
		t.Fatalf("expected online state after check, got: %+v", state)
	}
}

func TestHealthSchedulerGracefulStopCancelsProbes(t *testing.T) {
	tempDir := t.TempDir()
	dbStore := database.New(tempDir, zap.NewNop())
	if err := dbStore.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("OpenAndMigrate failed: %v", err)
	}
	defer dbStore.Close()

	km := NewKeyManager(tempDir)
	cipher, err := km.InitOrLoadKey(false)
	if err != nil {
		t.Fatalf("InitOrLoadKey failed: %v", err)
	}
	store := NewCameraStore(dbStore)
	registry := NewStateRegistry()
	hub := NewEventHub(registry)
	defer hub.Close()

	// 启动一个监听但不读取的挂起 TCP 服务器，模拟网络阻塞
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen failed: %v", err)
	}
	defer l.Close()

	hangingAddr := l.Addr().String()

	scheduler := NewHealthScheduler(store, cipher, registry, hub, nil, zap.NewNop())
	cam := &Camera{
		ID:      "cam_hanging",
		Name:    "Hanging Cam",
		Enabled: true,
	}
	uri := fmt.Sprintf("rtsp://%s/live", hangingAddr)
	aad := MakeAAD(cam.ID, StreamRoleMain)
	encrypted, err := cipher.Encrypt([]byte(uri), aad)
	if err != nil {
		t.Fatalf("cipher.Encrypt failed: %v", err)
	}
	streams := []CameraStream{
		{
			Role:         StreamRoleMain,
			Protocol:     ProtocolRTSP,
			EncryptedURI: encrypted,
			Transport:    TransportTCP,
			Codec:        "h264",
			Width:        1920,
			Height:       1080,
		},
	}
	if err := store.Create(context.Background(), cam, streams); err != nil {
		t.Fatalf("store.Create failed: %v", err)
	}
	registry.InitCameraState(cam)

	// 启动异步探测
	scheduler.checkStreamAsync(cam, &streams[0])

	// 稍等让 goroutine 建立连接
	time.Sleep(50 * time.Millisecond)

	// 调用 Stop，记录耗时
	start := time.Now()
	stopDone := make(chan struct{})
	go func() {
		scheduler.Stop()
		close(stopDone)
	}()

	select {
	case <-stopDone:
		elapsed := time.Since(start)
		if elapsed > 2*time.Second {
			t.Fatalf("scheduler.Stop took %v, expected < 1s due to context cancellation", elapsed)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scheduler.Stop hung for > 3s without canceling in-flight probe")
	}
}

func TestHealthSchedulerSkipsDescribeForGB28181Streams(t *testing.T) {
	tempDir := t.TempDir()
	dbStore := database.New(tempDir, zap.NewNop())
	if err := dbStore.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("open database: %v", err)
	}
	defer func() {
		if err := dbStore.Close(); err != nil {
			t.Logf("dbStore.Close error: %v", err)
		}
	}()

	km := NewKeyManager(tempDir)
	cipher, err := km.InitOrLoadKey(false)
	if err != nil {
		t.Fatalf("init key: %v", err)
	}
	store := NewCameraStore(dbStore)
	registry := NewStateRegistry()
	hub := NewEventHub(registry)
	defer hub.Close()

	scheduler := NewHealthScheduler(store, cipher, registry, hub, nil, zap.NewNop())

	cam := &Camera{ID: "cam_gb_skip", Name: "GB Channel", Enabled: true, Revision: 1}
	uri := "gb28181://34020000001180000001/34020000001310000001"
	encrypted, err := cipher.Encrypt([]byte(uri), MakeAAD(cam.ID, StreamRoleMain))
	if err != nil {
		t.Fatalf("encrypt uri: %v", err)
	}
	stream := CameraStream{
		CameraID:     cam.ID,
		Role:         StreamRoleMain,
		Protocol:     ProtocolGB28181,
		EncryptedURI: encrypted,
		Transport:    TransportUDP,
	}
	if err := store.Create(context.Background(), cam, []CameraStream{stream}); err != nil {
		t.Fatalf("create camera: %v", err)
	}
	registry.InitCameraState(cam)

	scheduler.checkStream(context.Background(), cam, &stream)

	// A GB28181 source has no RTSP endpoint to DESCRIBE. Probing it would record
	// uri_error and broadcast that false state on every interval, so the state must stay
	// "unknown" until the native GB input supplies real evidence (S4).
	state, ok := registry.GetState(cam.ID)
	if !ok {
		t.Fatal("expected the camera state to exist")
	}
	streamState := state.Streams[StreamRoleMain]
	if streamState == nil {
		t.Fatal("expected the main stream state to exist")
	}
	if streamState.Health != HealthStateUnknown {
		t.Errorf("expected health unknown, got %q (reason %q)", streamState.Health, streamState.Reason)
	}
	if streamState.Reason == "uri_error" {
		t.Error("the RTSP describe path must not run for a gb28181 stream")
	}
}

// packetActivityStub 是 PacketActivitySource 的固定答案版本。
type packetActivityStub struct {
	visible bool
}

func (s packetActivityStub) HasPacketActivitySource(cameraID, role string) bool {
	return s.visible
}

// TestHealthSchedulerSkipsPacketTimeoutWithoutPacketVisibility 守住现场根因：
// AI 分析流在 Go 侧只暴露推理结果（且被运动门控吞掉），不能按「4 秒没结果」判超时。
// 同一时刻 broker 其实还在按 sample_fps 投帧 —— 假超时会把会话永久钉在 reconnecting。
func TestHealthSchedulerSkipsPacketTimeoutWithoutPacketVisibility(t *testing.T) {
	tempDir := t.TempDir()
	dbStore := database.New(tempDir, zap.NewNop())
	if err := dbStore.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("OpenAndMigrate failed: %v", err)
	}
	defer dbStore.Close()

	km := NewKeyManager(tempDir)
	cipher, err := km.InitOrLoadKey(false)
	if err != nil {
		t.Fatalf("InitOrLoadKey failed: %v", err)
	}
	store := NewCameraStore(dbStore)
	registry := NewStateRegistry()
	hub := NewEventHub(registry)
	defer hub.Close()

	cam := &Camera{ID: "cam_ai_only", Name: "AI Only", Enabled: true}
	if err := store.Create(context.Background(), cam, nil); err != nil {
		t.Fatalf("create camera: %v", err)
	}
	registry.InitCameraState(cam)

	scheduler := NewHealthScheduler(store, cipher, registry, hub, nil, zap.NewNop())
	if err := scheduler.AttachPacketActivitySource(packetActivityStub{visible: false}); err != nil {
		t.Fatalf("AttachPacketActivitySource: %v", err)
	}

	registry.UpdateSessionState("cam_ai_only", StreamRoleMain, SessionStateRunning)
	registry.RecordStreamSuccess("cam_ai_only", 0, StreamRoleMain, EvidencePacketActivity)

	oldTime := time.Now().UTC().Add(-30 * time.Second)
	registry.mu.Lock()
	registry.states["cam_ai_only"].Streams[StreamRoleMain].LastCheckedAt = &oldTime
	registry.mu.Unlock()

	scheduler.monitorActiveStreams()

	state, ok := registry.GetState("cam_ai_only")
	if !ok {
		t.Fatal("state not found")
	}
	mainStream := state.Streams[StreamRoleMain]
	if mainStream.Session != SessionStateRunning || mainStream.Health != HealthStateOnline {
		t.Fatalf("AI-only stream must not be failed on result silence, got session=%s health=%s",
			mainStream.Session, mainStream.Health)
	}
}

// TestHealthSchedulerMonitorsStreamsWithPacketVisibility 确认放行条件没有把预览流一起放过：
// 有 Go 侧收包通道时，4 秒静默仍然要判超时。
func TestHealthSchedulerMonitorsStreamsWithPacketVisibility(t *testing.T) {
	tempDir := t.TempDir()
	dbStore := database.New(tempDir, zap.NewNop())
	if err := dbStore.OpenAndMigrate(context.Background()); err != nil {
		t.Fatalf("OpenAndMigrate failed: %v", err)
	}
	defer dbStore.Close()

	km := NewKeyManager(tempDir)
	cipher, err := km.InitOrLoadKey(false)
	if err != nil {
		t.Fatalf("InitOrLoadKey failed: %v", err)
	}
	store := NewCameraStore(dbStore)
	registry := NewStateRegistry()
	hub := NewEventHub(registry)
	defer hub.Close()

	cam := &Camera{ID: "cam_preview", Name: "Preview", Enabled: true}
	if err := store.Create(context.Background(), cam, nil); err != nil {
		t.Fatalf("create camera: %v", err)
	}
	registry.InitCameraState(cam)

	scheduler := NewHealthScheduler(store, cipher, registry, hub, nil, zap.NewNop())
	if err := scheduler.AttachPacketActivitySource(packetActivityStub{visible: true}); err != nil {
		t.Fatalf("AttachPacketActivitySource: %v", err)
	}

	registry.UpdateSessionState("cam_preview", StreamRoleMain, SessionStateRunning)
	registry.RecordStreamSuccess("cam_preview", 0, StreamRoleMain, EvidencePacketActivity)

	oldTime := time.Now().UTC().Add(-5 * time.Second)
	registry.mu.Lock()
	registry.states["cam_preview"].Streams[StreamRoleMain].LastCheckedAt = &oldTime
	registry.mu.Unlock()

	scheduler.monitorActiveStreams()

	state, ok := registry.GetState("cam_preview")
	if !ok {
		t.Fatal("state not found")
	}
	mainStream := state.Streams[StreamRoleMain]
	if mainStream.Session != SessionStateReconnecting || mainStream.Health != HealthStateError {
		t.Fatalf("expected a real packet timeout for a preview stream, got session=%s health=%s",
			mainStream.Session, mainStream.Health)
	}
}
