package record

// Alarm/recognition event projection, dispatch, snapshot enqueueing, and gallery lookup.

import (
	"context"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

// =========================================================================
// 事件分发
// =========================================================================

// eventFromAlarm 把告警行投影成对外事件。图片可用性由快照回调补齐。
func eventFromAlarm(alarm *Alarm) AlarmEvent {
	extra := unmarshalMapOrDefault(alarm.ExtraJSON)
	box := unmarshalBox(alarm.BoxJSON)

	return AlarmEvent{
		ID:          alarm.ID,
		EventType:   EventTypeAlarm,
		CameraID:    alarm.CameraID,
		AlgorithmID: derefString(alarm.AlgorithmID),
		CapturedAt:  alarm.CapturedAt,
		ImagePath:   alarm.ImagePath,
		CropPath:    alarm.CropPath,
		Alarm: &AlarmEventData{
			AlarmType: alarm.AlarmType,
			Score:     alarm.Score,
			Box:       box,
			Extra:     extra,
		},
		// 兼容 alertpush 仍在读取的扁平字段。
		AlarmType: alarm.AlarmType,
		Score:     alarm.Score,
		Box:       box,
		Extra:     extra,
	}
}

func eventFromRecognition(rec *Recognition) AlarmEvent {
	return AlarmEvent{
		ID:          rec.ID,
		EventType:   EventTypeFaceRecognition,
		CameraID:    rec.CameraID,
		AlgorithmID: derefString(rec.AlgorithmID),
		CapturedAt:  rec.CapturedAt,
		ImagePath:   rec.ImagePath,
		CropPath:    rec.FaceImagePath,
		Face: &FaceEventData{
			Matched:    rec.Matched,
			PersonName: rec.PersonName,
			// 对外只暴露业务键：内部 persons.id 是代理主键，跨系统无意义。
			PersonID:         rec.PersonExternalID,
			Similarity:       rec.Similarity,
			Box:              unmarshalBox(rec.BoxJSON),
			GalleryImagePath: rec.GalleryImagePath,
			Attributes:       unmarshalMapOrDefault(rec.AttributesJSON),
		},
	}
}

func eventFromVehicleCapture(cap *Capture) AlarmEvent {
	attrs := unmarshalMapOrDefault(cap.AttributesJSON)

	return AlarmEvent{
		ID:          cap.ID,
		EventType:   EventTypePlateRecognition,
		CameraID:    cap.CameraID,
		AlgorithmID: derefString(cap.AlgorithmID),
		CapturedAt:  cap.CapturedAt,
		ImagePath:   cap.ImagePath,
		CropPath:    cap.CropPath,
		Vehicle: &VehicleEventData{
			PlateNumber:  stringFromMap(attrs, "plate_number"),
			PlateColor:   stringFromMap(attrs, "plate_color"),
			VehicleType:  stringFromMap(attrs, "vehicle_type"),
			VehicleColor: stringFromMap(attrs, "vehicle_color"),
			Score:        cap.Score,
			Box:          unmarshalBox(cap.BoxJSON),
			Attributes:   attrs,
		},
	}
}

// dispatchCreated 把已落库的记录投影成事件并交给监听器。
//
// 三种记录类型（alarm / recognition / vehicle capture）共用同一套骨架：
// 建 targetID→job 索引 → 逐条投影 → 关联快照或直接入队。列表器缺失时退回
// 「只入队、不发事件」，与 record 域未接入 alertpush 时的行为一致。
func dispatchCreated[T any](
	s *Service,
	ctx context.Context,
	records []T,
	jobs []snapshotJob,
	toEvent func(T) AlarmEvent,
) {
	listener := s.eventListener()
	if listener == nil {
		s.enqueueSnapshots(ctx, jobs)
		return
	}

	sink := s.snapshotSink()
	jobMap := make(map[string]snapshotJob, len(jobs))
	for _, job := range jobs {
		jobMap[job.targetID] = job
	}

	for _, rec := range records {
		ev := toEvent(rec)
		job, hasJob := jobMap[ev.ID]
		s.dispatchOrEnqueueEvent(
			ctx,
			listener,
			sink,
			pendingEvent{event: ev, job: job, hasJob: hasJob},
		)
	}
}

// pendingEvent 是一条待分发事件及其抓拍任务。
//
// hasJob 为 false 表示该记录没有对应任务（队列里没排上 / 没生成），此时必须
// 立即分发并清空路径，而不是等一个永远不会来的回调。
type pendingEvent struct {
	event  AlarmEvent
	job    snapshotJob
	hasJob bool
}

// dispatchOrEnqueueEvent 决定一条事件是「等图再发」还是「现在就发」。
//
// 只有「抓拍可用 + 有对应任务 + 未超在飞上限」才登记挂起，其余全部降级为
// 立即分发（图片字段清空），保证事件不会因为图慢而消失。
func (s *Service) dispatchOrEnqueueEvent(
	ctx context.Context,
	listener AlarmListener,
	sink *SnapshotStore,
	ev pendingEvent,
) {
	if sink == nil || !sink.Available() || !ev.hasJob {
		if ev.hasJob {
			s.clearJobPath(ctx, ev.job)
		}
		listener.OnAlarm(ctx, withoutEvidence(ev.event))
		return
	}

	s.pendingMu.Lock()
	if !s.accepting || len(s.pendingAlarms) >= maxPendingAlarms {
		s.pendingMu.Unlock()
		if !sink.Enqueue(ev.job) {
			s.clearJobPath(ctx, ev.job)
		}
		listener.OnAlarm(ctx, withoutEvidence(ev.event))
		return
	}
	s.pendingAlarms[ev.event.ID] = &pendingAlarmEntry{alarm: ev.event, createdAt: time.Now()}
	s.pendingMu.Unlock()

	if sink.Enqueue(ev.job) {
		return
	}

	s.pendingMu.Lock()
	delete(s.pendingAlarms, ev.event.ID)
	s.pendingMu.Unlock()

	s.clearJobPath(ctx, ev.job)
	listener.OnAlarm(ctx, withoutEvidence(ev.event))
}

// withoutEvidence 返回「图片未就绪」的事件副本。
// 三条降级路径（无抓拍组件 / 队列拒绝 / 队列满）必须产出完全一致的事件。
func withoutEvidence(ev AlarmEvent) AlarmEvent {
	ev.ImagePath = ""
	ev.CropPath = ""
	ev.ImageReady = false
	ev.CropReady = false
	return ev
}

func stringFromMap(m map[string]any, key string) string {
	if s, ok := m[key].(string); ok {
		return s
	}
	return ""
}

// debugIgnoredTrackID 记录「载荷里的 track_id 被宿主忽略」。
//
// 用 Check 而不是直接 Debug：这条日志在每帧每个目标上触发，即使等级被关闭，
// zap 也会先把字段结构体构造出来，在边缘设备上是白白的分配。
func (s *Service) debugIgnoredTrackID(cameraID string, payloadTrackID int64) {
	if payloadTrackID == 0 {
		return
	}
	ce := s.logger.Check(zapcore.DebugLevel, "payload track_id ignored; host maintains exclusive tracking identities")
	if ce == nil {
		return
	}
	ce.Write(zap.String("camera_id", cameraID), zap.Int64("payload_track_id", payloadTrackID))
}

// enqueueSnapshots 把成功落库记录对应的抓拍任务登记到后台队列。
//
// 写库失败的任务不得落盘，否则会产生没有数据库引用的孤儿图片；
// 若抓拍队列不可用或丢弃任务，则清理已预填的虚假图片路径，避免死链。
func (s *Service) enqueueSnapshots(ctx context.Context, jobs []snapshotJob) {
	sink := s.snapshotSink()
	if sink == nil {
		return
	}
	for _, job := range jobs {
		if !sink.Enqueue(job) {
			s.clearJobPath(ctx, job)
		}
	}
}

// clearJobPath 尽力清空一条记录里预填的快照路径。失败只记 Warn：
// 清理是尽力而为，调用方（mediafile）必须容忍路径指向缺失文件。
func (s *Service) clearJobPath(ctx context.Context, job snapshotJob) {
	if s.store == nil || job.targetTable == "" || job.targetID == "" {
		return
	}
	if err := s.store.ClearRecordSnapshotPaths(ctx, job.targetTable, job.targetID); err != nil {
		s.logger.Warn(
			"failed to clear record snapshot paths",
			zap.String("table", job.targetTable),
			zap.String("id", job.targetID),
			zap.Error(err),
		)
	}
}

// resolveGalleryFaces 把命中的人脸 ID 解析为本地人员身份（内部行 ID + 业务键快照）。
//
// 解析失败只降级不中断：记录本身是已发生事实，归属标注的完整性是次级信息。
func (s *Service) resolveGalleryFaces(ctx context.Context, faceIDs []string) map[string]GalleryFaceRef {
	reader := s.galleryFaceReader()
	if reader == nil || len(faceIDs) == 0 {
		return map[string]GalleryFaceRef{}
	}
	refs, err := reader.ResolveGalleryFaces(ctx, faceIDs)
	if err != nil {
		s.logger.Error("failed to resolve gallery faces", zap.Int("faces", len(faceIDs)), zap.Error(err))
		return map[string]GalleryFaceRef{}
	}
	return refs
}
