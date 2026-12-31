package camera

// AI stream lifecycle, broker path resolution, stats, and inference fan-out.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/contracts/aitypes"
	"github.com/nikonikowuw/Zhulong/internal/contracts/region"
	"github.com/nikonikowuw/Zhulong/internal/engine"
)

// AICameraIDs 返回当前存在 AI 订阅者或活跃 AI 流的全部相机 ID。
// 供上层解析流程收敛订阅关系使用（它需要看到自己已不再订阅的相机）。
func (h *StreamHub) AICameraIDs() []string {
	h.mu.Lock()
	defer h.mu.Unlock()

	ids := make([]string, 0, len(h.aiSubscribers)+len(h.aiStreams))
	seen := make(map[string]struct{}, len(h.aiSubscribers)+len(h.aiStreams))
	for cameraID := range h.aiSubscribers {
		seen[cameraID] = struct{}{}
		ids = append(ids, cameraID)
	}
	for cameraID := range h.aiStreams {
		if _, ok := seen[cameraID]; ok {
			continue
		}
		ids = append(ids, cameraID)
	}
	slices.Sort(ids)
	return ids
}

// ResolveAIStreamID 解析指定相机 AI 分析流的引擎流编号。
//
// 先走 ResolveAIStreamBrokerPath 确保 AI 流已激活（它同时负责拉起拉流与 flight 去重），
// 再从已建立的引用上取编号：调用方拿到的编号与 broker socket 属于同一路流。
func (h *StreamHub) ResolveAIStreamID(ctx context.Context, cameraID string) (uint64, error) {
	if _, err := h.ResolveAIStreamBrokerPath(ctx, cameraID); err != nil {
		return 0, err
	}
	h.mu.Lock()
	ref, ok := h.aiStreams[cameraID]
	h.mu.Unlock()
	if !ok || ref.stream == nil {
		return 0, ErrStreamHubClosed
	}
	return ref.stream.StreamID(ctx)
}

// ResolveAIStreamBrokerPath 解析指定相机 AI 分析流的 FrameBroker socket 路径，
// 并在该流尚未激活时以 ConsumerAI 模式拉起物理拉流（固定 main 角色）。
//
// ⚠️ 本方法只负责「解析」，不建立订阅关系。
// 调用方拿到路径后必须在同一次解析流程内调用 AttachAIStreamSubscriber，
// 否则该流会在下一次 ResolveAIStream 时被回收。
func (h *StreamHub) ResolveAIStreamBrokerPath(
	ctx context.Context,
	cameraID string,
) (string, error) {
	if err := h.waitForRecoveryGate(ctx, cameraID); err != nil {
		return "", err
	}
	return h.acquireAIStreamBrokerPath(ctx, cameraID)
}

