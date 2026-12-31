package camera

// StreamHub core types, preview dispatcher lifecycle, and Close.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"

	"github.com/nikonikowuw/Zhulong/internal/contracts/aitypes"
	"github.com/nikonikowuw/Zhulong/internal/contracts/region"
	"github.com/nikonikowuw/Zhulong/internal/engine"
)

var (
	ErrStreamHubClosed      = errors.New("stream hub is closed")
	ErrCameraDisabled       = errors.New("camera is disabled")
	ErrCameraStreamNotFound = errors.New("camera stream not found")
	// ErrAIStreamInactive 表示该相机当前没有活跃的 AI 分析流，因而没有可用的
	// 解码会话可供抓拍。这是暂时状态（任务停用 / 算法未启动），不是配置错误。
	ErrAIStreamInactive = errors.New("camera has no active AI stream")

	// ErrStreamRecovering 表示引擎交回的是一路**已经失败**的物理流。
	//
	// Native 的 acquire 按 URL 复用：只要旧流还有消费者或仍处于 8 秒宽限期，
	// 它就把同一具失败流原样还回来。把这种引用当成新流交付，等于向调用方
	// 承诺一个永远不会出帧的 broker 路径，所以当场拒绝并交给重连协程接管。
	ErrStreamRecovering = errors.New("stream is recovering from a failure")
)

// defaultMaxWarmStreamDispatchers 是空闲热保留窗口内允许同时存活的分发器数量上限。
//
// 每条热流都还在拉 RTSP、跑包泵、占着 gopCache（单路上限 4 MiB）。若不设上限，
// 「把 16 个机位挨个看过一遍」就等于「16 条流常驻 10 分钟」—— 边缘设备的带宽与内存
// 里没有这笔预算。超上限时按最早进入空闲的顺序立即释放（走 Native 8s grace）。
const defaultMaxWarmStreamDispatchers = 4

// StreamHub 管理全系统的摄像机媒体分发器生命周期与按需订阅。
type StreamHub struct {
	aiConsumer       AIResultConsumer
	store            CameraStore
	flight           singleflight.Group
	engine           MediaEngine
	regionProvider   RegionConfigProvider
	taskCropProvider TaskCropProvider
	clipProvider     ClipPolicyProvider
	registry         *StateRegistry
	logger           *zap.Logger
	eventHub         *EventHub
	dispatchers      map[string]*StreamDispatcher
	aiStreams        map[string]*aiStreamRef
	aiSubscribers    map[string]map[string]struct{}
	// warmOrder 记录处于空闲热保留窗口的分发器 key，最早进入的在前。
	warmOrder     []string
	warmStreamCap int
	cipher        *LazyCipher
	// recoveries 记录每路相机当前在跑的重连协程（按 cameraID）。
	recoveries map[string]*aiRecovery
	// recoveryCtx 是所有重连协程的根上下文，Hub 关闭时统一取消。
	recoveryCtx    context.Context
	cancelRecovery context.CancelFunc
	// reconnectMinDelay / reconnectMaxDelay / recoveryGrace 是重连节奏；
	// 字段化以便测试缩短，生产默认值不变（见 reconnect.go 的常量说明）。
	reconnectMinDelay  time.Duration
	reconnectMaxDelay  time.Duration
	recoveryGrace      time.Duration
	streamReadyTimeout time.Duration
	recoverySeq        uint64
	nextConsumerID     atomic.Uint64
	aiConsumerWG       sync.WaitGroup
	mu                 sync.Mutex
	closed             bool
}

// AcquiredAudioStream 是音频通道专用的流引用与元数据快照。
type AcquiredAudioStream struct {
	Stream MediaStream
	Info   engine.AudioInfo
}

type streamTarget struct {
	RawURI    string
	Transport engine.Transport
}

