package engine

/*
#cgo CFLAGS: -I${SRCDIR}/../../native/include
#include <stdint.h>
#include <stdlib.h>
#include <Zhulong/engine.h>
*/
import "C"

import (
	"context"
	"unsafe"

	"github.com/nikonikowuw/Zhulong/internal/contracts/aitypes"
)

// Pure-Go snapshot contracts live in internal/contracts/aitypes so consumers like
// internal/modules/record do not inherit CGO/FFmpeg solely for value types.
const (
	MaxSnapshotBoxes       = aitypes.MaxSnapshotBoxes
	DefaultSnapshotQuality = aitypes.DefaultSnapshotQuality
)

type (
	SnapshotBox     = aitypes.SnapshotBox
	SnapshotSource  = aitypes.SnapshotSource
	SnapshotImage   = aitypes.SnapshotImage
	SnapshotOptions = aitypes.SnapshotOptions
)

// Snapshot 对指定流执行抓拍（全幅 + 可选裁剪），返回完整 JPEG 字节流。
//
// ⚠️ 语义与陷阱（与 C ABI 文档保持一致）：
//   - 若 options.PTS > 0，优先在 Native 的两级抓拍历史中精确匹配对应帧（4 帧借用环 →
//     约 1.2s / 24 MiB 像素副本环）；目标帧滑出窗口时退回 **PTS 最近**的帧（不是最新帧），
//     并计入 Native 的 snapshot_miss_count、按 1s 限频打 `snapshot_pts_evicted` 告警。
//   - 该流必须已有活跃的 AI 解码会话（即已有 AI 消费者），否则返回 StatusNotFound。
//   - 本调用同步执行 JPEG 编码（RK3568 上 1080p 约 35~60ms），不可在热路径或
//     Native 回调中调用。
//
// 返回的 JPEG 切片已深拷贝进 Go 堆，与原生句柄生命周期无关，调用方可以自由持有。
func (s *Stream) Snapshot(ctx context.Context, options SnapshotOptions) ([]SnapshotImage, error) {
	if len(options.Boxes) > MaxSnapshotBoxes {
		return nil, nativeErrorf(
			"snapshot",
			StatusInvalidArgument,
			"too many snapshot boxes: %d > %d",
			len(options.Boxes),
			MaxSnapshotBoxes,
		)
	}

	// lease 同时校验 ctx 与关闭态，因此不需要在入参校验阶段重复 ctx.Err()。
	ref, err := s.lease(ctx)
	if err != nil {
		return nil, err
	}

	// 构造请求。使用 C.malloc 分配的数组，而不是 Go 切片：
	// C 侧会在调用期间读它，用 Go 内存虽然合法（不含指针）但需要额外 Pin，
	// 而这里的分配量极小（最多 32 个 float32），malloc 更直接且无需担心移动。
	var req C.Zhulong_snapshot_request
	if len(options.Boxes) > 0 {
		size := C.size_t(len(options.Boxes) * 4 * int(unsafe.Sizeof(C.float(0))))
		raw := C.malloc(size)
		if raw == nil {
			return nil, nativeErrorf(
				"snapshot",
				StatusOutOfMemory,
				"failed to allocate %d bytes for box array",
				uint64(size),
			)
		}
		defer C.free(raw)

		boxes := unsafe.Slice((*C.float)(raw), len(options.Boxes)*4)
		for i, box := range options.Boxes {
			for c, coordinate := range box {
				boxes[i*4+c] = C.float(coordinate)
			}
		}
		req.box_count = C.int32_t(len(options.Boxes))
		req.boxes = (*C.float)(raw)
	}
	req.quality = C.int32_t(clampQuality(options.Quality))
	req.target_pts = C.int64_t(options.PTS)
	req.target_capture_time_ms = C.int64_t(options.CaptureTimeMs)

	return s.engine.snapshot(ref.generation, ref.id, &req)
}

// clampQuality 把调用方给的质量收敛进 [1,100]，0 视为默认值。
func clampQuality(quality int) int {
	if quality == 0 {
		return DefaultSnapshotQuality
	}
	return min(max(quality, 1), 100)
}

// snapshot 执行一次原生抓拍调用，并把结果深拷贝到 Go 堆。
//
// ⚠️ 内存所有权：结果句柄由 C 侧分配，必须由 Zhulong_snapshot_destroy 释放。
// 每张图的 JPEG 字节在 destroy 之前用 C.GoBytes 深拷贝出来，绝不把原生指针
// 交给 Go 长期持有。
func (e *Engine) snapshot(
	gen uint64,
	streamID C.Zhulong_stream_id,
	req *C.Zhulong_snapshot_request,
) ([]SnapshotImage, error) {
	lease, release, err := e.borrowHandle(handleRequirement{
		requireRunning:    true,
		requireGeneration: &gen,
		deniedError:       ErrNotRunning,
	})
	if err != nil {
		return nil, err
	}
	defer release()

	var result C.Zhulong_snapshot_h
	st := C.Zhulong_stream_snapshot(
		lease.handle,
		streamID,
		req,
		&result,
	)
	if st != C.Zhulong_OK {
		// 把「构建不支持抓拍」与「本次抓拍失败」区分开：前者重试无意义。
		if StatusCode(st) == StatusUnsupported {
			return nil, ErrSnapshotUnavailable
		}
		return nil, mapNativeStatus("snapshot", int32(st))
	}
	if result == nil {
		return nil, nativeErrorf("snapshot", StatusInternal, "native snapshot returned a nil handle")
	}
	defer C.Zhulong_snapshot_destroy(result)

	source := SnapshotSource{
		PTS:           int64(C.Zhulong_snapshot_source_pts(result)),
		CaptureTimeMs: int64(C.Zhulong_snapshot_source_capture_time_ms(result)),
		Exact:         C.Zhulong_snapshot_source_exact(result) != 0,
	}

	count := int(C.Zhulong_snapshot_count(result))
	if count <= 0 {
		return nil, nativeErrorf("snapshot", StatusInternal, "native snapshot returned no images")
	}

	images := make([]SnapshotImage, 0, count)
	for i := range count {
		view := C.Zhulong_snapshot_at(result, C.int32_t(i))
		// 索引区间由 count 保证；取不到或空图说明原生侧违反了契约，跳过而不是崩。
		invalidView := view == nil || view.data == nil || view.size == 0
		if invalidView {
			continue
		}
		images = append(images, SnapshotImage{
			BoxIndex: int(view.box_index),
			Width:    int(view.width),
			Height:   int(view.height),
			JPEG:     C.GoBytes(unsafe.Pointer(view.data), C.int(view.size)),
			Source:   source,
		})
	}
	if len(images) == 0 {
		return nil, nativeErrorf("snapshot", StatusInternal, "native snapshot returned only empty images")
	}
	return images, nil
}