// acquireAIStreamBrokerPath 是 ResolveAIStreamBrokerPath 的无门禁版本：
// 调用方（重连协程）自己已经等过宽限期，再走一遍门禁只会重复等待。
func (h *StreamHub) acquireAIStreamBrokerPath(
	ctx context.Context,
	cameraID string,
) (string, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return "", ErrStreamHubClosed
	}
	if ref, ok := h.aiStreams[cameraID]; ok {
		h.mu.Unlock()
		// 已存在的流也要跟一次配置：订阅者可能在任务保存后重连，
		// 而 RefreshTaskCrop 恰好落在释放/重建的空档里。
		// 代价是订阅路径上一次 task 读库（每台相机每次解析一次，频率跟着算法包重启走）；
		// 换成「只在 dirty 时读」需要额外维护配置版本号，当前规模不值得。
		h.applyTaskCrop(ctx, cameraID, ref)
		return ref.stream.BrokerPath(ctx)
	}
	h.mu.Unlock()

	flightKey := "ai:" + cameraID
	val, err, _ := h.flight.Do(flightKey, func() (any, error) {
		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			return "", ErrStreamHubClosed
		}
		if ref, ok := h.aiStreams[cameraID]; ok {
			h.mu.Unlock()
			h.applyTaskCrop(ctx, cameraID, ref)
			path, err := ref.stream.BrokerPath(ctx)
			return path, err
		}
		h.mu.Unlock()

		target, err := h.resolveStreamTarget(ctx, cameraID, StreamRoleMain)
		if err != nil {
			return "", err
		}

		consumerID := h.nextConsumerID.Add(1)
		mediaStream, err := h.engine.AcquireStream(
			ctx,
			target.RawURI,
			consumerID,
			engine.ConsumerAI,
			engine.StreamOptions{
				Transport: target.Transport,
			},
		)
		if err != nil {
			return "", err
		}

		// 引擎按 URL 复用物理流：旧流仍在宽限期或还有其它消费者时，
		// 交回的可能是同一路已经失败的流。
		// 交给调用方前必须认出来，否则它会拿到一个永远不出帧的 broker。
		if status, failed := streamIsFailed(ctx, mediaStream); failed {
			if closeErr := mediaStream.Close(); closeErr != nil {
				h.logger.Warn("close failed AI stream after detection",
					zap.String("camera_id", cameraID), zap.Error(closeErr))
			}
			if status.Error != nil {
				return "", fmt.Errorf("%w: %v", ErrStreamRecovering, status.Error)
			}
			return "", ErrStreamRecovering
		}

		// 受理 ≠ 可用：等它真的跑起来再交付 broker 路径。
		if err := h.awaitStreamReady(ctx, mediaStream); err != nil {
			if closeErr := mediaStream.Close(); closeErr != nil {
				h.logger.Warn("close AI stream after it never became ready",
					zap.String("camera_id", cameraID), zap.Error(closeErr))
			}
			return "", err
		}

		// 视图必须在首个订阅建立前生效：算法包一订阅就可能立刻收到帧，
		// 迟一步应用等于允许若干帧按全幅坐标解码，后续逆映射会静默错位。
		ref := newAIStreamRef(mediaStream)
		h.applyTaskCrop(ctx, cameraID, ref)

		path, err := mediaStream.BrokerPath(ctx)
		if err != nil {
			if closeErr := mediaStream.Close(); closeErr != nil {
				h.logger.Warn("close AI stream after broker path failure",
					zap.String("camera_id", cameraID), zap.Error(closeErr))
			}
			return "", err
		}

		aiSub, err := mediaStream.SubscribeAIResults(context.Background())
		var cancel context.CancelFunc
		if err != nil {
			h.logger.Warn("subscribe AI results for camera failed",
				zap.String("camera_id", cameraID), zap.Error(err))
		}
		var consumeCtx context.Context
		if err == nil && aiSub != nil {
			consumeCtx, cancel = context.WithCancel(context.Background())
			ref.aiSub = aiSub
			ref.cancel = cancel
		}

		h.mu.Lock()
		if h.closed {
			h.mu.Unlock()
			if cancel != nil {
				cancel()
			}
			if aiSub != nil {
				if closeSubErr := aiSub.Close(); closeSubErr != nil {
					h.logger.Warn("close AI subscription failed", zap.Error(closeSubErr))
				}
			}
			if closeErr := mediaStream.Close(); closeErr != nil {
				h.logger.Warn("close AI stream after hub shutdown",
					zap.String("camera_id", cameraID), zap.Error(closeErr))
			}
			return "", ErrStreamHubClosed
		}
		h.aiStreams[cameraID] = ref
		var newState *CameraStateInfo
		if h.registry != nil {
			newState = h.registry.UpdateSessionState(cameraID, StreamRoleMain, SessionStateRunning)
		}
		if consumeCtx != nil {
			// 在持有 h.mu 且确认 !h.closed 时登记 WaitGroup，防止与 Close() 中的 Wait() 并发竞态。
			h.aiConsumerWG.Add(1)
		}
		h.mu.Unlock()

		if newState != nil {
			h.broadcastState(newState)
		}

		// 先注册再启动消费者：注册之前没有任何路径能拿到 ref，
		// 消费者一跑起来就必须能读到正确的窗口快照。
		if consumeCtx != nil {
			go func() {
				defer h.aiConsumerWG.Done()
				h.consumeAIResults(
					consumeCtx,
					cameraID,
					ref,
					aiSub,
				)
			}()
		}

		// 若该相机有启用录像的任务，在 AI 流拉起后立即配置原生环形缓冲。
		h.applyRecorderForCamera(ctx, cameraID, ref)

		return path, nil
	})

	if err != nil {
		return "", err
	}
	return val.(string), nil
}