// aiStreamRef 表示一路相机的 AI 分析流（ConsumerAI 物理拉流 + FrameBroker）。
// 其生命周期由 aiSubscribers 的订阅者集合驱动：
// 任一订阅者存在则保活，全部撤销后才释放。
type aiStreamRef struct {
	stream MediaStream
	aiSub  *engine.AIResultSubscription
	cancel context.CancelFunc

	// applySem（容量 1）串行化「读 provider + SetView」这一个复合动作。
	// 不加它，RefreshTaskCrop（读到 v2）与 existing-ref 快路径（读到 v1）可能倒序生效，
	// 让视图回退到旧配置。串行后「最后写入」必然对应「最后读取」。
	//
	// 刻意用 channel 而不是 sync.Mutex：等锁必须能被 ctx 取消。保存路径带着 200ms
	// 预算进来，Mutex 等锁那段时间不受预算约束——前一次 apply 卡在慢 SQLite 读上时，
	// 「保存不等媒体层」就成了一句空话。
	applySem    chan struct{}
	recorderSem chan struct{}

	// viewMu 保护视图快照。view 是引擎回报的生效 E；viewPrev 只保留上一代，
	// 用于把换窗前已发布的在途帧映射回正确的全幅坐标。
	viewMu      sync.Mutex
	view        region.ViewState
	viewPrev    region.Rect
	viewPending bool

	// noIdentityWarned 保证「结果不带任何帧身份」只告警一次（每条流一代）。
	//
	// 缺 PTS 时抓拍只能退回最新帧，证据图与检测帧的对齐就失效了；这条链路上
	// 没有任何其他地方能看到「PTS 缺失」，所以必须在入口留一条可诊断的痕迹。
	noIdentityWarned atomic.Bool
}

// newAIStreamRef 构造一个视图为全幅的 ref。
func newAIStreamRef(stream MediaStream) *aiStreamRef {
	return &aiStreamRef{
		stream:      stream,
		applySem:    make(chan struct{}, 1),
		recorderSem: make(chan struct{}, 1),
		view:        region.ViewState{Rect: region.Identity()},
		viewPrev:    region.Identity(),
	}
}

// viewFor 选出生效窗口：早于切换点用上一代，否则用当前。
func (r *aiStreamRef) viewFor(timestamp time.Time) region.Rect {
	r.viewMu.Lock()
	defer r.viewMu.Unlock()
	if r.view.Since.IsZero() {
		return r.view.Rect
	}
	if timestamp.Before(r.view.Since) {
		return r.viewPrev
	}
	return r.view.Rect
}

// updateView 吸收引擎回报的生效窗口。
//
// 单调性防护：引擎的切换点只会前进（`advance_since_locked` 取 max(now, last+1)）。
// 零切换点 = 「从未切换过」，更旧的切换点 = 并发读到的旧值；
// 两者都不得覆盖已知状态，否则视图会静默退回旧窗口，整批结果按错的映射落库。
//
// ⚠️ 被忽略的快照**不清 viewPending**：
// NOT_READY 之后的首帧还没到，清了就再也没人去捞它。
func (r *aiStreamRef) updateView(state region.ViewState) {
	r.viewMu.Lock()
	defer r.viewMu.Unlock()
	stale := state.Since.IsZero() || state.Since.Before(r.view.Since)
	if stale && (r.viewPending || !r.view.Since.IsZero()) {
		return
	}
	r.viewPending = false
	if state.Rect != r.view.Rect || !state.Since.Equal(r.view.Since) {
		r.viewPrev = r.view.Rect
		r.view = state
	}
}

// needsViewPoll 报告结果路径是否需要轮询引擎的生效窗口。
//
// 引擎只会在两种情况下自己改窗口：
// 延迟生效（配了 crop 但首帧尺寸还没到）与分辨率热切换。
// 两者都以「本机配过窗口」为前提，所以未裁剪的相机可以完全省掉每条结果一次
// cgo + handle lease；裁剪过的相机必须继续轮询（热切换只有引擎知道）。
func (r *aiStreamRef) needsViewPoll() bool {
	r.viewMu.Lock()
	defer r.viewMu.Unlock()
	return r.viewPending || !r.view.Rect.IsIdentity()
}

func (r *aiStreamRef) setViewPending(pending bool) {
	r.viewMu.Lock()
	r.viewPending = pending
	r.viewMu.Unlock()
}

// AIResultConsumer consumes parsed AI inference results for persistence or business rules.
type AIResultConsumer interface {
	ProcessInferenceResult(ctx context.Context, res aitypes.InferenceResult) error
}

