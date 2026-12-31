package record

// Inference result ingestion and record/alarm/capture planning.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/contracts/aitypes"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// ProcessInferenceResult consumes an inference result from StreamHub, applies
// tracking cooldowns, resolves enrolled face gallery images, and persists records.
//
// 返回的 error 只表示**持久化失败**（记录必须落库，抓拍图是增强项）；调用方
// StreamHub 会连同 camera_id 记录一条 Warn。抓拍落盘失败不会上抛 —— 它是后台
// worker 的事，与本函数能否消费这条结果无关。
func (s *Service) ProcessInferenceResult(ctx context.Context, res aitypes.InferenceResult) error {
	if res.CameraID == "" {
		return nil
	}

	capturedAt := res.Timestamp.UTC()
	if res.Timestamp.IsZero() {
		capturedAt = time.Now().UTC()
	}

	// 解析算法身份快照（幂等、带短 TTL 缓存）。一次结果的所有记录共用同一个
	// 算法 ID，因此只查一次库。
	f := ingestFrame{
		res:        res,
		algo:       s.resolveAlgorithm(ctx, res.AlgorithmID),
		capturedAt: capturedAt,
	}

	switch res.TaskType {
	case aitypes.TaskTypePersonStructure, aitypes.TaskTypeSceneStructure:
		return s.processPersonStructure(ctx, f)
	case aitypes.TaskTypeVehicleStructure:
		return s.processVehicleStructure(ctx, f)
	case aitypes.TaskTypeDetection:
		return s.processDetection(ctx, f)
	case aitypes.TaskTypeClassification:
		return s.processClassification(ctx, f)
	default:
		return nil
	}
}

// resolveAlgorithm 返回该结果对应的算法身份快照。
//
// 找不到（算法已卸载 / 载荷未带 ID / 查询失败）时返回零值快照，调用方会写入
// 空名称与 NULL 外键 —— 记录本身必须落库，来源标注的完整性是次级信息。
func (s *Service) resolveAlgorithm(ctx context.Context, algorithmID string) AlgorithmSnapshot {
	if algorithmID == "" || s.algorithms == nil {
		return AlgorithmSnapshot{}
	}
	return s.algorithms.resolveAlgorithmSnapshots(ctx, []string{algorithmID})[algorithmID]
}

// resolveIdentities maps target bounding boxes to stable host-exclusive tracking identities.
func (s *Service) resolveIdentities(b bucketKey, obs []observation, at time.Time) []int64 {
	if s.tracker == nil {
		return make([]int64, len(obs))
	}
	return s.tracker.resolveFrame(
		b,
		obs,
		at,
		2*s.cooldown.Window(),
	)
}

// =========================================================================
// person_structure / scene_structure
// =========================================================================

// personStructurePlan 是推理结果展平后的中间形态。
//
// 「展平」指把挂在人体上的人脸提到同一层：下游只面对两种对象 —— 带身份的人体
// 和孤立人脸，不必在每处都处理两种载荷形态。
type personStructurePlan struct {
	persons []aitypes.PersonItem
	// faces 是全量人脸（含挂在人体上的）；isolated 只有 PersonIndex == -1 的孤立人脸。
	faces    []aitypes.FaceStructureItem
	isolated []aitypes.FaceStructureItem
}

// planPersonStructure 防御性展平载荷。
//
// 兼容两种输入：已经归一化的（res.Faces 非空）与直接构造结构体的（人脸只挂在
// Persons 下）。近景人体降级为孤立人脸，其余人体保留并接管其 Faces。
func planPersonStructure(res aitypes.InferenceResult) personStructurePlan {
	faces := make([]aitypes.FaceStructureItem, 0, len(res.Faces))
	faces = append(faces, res.Faces...)

	if len(res.Faces) > 0 || len(res.Persons) == 0 {
		return personStructurePlan{persons: res.Persons, faces: faces, isolated: isolatedFaces(faces)}
	}

	persons := make([]aitypes.PersonItem, 0, len(res.Persons))
	for _, p := range res.Persons {
		if p.IsFaceCloseup() {
			if len(p.Faces) == 0 {
				continue
			}
			faces = append(faces, aitypes.ToFaceStructureItem(p.Faces[0], -1))
			continue
		}

		personIdx := int32(len(persons))
		for _, f := range p.Faces {
			faces = append(faces, aitypes.ToFaceStructureItem(f, personIdx))
		}
		p.Faces = nil
		persons = append(persons, p)
	}

	return personStructurePlan{persons: persons, faces: faces, isolated: isolatedFaces(faces)}
}