// AttachAIStreamSubscriber 登记一个 AI 流订阅者，使该相机的 AI 流在本次解析后保持存活。
// 同一 subscriberID 重复登记是幂等的。
func (h *StreamHub) AttachAIStreamSubscriber(cameraID, subscriberID string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	subs := h.aiSubscribers[cameraID]
	if subs == nil {
		subs = make(map[string]struct{})
		h.aiSubscribers[cameraID] = subs
	}
	subs[subscriberID] = struct{}{}
}

// ReleaseAIStreamSubscriber 注销一个 AI 流订阅者；当该相机的订阅者集合清空时，
// 释放底层 ConsumerAI 拉流与 FrameBroker。
func (h *StreamHub) ReleaseAIStreamSubscriber(cameraID, subscriberID string) {
	h.mu.Lock()
	subs, ok := h.aiSubscribers[cameraID]
	if !ok {
		h.mu.Unlock()
		return
	}

	delete(subs, subscriberID)
	if len(subs) > 0 {
		h.mu.Unlock()
		return
	}

	delete(h.aiSubscribers, cameraID)
	toClose, aiSub, newState := h.detachAIStreamLocked(cameraID)
	h.mu.Unlock()

	h.closeAIStreamResources(cameraID, toClose, aiSub, newState)
}

// ReleaseUnsubscribedAIStream releases an AI stream acquired during a failed
// multi-camera resolve only if no subscriber currently holds it.
func (h *StreamHub) ReleaseUnsubscribedAIStream(cameraID string) {
	h.mu.Lock()
	if len(h.aiSubscribers[cameraID]) > 0 {
		h.mu.Unlock()
		return
	}
	toClose, aiSub, newState := h.detachAIStreamLocked(cameraID)
	h.mu.Unlock()

	h.closeAIStreamResources(cameraID, toClose, aiSub, newState)
}

func (h *StreamHub) detachAIStreamLocked(cameraID string) (MediaStream, *engine.AIResultSubscription, *CameraStateInfo) {
	var toClose MediaStream
	var aiSub *engine.AIResultSubscription
	// 没人再要这一路流：立刻停掉在跑的重连，别为已停用的任务持续拉流。
	if rec, ok := h.recoveries[cameraID]; ok {
		rec.cancel()
		delete(h.recoveries, cameraID)
	}
	if ref, ok := h.aiStreams[cameraID]; ok {
		delete(h.aiStreams, cameraID)
		toClose = ref.stream
		aiSub = ref.aiSub
		if ref.cancel != nil {
			ref.cancel()
		}
	}

	var newState *CameraStateInfo
	if toClose != nil && h.registry != nil {
		var hasDispatcher bool
		for _, role := range []string{StreamRoleMain, StreamRoleSub} {
			if _, ok := h.dispatchers[cameraID+":"+role]; ok {
				hasDispatcher = true
				break
			}
		}
		if !hasDispatcher {
			newState = h.registry.UpdateSessionState(cameraID, StreamRoleMain, SessionStateIdle)
		}
	}
	return toClose, aiSub, newState
}