// RegionConfigProvider provides read access to the compiled region configuration
// for a given camera and algorithm.
type RegionConfigProvider interface {
	ConfigFor(cameraID, algorithmID string) (region.Config, bool)
}

// TaskCropProvider 提供任务级裁剪窗口（按相机）。
//
// 返回 (nil, nil) 表示「当前无 crop / 任务不存在 / 任务停用」；error 表示读库或解析失败，
// 调用方必须保留当前视图而不是误清。
type TaskCropProvider interface {
	CropFor(ctx context.Context, cameraID string) (*region.Rect, error)
}

// ClipPolicyProvider 返回某路相机当前是否应开启事件录像环形缓冲及其前段保留时长。
//
// enabled=false 或 preMs<=0 表示关闭并释放缓冲。
type ClipPolicyProvider interface {
	RecorderFor(cameraID string) (preMs int64, enabled bool)
}

// NewStreamHub 构造全局流分发中心。
func NewStreamHub(
	engine MediaEngine,
	store CameraStore,
	cipher *LazyCipher,
	registry *StateRegistry,
	eventHub *EventHub,
	logger *zap.Logger,
) *StreamHub {
	if logger == nil {
		logger = zap.NewNop()
	}
	hub := &StreamHub{
		engine:             engine,
		store:              store,
		cipher:             cipher,
		registry:           registry,
		eventHub:           eventHub,
		logger:             logger.Named("camera.stream_hub"),
		dispatchers:        make(map[string]*StreamDispatcher),
		aiStreams:          make(map[string]*aiStreamRef),
		aiSubscribers:      make(map[string]map[string]struct{}),
		recoveries:         make(map[string]*aiRecovery),
		warmOrder:          []string{},
		warmStreamCap:      defaultMaxWarmStreamDispatchers,
		reconnectMinDelay:  defaultReconnectMinDelay,
		reconnectMaxDelay:  defaultReconnectMaxDelay,
		recoveryGrace:      defaultRecoveryGrace,
		streamReadyTimeout: defaultStreamReadyTimeout,
	}
	hub.recoveryCtx, hub.cancelRecovery = context.WithCancel(context.Background())
	hub.nextConsumerID.Store(1000)
	return hub
}

// HasPacketActivitySource 报告该相机这一路流是否有 Go 侧可见的收包通道。
//
// 预览分发器在 Go 侧逐包可观测；
// AI 分析流只有推理结果，而结果是运动门控之后的产物，
// 不能当作「视频包还在到达」的证据（见 PacketActivitySource）。
func (h *StreamHub) HasPacketActivitySource(cameraID, role string) bool {
	h.mu.Lock()
	d, ok := h.dispatchers[streamKey(cameraID, role)]
	h.mu.Unlock()
	if !ok {
		return false
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	return !d.closed
}

func (h *StreamHub) broadcastState(state *CameraStateInfo) {
	if h.eventHub != nil && state != nil {
		h.eventHub.BroadcastChange(state)
	}
}

func (h *StreamHub) recordPacketActivity(cameraID, role string) {
	if h.registry == nil {
		return
	}
	var wasAbnormal bool
	if st, ok := h.registry.GetState(cameraID); ok && st != nil {
		cameraAbnormal := st.Health != HealthStateOnline ||
			st.Session == SessionStateReconnecting ||
			st.Session == SessionStateError

		var streamAbnormal bool
		if st.Streams != nil && st.Streams[role] != nil {
			stream := st.Streams[role]
			streamAbnormal = stream.Health != HealthStateOnline ||
				stream.Session == SessionStateReconnecting ||
				stream.Session == SessionStateError
		}

		wasAbnormal = cameraAbnormal || streamAbnormal
	}

	state := h.registry.RecordStreamSuccess(
		cameraID,
		0,
		role,
		EvidencePacketActivity,
	)
	if wasAbnormal && state != nil {
		h.broadcastState(state)
	}
}

// streamKey 是分发器在 Hub 内的唯一标识：同一相机的主/子流各占一条。
func streamKey(cameraID, role string) string {
	return cameraID + ":" + role
}

// GetOrCreateDispatcher 获取或按需拉起指定摄像机流的分发器。
func (h *StreamHub) GetOrCreateDispatcher(
	ctx context.Context,
	cameraID, role string,
) (*StreamDispatcher, error) {
	key := streamKey(cameraID, role)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrStreamHubClosed
	}
	if d, ok := h.dispatchers[key]; ok && !d.IsClosed() {
		h.mu.Unlock()
		return d, nil
	}
	h.mu.Unlock()

	// 慢速路径：使用 singleflight 防并发击穿
	val, err, _ := h.flight.Do(key, func() (any, error) {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return nil, ErrStreamHubClosed
		}
		if d, ok := h.dispatchers[key]; ok && !d.IsClosed() {
			h.mu.Unlock()
			return d, nil
		}
		h.mu.Unlock()

		return h.createDispatcher(
			ctx,
			cameraID,
			role,
			key,
		)
	})

	if err != nil {
		return nil, err
	}
	return val.(*StreamDispatcher), nil
}