func isolatedFaces(faces []aitypes.FaceStructureItem) []aitypes.FaceStructureItem {
	isolated := make([]aitypes.FaceStructureItem, 0, len(faces))
	for _, f := range faces {
		if f.PersonIndex == -1 {
			isolated = append(isolated, f)
		}
	}
	return isolated
}

func personObservations(persons []aitypes.PersonItem) []observation {
	obs := make([]observation, len(persons))
	for i, p := range persons {
		obs[i] = observation{box: p.BodyBox, score: p.BodyScore}
	}
	return obs
}

func faceObservations(faces []aitypes.FaceStructureItem) []observation {
	obs := make([]observation, len(faces))
	for i, f := range faces {
		obs[i] = observation{box: f.Box, score: f.Quality}
	}
	return obs
}

// trackIDAt 越界时返回 0：关联器与载荷偶发不同步时退化，而不是 panic。
func trackIDAt(ids []int64, i int) int64 {
	if i < 0 || i >= len(ids) {
		return 0
	}
	return ids[i]
}

func (s *Service) processPersonStructure(ctx context.Context, f ingestFrame) error {
	plan := planPersonStructure(f.res)

	personIDs := s.resolveIdentities(
		bucketKey{
			camera:    f.res.CameraID,
			algorithm: f.res.AlgorithmID,
			kind:      "person",
		},
		personObservations(plan.persons),
		f.capturedAt,
	)
	for _, p := range plan.persons {
		s.debugIgnoredTrackID(f.res.CameraID, p.TrackID)
	}

	faceIDs := s.resolveIdentities(
		bucketKey{
			camera:    f.res.CameraID,
			algorithm: f.res.AlgorithmID,
			kind:      "face",
		},
		faceObservations(plan.isolated),
		f.capturedAt,
	)

	captures, captureJobs := s.planPersonCaptures(f, plan, personIDs, faceIDs)
	recognitions, recognitionJobs := s.planRecognitions(ctx, f, plan, personIDs, faceIDs)

	var errs []error
	backend := s.storageBackend()
	if len(recognitions) > 0 {
		for _, rec := range recognitions {
			rec.StorageBackend = backend
		}
		if err := s.store.CreateRecognitionBatch(ctx, recognitions); err != nil {
			errs = append(errs, fmt.Errorf("insert recognitions: %w", err))
		} else {
			dispatchCreated(s, ctx, recognitions, recognitionJobs, eventFromRecognition)
			// 录像在分发之后同步触发：不推迟抓拍入队（Native 抓拍历史只有 4 帧）与事件推送。
			s.triggerRecognitionClips(ctx, f, recognitions)
		}
	}
	// 人体/人脸抓拍只落库，不对外发事件（识别事件已是同一帧的下游表示）。
	if len(captures) > 0 {
		for _, capRow := range captures {
			capRow.StorageBackend = backend
		}
		if err := s.store.CreateCaptureBatch(ctx, captures); err != nil {
			errs = append(errs, fmt.Errorf("insert captures: %w", err))
		} else {
			s.enqueueSnapshots(ctx, captureJobs)
		}
	}

	return errors.Join(errs...)
}