func (h *StreamHub) closeAIStreamResources(
	cameraID string,
	toClose MediaStream,
	aiSub *engine.AIResultSubscription,
	newState *CameraStateInfo,
) {
	// Close the synchronous CGO AI subscription outside h.mu so other cameras
	// are not stalled while the native callback thread drains.
	if aiSub != nil {
		if closeErr := aiSub.Close(); closeErr != nil {
			// Intentionally ignored — AI subscription cleanup is best-effort.
		}
	}
	if toClose != nil {
		// 清除视图必须发生在关闭之前：流交回引擎池后可能被无 crop 的相机复用，
		// 上一任的窗口会变成别人的默认值（而且是静默的）。
		clearCtx, clearCancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer clearCancel()
		_, err := toClose.SetView(clearCtx, nil)
		isIgnorable := errors.Is(err, engine.ErrNotFound) || errors.Is(err, engine.ErrStreamNotReady)
		if err != nil && !isIgnorable {
			h.logger.Warn("clear AI view before release failed",
				zap.String("camera_id", cameraID), zap.Error(err))
		}
		if recErr := toClose.ConfigureRecorder(clearCtx, engine.RecorderConfig{PreMs: 0}); recErr != nil &&
			!errors.Is(recErr, engine.ErrNotFound) && !errors.Is(recErr, engine.ErrStreamNotReady) {
			h.logger.Warn("disable clip recorder before release failed",
				zap.String("camera_id", cameraID), zap.Error(recErr))
		}

		if err := toClose.Close(); err != nil {
			h.logger.Warn("release AI stream after last subscriber left",
				zap.String("camera_id", cameraID), zap.Error(err))
		}
	}

	if newState != nil {
		h.broadcastState(newState)
	}
}

// SetAIPublishRate 动态配置指定相机的 AI 帧发布速率上限。
// 相机当前没有活跃 AI 流时返回 nil（无发布通道可配置）。
func (h *StreamHub) SetAIPublishRate(ctx context.Context, cameraID string, fps uint32) error {
	h.mu.Lock()
	ref := h.aiStreams[cameraID]
	h.mu.Unlock()

	if ref == nil {
		return nil
	}
	return ref.stream.SetPublishRate(ctx, fps)
}

// AIStreamBrokerStats 返回该相机 AI 分析流上各算法包的帧投递统计快照。
//
// 用途：回答「这一路到底投给了谁、丢了多少」。FrameBroker 内部一直有 per-client 的
// in_flight / delivered / dropped 计数，但此前没有任何出口，宿主只能靠 CPU 占用猜。
//
// 语义（⚠️ 与 ResolveAIStreamBrokerPath 的区别）：
//   - 只读观测，**不会**为了查询而拉起拉流：没有活跃 AI 流时如实返回
//     ErrAIStreamInactive。
//   - 先在锁内取 ref 再在锁外调用原生接口 —— 与 Snapshot 一致；把原生调用留在锁内
//     会让一次统计查询阻塞所有相机的流操作。
//   - 第二个返回值是客户端**总数**，可能大于 len(clients)（截断）。
func (h *StreamHub) AIStreamBrokerStats(
	ctx context.Context,
	cameraID string,
) ([]engine.BrokerClientStats, uint32, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, 0, ErrStreamHubClosed
	}
	ref := h.aiStreams[cameraID]
	h.mu.Unlock()

	if ref == nil {
		return nil, 0, ErrAIStreamInactive
	}
	return ref.stream.BrokerClients(ctx)
}

func (h *StreamHub) handleAIStreamFailure(cameraID string, err error) {
	h.mu.Lock()
	var toClose MediaStream
	if ref, ok := h.aiStreams[cameraID]; ok {
		delete(h.aiStreams, cameraID)
		toClose = ref.stream
		if ref.cancel != nil {
			ref.cancel()
		}
	}
	h.mu.Unlock()

	if toClose != nil {
		if closeErr := toClose.Close(); closeErr != nil {
			h.logger.Warn("close failed AI stream",
				zap.String("camera_id", cameraID), zap.Error(closeErr))
		}
	}

	if h.registry != nil {
		newState := h.registry.RecordStreamFailure(StreamFailureParams{
			CameraID:       cameraID,
			Role:           StreamRoleMain,
			Reason:         "ai_stream_failed",
			ErrorMessage:   err.Error(),
			IsMediaSession: true,
		})
		if newState != nil {
			h.broadcastState(newState)
		}
	}

	// 失败不会自愈是 Native 层的契约（无隐式重连），所以业务层必须接住：
	// 只要还有算法包想要这一路流，就按指数退避重建。
	h.scheduleAIRecovery(cameraID)
}