func (h *StreamHub) resolveStreamTarget(
	ctx context.Context,
	cameraID, role string,
) (streamTarget, error) {
	cam, err := h.store.GetByID(ctx, cameraID)
	if err != nil {
		return streamTarget{}, err
	}
	if cam == nil {
		return streamTarget{}, ErrCameraNotFound
	}
	if !cam.Enabled {
		return streamTarget{}, ErrCameraDisabled
	}

	var targetStream *CameraStream
	for i := range cam.Streams {
		if cam.Streams[i].Role == role {
			targetStream = &cam.Streams[i]
			break
		}
	}
	if targetStream == nil {
		return streamTarget{}, ErrCameraStreamNotFound
	}

	rawBytes, err := h.cipher.Decrypt(targetStream.EncryptedURI, MakeAAD(cameraID, role))
	if err != nil {
		return streamTarget{}, fmt.Errorf("decrypt stream uri: %w", err)
	}

	transport := engine.TransportTCP
	if targetStream.Transport == "udp" {
		transport = engine.TransportUDP
	}
	return streamTarget{RawURI: string(rawBytes), Transport: transport}, nil
}

func (h *StreamHub) createDispatcher(
	ctx context.Context,
	cameraID, role, key string,
) (*StreamDispatcher, error) {
	target, err := h.resolveStreamTarget(ctx, cameraID, role)
	if err != nil {
		return nil, err
	}

	consumerID := h.nextConsumerID.Add(1)
	mediaStream, err := h.engine.AcquireStream(
		ctx,
		target.RawURI,
		consumerID,
		engine.ConsumerPreview,
		engine.StreamOptions{
			Transport: target.Transport,
		},
	)
	if err != nil {
		h.logger.Warn("acquire media stream failed",
			zap.String("camera_id", cameraID),
			zap.String("role", role),
			zap.Error(err),
		)
		return nil, err
	}

	sub, err := mediaStream.Subscribe(ctx, engine.SubscriptionOptions{})
	if err != nil {
		if closeErr := mediaStream.Close(); closeErr != nil {
			// Intentionally ignored — media stream cleanup on subscribe failure is best-effort.
		}
		h.logger.Warn("subscribe media stream failed",
			zap.String("camera_id", cameraID),
			zap.String("role", role),
			zap.Error(err),
		)
		return nil, err
	}

	pumpCtx, cancelPump := context.WithCancel(context.Background())
	dispatcher := NewStreamDispatcher(StreamDispatcherConfig{
		Hub:        h,
		CameraID:   cameraID,
		Role:       role,
		Stream:     mediaStream,
		Sub:        sub,
		CancelPump: cancelPump,
		Logger:     h.logger,
	})

	// 4. 并发二次检查并登记
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		dispatcher.Close()
		return nil, ErrStreamHubClosed
	}

	if existing, ok := h.dispatchers[key]; ok && !existing.IsClosed() {
		h.mu.Unlock()
		dispatcher.Close() // 丢弃多余创建的分发器
		return existing, nil
	}

	h.dispatchers[key] = dispatcher
	var newState *CameraStateInfo
	if h.registry != nil {
		newState = h.registry.UpdateSessionState(cameraID, role, SessionStateRunning)
	}
	h.mu.Unlock()

	if newState != nil {
		h.broadcastState(newState)
	}

	go dispatcher.RunPumpLoop(pumpCtx)

	h.logger.Info("media stream dispatcher started",
		zap.String("camera_id", cameraID),
		zap.String("role", role),
	)

	return dispatcher, nil
}