// planPersonCaptures 决策本轮要落库的人体抓拍与孤立人脸抓拍。
func (s *Service) planPersonCaptures(
	f ingestFrame,
	plan personStructurePlan,
	personIDs []int64,
	faceIDs []int64,
) ([]*Capture, []snapshotJob) {
	captures := make([]*Capture, 0, len(plan.persons)+len(plan.isolated))
	jobs := make([]snapshotJob, 0, cap(captures))

	for i, p := range plan.persons {
		trackID := trackIDAt(personIDs, i)
		if !s.cooldown.Allow(personCaptureCooldownKey(f.res.CameraID, trackID, p.BodyBox), f.capturedAt) {
			continue
		}
		capture, job := buildCaptureRecordAndJob(f, captureSpec{
			targetType: "person",
			trackID:    trackID,
			score:      p.BodyScore,
			box:        p.BodyBox,
			attrsJSON:  marshalMapOrDefault(p.Attributes),
		})
		captures = append(captures, capture)
		jobs = append(jobs, job)
	}

	for i, face := range plan.isolated {
		trackID := trackIDAt(faceIDs, i)
		if !s.cooldown.Allow(faceCaptureCooldownKey(f.res.CameraID, trackID, face.Box), f.capturedAt) {
			continue
		}
		capture, job := buildCaptureRecordAndJob(f, captureSpec{
			targetType: "face",
			trackID:    trackID,
			score:      face.Quality,
			box:        face.Box,
			landmarks:  face.Landmarks,
			// 人脸抓拍的属性来自**这张脸自己**（性别 / 年龄段）。过去这里写死 "{}"，
			// 因为算法侧只有人体属性一条通道；人脸属性接上后继续写 "{}" 会让抓拍记录
			// 与识别记录不一致（同一次检出，一个带属性一个不带）。
			attrsJSON: marshalMapOrDefault(face.Attributes),
		})
		captures = append(captures, capture)
		jobs = append(jobs, job)
	}

	return captures, jobs
}

// recognitionDraft 是一条通过冷却判定的待落库识别。
//
// 冷却先于底库解析：默认窗口 3s，而推理结果按帧到达，先解析再判冷却会让每一帧
// 都付一次 person_faces JOIN —— 绝大多数帧的记录随后都会被丢弃。
type recognitionDraft struct {
	face        aitypes.FaceStructureItem
	trackID     int64
	bodyBox     [4]float64
	personAttrs map[string]any
	// faceAttrs 是这张脸自身的属性（性别 / 年龄段），与 personAttrs 是两条独立通道：
	// 人脸属性优先挂到自己身上，只有孤立脸（无关联人体）时才需要两者择一。
	faceAttrs map[string]any
}

// planRecognitions 决策本轮要落库的识别记录。
//
// 两级抑制：宿主身份键（trk）与已登记人员键（person）必须同时通过才落一条，
// 否则同一张脸在「换人/换框」时会被当成两个目标重复上报。
func (s *Service) planRecognitions(
	ctx context.Context,
	f ingestFrame,
	plan personStructurePlan,
	personIDs []int64,
	faceIDs []int64,
) ([]*Recognition, []snapshotJob) {
	drafts := s.filterRecognitions(f, plan, personIDs, faceIDs)

	// 只为通过冷却的记录回查底库：被抑制的帧不产生记录，也不需要身份归属。
	gallery := s.resolveGalleryFaces(ctx, draftFaceIDs(drafts))

	recognitions := make([]*Recognition, 0, len(drafts))
	jobs := make([]snapshotJob, 0, len(drafts))
	for _, d := range drafts {
		rec, job := buildRecognitionRecordAndJob(
			f,
			d.face,
			d.bodyBox,
			mergeAttributeChannels(d.personAttrs, d.faceAttrs),
			d.trackID,
			gallery[d.face.MatchedFaceID],
		)
		recognitions = append(recognitions, rec)
		jobs = append(jobs, job)
	}

	return recognitions, jobs
}

// filterRecognitions 用两级抑制键筛出本帧要落库的识别。判定是原子的（AllowAll），
// 半通过（trk 命中、person 未命中）不会留下任何时间戳。
func (s *Service) filterRecognitions(
	f ingestFrame,
	plan personStructurePlan,
	personIDs []int64,
	faceIDs []int64,
) []recognitionDraft {
	drafts := make([]recognitionDraft, 0, len(plan.faces))

	isolatedIdx := 0
	for _, face := range plan.faces {
		var trackID int64
		var bodyBox [4]float64
		var personAttrs map[string]any

		if face.PersonIndex >= 0 && int(face.PersonIndex) < len(plan.persons) {
			pIdx := int(face.PersonIndex)
			trackID = trackIDAt(personIDs, pIdx)
			bodyBox = plan.persons[pIdx].BodyBox
			personAttrs = plan.persons[pIdx].Attributes
		} else {
			trackID = trackIDAt(faceIDs, isolatedIdx)
			isolatedIdx++
		}

		keyFace := aitypes.FaceSubItem{
			Box:           face.Box,
			Matched:       face.Matched,
			PersonID:      face.PersonID,
			MatchedFaceID: face.MatchedFaceID,
			Similarity:    face.Similarity,
		}
		checkKeys, stampOnlyKeys := recognitionCooldownPlan(f.res.CameraID, trackID, keyFace)
		if !s.cooldown.AllowAllAndStamp(checkKeys, stampOnlyKeys, f.capturedAt) {
			continue
		}

		drafts = append(drafts, recognitionDraft{
			face:        face,
			trackID:     trackID,
			bodyBox:     bodyBox,
			personAttrs: personAttrs,
			faceAttrs:   face.Attributes,
		})
	}

	return drafts
}