func (h *StreamHub) consumeAIResults(
	ctx context.Context,
	cameraID string,
	ref *aiStreamRef,
	sub *engine.AIResultSubscription,
) {
	defer sub.Close()
	for {
		data, err := sub.Next(ctx)
		if err != nil {
			if errors.Is(err, context.Canceled) || errors.Is(err, engine.ErrClosed) {
				return
			}
			// 错误可能来自上一代流：重连或任务同步已经重建了新流时，
			// 一条迟到的旧错误不得把刚建好的新流拆掉。
			if !h.aiSubscriptionIsCurrent(cameraID, sub) {
				h.logger.Debug("ignoring failure from a superseded AI stream subscription",
					zap.String("camera_id", cameraID), zap.Error(err))
				return
			}
			h.logger.Warn("ai stream failed",
				zap.String("camera_id", cameraID), zap.Error(err))
			h.handleAIStreamFailure(cameraID, err)
			return
		}

		h.recordPacketActivity(cameraID, StreamRoleMain)

		// The AI stream is per-camera and shared by every algorithm runner attached to that
		// camera, so this hub cannot attribute a result to one algorithm. The runner is the
		// only party that knows, and it stamps algorithm_id into the payload (passed to it via
		// --algorithm-id); ParseInferenceResult prefers that payload value. The argument stays
		// empty on purpose: a guessed non-empty value would silently mis-attribute results
		// from other algorithms whenever the payload omits the field.
		res, err := aitypes.ParseInferenceResult(cameraID, "", data)
		if err != nil {
			h.logger.Warn("parse ai result failed",
				zap.String("camera_id", cameraID),
				zap.Error(err),
				zap.Int("payload_len", len(data)))
			continue
		}

		// 引擎是生效窗口的唯一权威：只有配置过窗口（或待生效）的路由才轮询快照，
		// 未裁剪的相机因此零 cgo 开销。轮询本身不能省：切换点之后仍可能有旧窗口帧到达
		// （发布线程与解码线程不是同一个），延迟生效与分辨率热切换也只有引擎知道。
		if ref.needsViewPoll() {
			if state, stateErr := ref.stream.GetView(ctx); stateErr == nil {
				ref.updateView(state)
			}
		}
		res = region.Reproject(res, ref.viewFor(res.Timestamp))

		// 帧身份（pts / capture_time_ms）是证据抓拍的唯一锚点：两者都没有时，
		// Native 只能抓最新帧，证据图与这次检测结果无法绑定。
		if res.PTS <= 0 && res.CaptureTimeMs <= 0 && ref.noIdentityWarned.CompareAndSwap(false, true) {
			h.logger.Warn("ai result carries no frame identity (pts / capture_time_ms): evidence snapshots fall back to the latest frame",
				zap.String("camera_id", cameraID),
				zap.String("algorithm_id", res.AlgorithmID))
		}

		h.mu.Lock()
		consumer := h.aiConsumer
		regionProv := h.regionProvider
		h.mu.Unlock()

		if regionProv != nil && res.AlgorithmID != "" {
			if cfg, ok := regionProv.ConfigFor(res.CameraID, res.AlgorithmID); ok && !cfg.IsEmpty() {
				res = cfg.Filter(res)
			}
		}

		// 先向前端 SSE 低延迟广播（非阻塞写内存 channel），再执行落库/抓拍 consumer，
		// 避免 SQLite 事务或 JPEG 抓拍编码把实时预览画框拖慢数十毫秒。
		if h.eventHub != nil {
			h.eventHub.BroadcastAIResult(res)
		}

		if consumer != nil {
			if err := consumer.ProcessInferenceResult(ctx, res); err != nil {
				h.logger.Warn("process ai result by consumer failed",
					zap.String("camera_id", cameraID),
					zap.Error(err))
			}
		}
	}
}
