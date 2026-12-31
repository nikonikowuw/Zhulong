package camera

// Task crop updates, snapshot capture, and event clip recorder triggers on AI streams.

import (
	"context"
	"errors"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/engine"
)

// RefreshTaskCrop 让指定相机的 AI 流重新读取并应用任务级 crop。
//
// 非阻塞语义：没有活跃 AI 流时直接返回（下一次 acquire 会带上最新配置）；
// 读库/应用失败只记日志，绝不让「保存任务」因为媒体层问题失败。
func (h *StreamHub) RefreshTaskCrop(ctx context.Context, cameraID string) {
	h.mu.Lock()
	ref := h.aiStreams[cameraID]
	h.mu.Unlock()
	if ref == nil {
		return
	}
	h.applyTaskCrop(ctx, cameraID, ref)
}

// applyTaskCrop 读取 provider 并把视图应用到流上。
//
// 并发口径分两层：applySem 串行化「读 + 写」保证「最后写入 = 最后读取」；等锁本身
// 吃调用方的 ctx——保存路径带着 200ms 预算进来，别人正在跑就直接放弃（Debug 留痕）。
// 放弃不会丢配置：每次 apply 都重读 provider，下一次 acquire / 保存会带上最新值。
func (h *StreamHub) applyTaskCrop(ctx context.Context, cameraID string, ref *aiStreamRef) {
	if ref == nil || ref.stream == nil {
		return
	}

	h.mu.Lock()
	provider := h.taskCropProvider
	logger := h.logger
	h.mu.Unlock()
	if provider == nil {
		return
	}
	if logger == nil {
		logger = zap.NewNop()
	}

	// ctx 没有 Done 通道时（Background/WithoutCancel）这一支永远不会就绪，等价于纯等锁。
	select {
	case ref.applySem <- struct{}{}:
		defer func() { <-ref.applySem }()
	case <-ctx.Done():
		logger.Debug("skip AI view refresh: another apply holds the slot",
			zap.String("camera_id", cameraID), zap.Error(ctx.Err()))
		return
	}

	crop, err := provider.CropFor(ctx, cameraID)
	if err != nil {
		logger.Warn("read task crop failed; keeping current AI view",
			zap.String("camera_id", cameraID), zap.Error(err))
		return
	}

	state, err := ref.stream.SetView(ctx, crop)
	if err != nil {
		switch {
		case errors.Is(err, engine.ErrStreamNotReady):
			// 配置已登记在引擎里，首个解码帧到达后自动生效。
			ref.setViewPending(true)
		case errors.Is(err, engine.ErrNotFound):
			// 流已失效：不冒错给调用方，后续 acquire 会重建并重新应用。
		default:
			logger.Warn("apply task crop failed; keeping current AI view",
				zap.String("camera_id", cameraID), zap.Error(err))
		}
		return
	}
	ref.updateView(state)
}

// Snapshot 对指定相机的 AI 分析流执行抓拍（全幅 + 可选裁剪），返回 JPEG 字节流。
//
// 语义（⚠️ 调用方必须了解）：
//   - 若 options.PTS > 0，优先在 Native 的两级抓拍历史中精确匹配对应帧；未指定
//     （PTS <= 0）抓最新帧，目标帧滑出窗口时退回 **PTS 最近**的帧（不是最新帧）。
//     副本环约覆盖最近 1.2s 的已发布帧，超出后与结果之间的偏差就不再可忽略。
//   - 相机当前没有活跃 AI 流时返回 ErrAIStreamInactive，不自行拉起拉流：
//     默默拉流会引来无法解释的带宽消耗与运维困惑。
//   - 本调用同步执行 JPEG 编码（RK3568 1080p 约 35~60ms），必须在独立 goroutine
//     中调用，绝不能阻塞 AI 结果消费 goroutine。
func (h *StreamHub) Snapshot(
	ctx context.Context,
	cameraID string,
	options engine.SnapshotOptions,
) ([]engine.SnapshotImage, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return nil, ErrStreamHubClosed
	}
	ref := h.aiStreams[cameraID]
	h.mu.Unlock()

	if ref == nil {
		h.logger.Warn("StreamHub.Snapshot: no active AI stream for camera",
			zap.String("camera_id", cameraID))
		return nil, ErrAIStreamInactive
	}
	imgs, err := ref.stream.Snapshot(ctx, options)
	if err != nil {
		h.logger.Warn("StreamHub.Snapshot: stream.Snapshot failed",
			zap.String("camera_id", cameraID), zap.Error(err))
	}
	return imgs, err
}

// TriggerClip 在指定相机当前活跃的 AI 物理流上发起或延长事件录像片段。
//
// 相机没有活跃 AI 流时返回 ErrAIStreamInactive，不自行拉流。
func (h *StreamHub) TriggerClip(
	ctx context.Context,
	cameraID string,
	req engine.ClipTriggerRequest,
) (engine.ClipTriggerResult, error) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return engine.ClipTriggerResult{}, ErrStreamHubClosed
	}
	ref := h.aiStreams[cameraID]
	h.mu.Unlock()

	if ref == nil {
		h.logger.Warn("StreamHub.TriggerClip: no active AI stream for camera",
			zap.String("camera_id", cameraID))
		return engine.ClipTriggerResult{}, ErrAIStreamInactive
	}
	res, err := ref.stream.TriggerClip(ctx, req)
	if err != nil {
		h.logger.Warn("StreamHub.TriggerClip: stream.TriggerClip failed",
			zap.String("camera_id", cameraID), zap.Error(err))
	}
	return res, err
}

// RefreshRecorders 按当前 ClipPolicyProvider 重新配置所有活跃 AI 流的环形缓冲。
func (h *StreamHub) RefreshRecorders(ctx context.Context) {
	h.mu.Lock()
	if h.closed || h.clipProvider == nil {
		h.mu.Unlock()
		return
	}
	refs := make(map[string]*aiStreamRef, len(h.aiStreams))
	for camID, ref := range h.aiStreams {
		if ref != nil && ref.stream != nil {
			refs[camID] = ref
		}
	}
	provider := h.clipProvider
	h.mu.Unlock()

	for camID, ref := range refs {
		h.applyRecorderWithProvider(ctx, camID, ref, provider)
	}
}

func (h *StreamHub) applyRecorderForCamera(ctx context.Context, cameraID string, ref *aiStreamRef) {
	h.mu.Lock()
	provider := h.clipProvider
	h.mu.Unlock()
	if provider == nil || ref == nil || ref.stream == nil {
		return
	}
	h.applyRecorderWithProvider(ctx, cameraID, ref, provider)
}

func (h *StreamHub) applyRecorderWithProvider(
	ctx context.Context,
	cameraID string,
	ref *aiStreamRef,
	provider ClipPolicyProvider,
) {
	if ref == nil || ref.stream == nil {
		return
	}
	// 与 applyTaskCrop 同理：串行化「读 provider + ConfigureRecorder」，防止并发切流与关闭录像倒序生效。
	if ref.recorderSem != nil {
		select {
		case ref.recorderSem <- struct{}{}:
			defer func() { <-ref.recorderSem }()
		case <-ctx.Done():
			return
		}
	}
	preMs, enabled := provider.RecorderFor(cameraID)
	if !enabled || preMs <= 0 {
		preMs = 0
	}
	if err := ref.stream.ConfigureRecorder(ctx, engine.RecorderConfig{PreMs: preMs}); err != nil {
		h.logger.Warn("StreamHub: ConfigureRecorder failed",
			zap.String("camera_id", cameraID),
			zap.Int64("pre_ms", preMs),
			zap.Error(err))
	}
}