// draftFaceIDs 收集需要通过底库回查的人脸 ID。
func draftFaceIDs(drafts []recognitionDraft) []string {
	ids := make([]string, 0, len(drafts))
	for _, d := range drafts {
		if d.face.MatchedFaceID != "" {
			ids = append(ids, d.face.MatchedFaceID)
		}
	}
	return ids
}

// =========================================================================
// vehicle_structure
// =========================================================================

func (s *Service) processVehicleStructure(ctx context.Context, f ingestFrame) error {
	observations := make([]observation, len(f.res.Vehicles))
	for i, v := range f.res.Vehicles {
		observations[i] = observation{box: v.VehicleBox, score: v.VehicleScore}
		s.debugIgnoredTrackID(f.res.CameraID, v.TrackID)
	}

	identities := s.resolveIdentities(
		bucketKey{camera: f.res.CameraID, algorithm: f.res.AlgorithmID, kind: "vehicle"},
		observations,
		f.capturedAt,
	)

	captures, jobs := s.planVehicleCaptures(f, identities)
	if len(captures) == 0 {
		return nil
	}
	backend := s.storageBackend()
	for _, capRow := range captures {
		capRow.StorageBackend = backend
	}
	if err := s.store.CreateCaptureBatch(ctx, captures); err != nil {
		return fmt.Errorf("insert vehicle captures: %w", err)
	}
	dispatchCreated(s, ctx, captures, jobs, eventFromVehicleCapture)

	return nil
}

// planVehicleCaptures 决策本轮要落库的车辆抓拍。
func (s *Service) planVehicleCaptures(f ingestFrame, identities []int64) ([]*Capture, []snapshotJob) {
	captures := make([]*Capture, 0, len(f.res.Vehicles))
	jobs := make([]snapshotJob, 0, cap(captures))

	for i, v := range f.res.Vehicles {
		trackID := trackIDAt(identities, i)
		plateNo := firstPlateNumber(v)

		keys := vehicleCaptureCooldownKeys(
			f.res.CameraID,
			trackID,
			plateNo,
			v.VehicleBox,
		)
		if !s.cooldown.AllowAll(keys, f.capturedAt) {
			continue
		}

		capture, job := buildCaptureRecordAndJob(f, captureSpec{
			targetType: "vehicle",
			trackID:    trackID,
			score:      v.VehicleScore,
			box:        v.VehicleBox,
			attrsJSON:  vehicleAttributesJSON(v, plateNo),
		})
		captures = append(captures, capture)
		jobs = append(jobs, job)
	}

	return captures, jobs
}

// =========================================================================
// detection / classification
// =========================================================================

func (s *Service) processDetection(ctx context.Context, f ingestFrame) error {
	alarms, alarmJobs := s.planDetectionAlarms(f)
	captures, captureJobs := s.planDetectionCaptures(f)

	var errs []error
	backend := s.storageBackend()
	if len(alarms) > 0 {
		for _, alarm := range alarms {
			alarm.StorageBackend = backend
		}
		if err := s.store.CreateAlarmBatch(ctx, alarms); err != nil {
			errs = append(errs, fmt.Errorf("insert alarms: %w", err))
		} else {
			dispatchCreated(s, ctx, alarms, alarmJobs, eventFromAlarm)
			s.triggerAlarmClips(ctx, f, alarms)
		}
	}
	if len(captures) > 0 {
		for _, capRow := range captures {
			capRow.StorageBackend = backend
		}
		if err := s.store.CreateCaptureBatch(ctx, captures); err != nil {
			errs = append(errs, fmt.Errorf("insert captures: %w", err))
		} else {
			s.enqueueSnapshots(ctx, captureJobs)
		}
	}

	return errors.Join(errs...)
}

