package camera

// On-demand independent audio stream acquisition for StreamHub.

import (
	"context"
	"time"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/engine"
)

// AcquireAudioStream 为一条按需音频通道获取独立流引用。
//
// ⚠️ 刻意不复用视频分发器的 MediaStream：
// 那个句柄上已经挂着视频订阅，而单句柄单订阅是既有不变量。
// 音频用**自己的消费者 ID + 自己的 Stream 句柄**，原生侧按 URL 去重，
// 因此不会多开一条 RTSP 连接，但音频订阅的任何故障（失败、背压、关流）都不会碰到
// 视频订阅与健康态 —— 这正是本任务最重要的一条隔离。
func (h *StreamHub) AcquireAudioStream(
	ctx context.Context,
	cameraID, role string,
) (*AcquiredAudioStream, error) {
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
		h.logger.Warn("acquire audio media stream failed",
			zap.String("camera_id", cameraID),
			zap.String("role", role),
			zap.Error(err),
		)
		return nil, err
	}

	info, err := waitAudioInfo(ctx, mediaStream)
	if err != nil {
		if closeErr := mediaStream.Close(); closeErr != nil {
			// Intentionally ignored — media stream cleanup on query failure is best-effort.
		}
		h.logger.Warn("query audio info failed",
			zap.String("camera_id", cameraID),
			zap.String("role", role),
			zap.Error(err),
		)
		return nil, err
	}
	return &AcquiredAudioStream{Stream: mediaStream, Info: info}, nil
}

// audioInfoReadyTimeout 是等流进入 running 后查询音频元数据的预算。
//
// acquire 是异步的：on_ready 之前音频元数据还是空的。这里必须等，否则「刚点开喇叭
// 就被告知无音频」这种误判会变成偶发现象，比彻底不支持更难排查。
const audioInfoReadyTimeout = 5 * time.Second

func waitAudioInfo(ctx context.Context, stream MediaStream) (engine.AudioInfo, error) {
	return waitAudioInfoWithin(ctx, stream, audioInfoReadyTimeout)
}

// waitAudioInfoWithin 带预算的版本：预览能力帧只需要一个很短的上限。
func waitAudioInfoWithin(
	ctx context.Context,
	stream MediaStream,
	timeout time.Duration,
) (engine.AudioInfo, error) {
	deadline := time.Now().Add(timeout)
	var lastErr error
	for {
		info, err := stream.AudioInfo(ctx)
		if err == nil {
			return info, nil
		}
		lastErr = err
		if time.Now().After(deadline) {
			return engine.AudioInfo{}, lastErr
		}
		select {
		case <-ctx.Done():
			return engine.AudioInfo{}, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}