func (h *StreamHub) removeDispatcher(cameraID, role string) {
	key := streamKey(cameraID, role)
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.dispatchers, key)
	h.dropWarmLocked(key)
}

// markStreamWarm 记录某路流进入空闲热保留窗口，并按上限回收最早进入空闲的那条。
//
// 必须在调用方释放分发器锁之后调用：
// 回收会把受害者 Close 掉，而 Close 会回头拿 Hub 锁。
func (h *StreamHub) markStreamWarm(cameraID, role string) {
	key := streamKey(cameraID, role)

	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.dropWarmLocked(key)
	h.warmOrder = append(h.warmOrder, key)
	var victim *StreamDispatcher
	if h.warmStreamCap > 0 && len(h.warmOrder) > h.warmStreamCap {
		victim = h.dispatchers[h.warmOrder[0]]
		h.warmOrder = h.warmOrder[1:]
	}
	h.mu.Unlock()

	if victim != nil {
		h.logger.Debug("warm stream cap exceeded, releasing idle dispatcher")
		victim.Close()
	}
}

// markStreamActive 把某路流移出空闲热保留集合（有客户端回来了）。
func (h *StreamHub) markStreamActive(cameraID, role string) {
	key := streamKey(cameraID, role)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.dropWarmLocked(key)
}

// dropWarmLocked 从空闲集合中移除指定 key，要求持有 h.mu。
func (h *StreamHub) dropWarmLocked(key string) {
	h.warmOrder = slices.DeleteFunc(h.warmOrder, func(k string) bool { return k == key })
}

// WarmStreams 返回当前处于空闲热保留窗口的流数量。
func (h *StreamHub) WarmStreams() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.warmOrder)
}

// ActiveStreams 返回当前活跃流分发器数量。
func (h *StreamHub) ActiveStreams() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.dispatchers)
}

// Close 停机时安全关闭所有分发器。
func (h *StreamHub) Close() error {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil
	}
	h.closed = true

	list := slices.Collect(maps.Values(h.dispatchers))
	h.dispatchers = make(map[string]*StreamDispatcher)

	// 先停重连：否则停机过程中仍会有协程去 acquire 新流。
	if h.cancelRecovery != nil {
		h.cancelRecovery()
	}
	h.recoveries = make(map[string]*aiRecovery)

	aiList := slices.Collect(maps.Values(h.aiStreams))
	h.aiStreams = make(map[string]*aiStreamRef)
	h.aiSubscribers = make(map[string]map[string]struct{})
	h.warmOrder = []string{}
	h.mu.Unlock()

	for _, d := range list {
		d.Close()
	}
	for _, ref := range aiList {
		if ref.cancel != nil {
			ref.cancel()
		}
		if ref.aiSub != nil {
			if closeErr := ref.aiSub.Close(); closeErr != nil {
				h.logger.Warn("close AI subscription on hub shutdown", zap.Error(closeErr))
			}
		}
	}
	// 无锁等待所有在飞 AI 消费协程退出，避免停机期间 consumer 并发访问下游或已关闭流。
	h.aiConsumerWG.Wait()
	for _, ref := range aiList {
		clearCtx, clearCancel := context.WithTimeout(context.Background(), 2*time.Second)
		if recErr := ref.stream.ConfigureRecorder(clearCtx, engine.RecorderConfig{PreMs: 0}); recErr != nil &&
			!errors.Is(recErr, engine.ErrNotFound) && !errors.Is(recErr, engine.ErrStreamNotReady) {
			h.logger.Warn("disable clip recorder on hub shutdown", zap.Error(recErr))
		}
		clearCancel()
		if err := ref.stream.Close(); err != nil {
			h.logger.Warn("close AI stream on hub shutdown", zap.Error(err))
		}
	}

	h.logger.Info("stream hub stopped, all dispatchers closed")
	return nil
}