// planDetectionAlarms 决策本轮要落库的告警行。
func (s *Service) planDetectionAlarms(f ingestFrame) ([]*Alarm, []snapshotJob) {
	alarms := make([]*Alarm, 0, len(f.res.Detections))
	jobs := make([]snapshotJob, 0, cap(alarms))

	for _, d := range f.res.Detections {
		lowered := strings.ToLower(d.Label)
		if !isNormalizedAlarmLabel(lowered) {
			continue
		}
		if !s.cooldown.Allow(alarmCooldownKey(f.res.CameraID, d.Label), f.capturedAt) {
			continue
		}
		// 场景级告警（烟火）没有目标裁剪框，只出全幅图。
		var cropBox *[4]float64
		if !isNormalizedSceneWideAlarm(lowered) {
			box := d.Box
			cropBox = &box
		}
		alarm, job := buildAlarmRecordAndJob(f, alarmSpec{
			label:     d.Label,
			score:     d.Score,
			boxJSON:   marshalBox(d.Box),
			attrsJSON: marshalMapOrDefault(d.Attributes),
			cropBox:   cropBox,
		})
		alarms = append(alarms, alarm)
		jobs = append(jobs, job)
	}

	return alarms, jobs
}

// planDetectionCaptures 决策本轮要落库的普通目标抓拍。
//
// 按 label 分组是为了让同一标签的目标共享一个身份命名空间：跨标签的身份没有
// 可比性，混在一个 bucket 里会互相抢占匹配。
func (s *Service) planDetectionCaptures(f ingestFrame) ([]*Capture, []snapshotJob) {
	groups := make(map[string][]aitypes.DetectionItem, len(f.res.Detections))
	for _, d := range f.res.Detections {
		if !isAlarmLabel(d.Label) {
			groups[d.Label] = append(groups[d.Label], d)
		}
	}

	captures := make([]*Capture, 0, len(f.res.Detections))
	jobs := make([]snapshotJob, 0, len(f.res.Detections))
	for label, items := range groups {
		observations := make([]observation, len(items))
		for i, it := range items {
			observations[i] = observation{box: it.Box, score: it.Score}
		}

		identities := s.resolveIdentities(
			bucketKey{
				camera:    f.res.CameraID,
				algorithm: f.res.AlgorithmID,
				kind:      "detection:" + label,
			},
			observations,
			f.capturedAt,
		)

		for i, it := range items {
			trackID := trackIDAt(identities, i)
			if !s.cooldown.Allow(detectionCaptureCooldownKey(f.res.CameraID, label, trackID), f.capturedAt) {
				continue
			}
			capture, job := buildCaptureRecordAndJob(f, captureSpec{
				targetType: it.Label,
				trackID:    trackID,
				score:      it.Score,
				box:        it.Box,
				attrsJSON:  marshalMapOrDefault(it.Attributes),
			})
			captures = append(captures, capture)
			jobs = append(jobs, job)
		}
	}

	return captures, jobs
}

func (s *Service) processClassification(ctx context.Context, f ingestFrame) error {
	alarms := make([]*Alarm, 0, len(f.res.Classifications))
	jobs := make([]snapshotJob, 0, cap(alarms))

	for _, c := range f.res.Classifications {
		if !isAlarmLabel(c.Label) {
			continue
		}
		if !s.cooldown.Allow(alarmCooldownKey(f.res.CameraID, c.Label), f.capturedAt) {
			continue
		}
		// 分类结果没有检测框，只能出全幅图；BoxJSON 保持与列默认值一致的 "[]"。
		alarm, job := buildAlarmRecordAndJob(f, alarmSpec{
			label:     c.Label,
			score:     c.Score,
			boxJSON:   "[]",
			attrsJSON: "{}",
		})
		alarms = append(alarms, alarm)
		jobs = append(jobs, job)
	}

	if len(alarms) == 0 {
		return nil
	}
	backend := s.storageBackend()
	for _, alarm := range alarms {
		alarm.StorageBackend = backend
	}
	if err := s.store.CreateAlarmBatch(ctx, alarms); err != nil {
		return fmt.Errorf("insert classification alarms: %w", err)
	}
	dispatchCreated(s, ctx, alarms, jobs, eventFromAlarm)
	s.triggerAlarmClips(ctx, f, alarms)

	return nil
}

func (s *Service) storageBackend() string {
	if sink := s.snapshotSink(); sink != nil {
		return sink.Backend()
	}
	return filestore.BackendLocal
}
