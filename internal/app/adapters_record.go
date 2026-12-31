package app

// Record, snapshot, retention, and event-clip adapters.

import (
	"context"
	"errors"
	"fmt"

	"github.com/nikonikowuw/Zhulong/internal/algo/catalog"
	"github.com/nikonikowuw/Zhulong/internal/engine"
	"github.com/nikonikowuw/Zhulong/internal/modules/camera"
	"github.com/nikonikowuw/Zhulong/internal/modules/eventclip"
	"github.com/nikonikowuw/Zhulong/internal/modules/mediafile"
	"github.com/nikonikowuw/Zhulong/internal/modules/person"
	"github.com/nikonikowuw/Zhulong/internal/modules/record"
	"github.com/nikonikowuw/Zhulong/internal/modules/spatial"
	"github.com/nikonikowuw/Zhulong/internal/modules/storage"
	"github.com/nikonikowuw/Zhulong/internal/modules/task"
	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
)

type recordSnapshotFileChecker struct {
	media *mediafile.Service
}

func (c recordSnapshotFileChecker) SnapshotFileExists(
	ctx context.Context,
	relativePath string,
) (bool, error) {
	if c.media == nil {
		return false, errors.New("media file service is unavailable")
	}
	_, err := c.media.GetEntry(ctx, relativePath)
	if err == nil {
		return true, nil
	}
	var domainErr *apperr.Error
	if errors.As(err, &domainErr) && domainErr.Kind == apperr.KindNotFound {
		return false, nil
	}
	return false, err
}

func (c recordSnapshotFileChecker) ClipFileExists(
	ctx context.Context,
	relativePath string,
) (bool, error) {
	return c.SnapshotFileExists(ctx, relativePath)
}

// recordRetentionDaysProvider 把 storage 域持有的抓拍保留天数暴露给 record 域。
//
// 存在的理由：record 只认得「证据图还能活几天」这一个整数，不应该依赖
// storage.StorageConfig 或 storage.Service 的任何其他能力（保留天数每次现取，
// 跟着 UpdateConfig 热生效，不得缓存）。
// 未配置（nil service / 配置读不到）时返回 0，即「不启用清理」：
// 宁可不删，也不能拿猜的天数去删证据。
type recordRetentionDaysProvider struct {
	storage *storage.Service
}

func (p recordRetentionDaysProvider) SnapshotRetentionDays(ctx context.Context) (int, error) {
	if p.storage == nil {
		return 0, nil
	}
	cfg, err := p.storage.GetConfig(ctx)
	if err != nil {
		return 0, err
	}
	if cfg == nil {
		return 0, nil
	}
	return cfg.SnapshotsRetentionDays, nil
}

// --- Event Clip Adapters ---

func clipCodecString(codec engine.Codec) string {
	switch codec {
	case engine.CodecH264:
		return "h264"
	case engine.CodecH265:
		// 前端与 FFmpeg MIME 探测统一使用 "hevc"
		return "hevc"
	default:
		return ""
	}
}

func clipStatusFromEngine(status engine.ClipStatus) eventclip.ClipStatus {
	switch status {
	case engine.ClipStatusCompleted:
		return eventclip.ClipStatusCompleted
	case engine.ClipStatusTruncated:
		return eventclip.ClipStatusTruncated
	case engine.ClipStatusFailed:
		return eventclip.ClipStatusFailed
	default:
		return eventclip.ClipStatusFailed
	}
}

type recordingClipHubAdapter struct {
	hub    *camera.StreamHub
	engine *engine.Engine
}

func (a *recordingClipHubAdapter) TriggerClip(
	ctx context.Context,
	cameraID string,
	req eventclip.ClipTriggerRequest,
) (eventclip.ClipTriggerResult, error) {
	res, err := a.hub.TriggerClip(ctx, cameraID, engine.ClipTriggerRequest{
		EventPTSUS: req.EventPTSUS,
		PostMs:     req.PostMs,
		MaxMs:      req.MaxMs,
		Path:       req.Path,
	})
	if err != nil {
		return eventclip.ClipTriggerResult{}, err
	}
	return eventclip.ClipTriggerResult{
		Seq:        res.Seq,
		Created:    res.Created,
		Codec:      clipCodecString(res.Codec),
		OffsetMs:   res.OffsetMs,
		StartPTSUS: res.StartPTSUS,
	}, nil
}

func (a *recordingClipHubAdapter) PollClipEvents(ctx context.Context, max int) ([]eventclip.ClipEvent, error) {
	events, err := a.engine.PollClipEvents(ctx, max)
	if err != nil {
		return nil, err
	}
	out := make([]eventclip.ClipEvent, len(events))
	for i, ev := range events {
		out[i] = eventclip.ClipEvent{
			Seq:        ev.Seq,
			Status:     clipStatusFromEngine(ev.Status),
			Codec:      clipCodecString(ev.Codec),
			DurationMs: ev.DurationMs,
			SizeBytes:  ev.SizeBytes,
			FirstPTSUS: ev.FirstPTSUS,
			LastPTSUS:  ev.LastPTSUS,
		}
	}
	return out, nil
}

type recordingRetentionDaysProvider struct {
	storage *storage.Service
}

func (p recordingRetentionDaysProvider) RecordingRetentionDays(ctx context.Context) (int, error) {
	if p.storage == nil {
		return 0, nil
	}
	cfg, err := p.storage.GetConfig(ctx)
	if err != nil {
		return 0, err
	}
	if cfg == nil {
		return 0, nil
	}
	return cfg.RecordingsRetentionDays, nil
}

type recordClipTriggerAdapter struct {
	svc *eventclip.Service
}

func (a *recordClipTriggerAdapter) TriggerClip(
	ctx context.Context,
	req record.ClipTriggerRequest,
) (string, int64, error) {
	var kind eventclip.EventKind
	switch req.Kind {
	case record.ClipEventAlarm:
		kind = eventclip.EventKindAlarm
	case record.ClipEventRecognition:
		kind = eventclip.EventKindRecognition
	default:
		return "", 0, eventclip.ErrInvalidTrigger
	}
	return a.svc.Trigger(ctx, eventclip.TriggerRequest{
		CameraID:    req.CameraID,
		AlgorithmID: req.AlgorithmID,
		EventKind:   kind,
		EventID:     req.EventID,
		PTSUS:       req.PTSUS,
		CapturedAt:  req.CapturedAt,
		Policy: eventclip.ClipPolicy{
			PostSeconds: req.PostSeconds,
		},
	})
}

type recordClipPolicyAdapter struct {
	cache *task.ClipPolicyCache
}

func (a *recordClipPolicyAdapter) ClipPolicyFor(cameraID, algorithmID string) (record.ClipPolicy, bool) {
	cfg, ok := a.cache.PolicyFor(cameraID, algorithmID)
	if !ok {
		return record.ClipPolicy{}, false
	}
	return record.ClipPolicy{
		PostSeconds:       cfg.PostSeconds,
		RecognitionFilter: cfg.RecognitionFilter,
	}, true
}

type recordClipMetaAdapter struct {
	store *eventclip.Store
}

func (a recordClipMetaAdapter) ClipsByIDs(ctx context.Context, ids []string) (map[string]record.ClipMeta, error) {
	if a.store == nil {
		return map[string]record.ClipMeta{}, nil
	}
	rows, err := a.store.ClipsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make(map[string]record.ClipMeta, len(rows))
	for id, row := range rows {
		out[id] = record.ClipMeta{
			ID:         row.ID,
			Path:       row.Path,
			Codec:      row.Codec,
			Status:     string(row.Status),
			Partial:    row.Partial,
			DurationMS: row.DurationMS,
		}
	}
	return out, nil
}

type recordingEventAttacherAdapter struct {
	store *record.Store
}

func (a recordingEventAttacherAdapter) AttachClip(
	ctx context.Context,
	kind eventclip.EventKind,
	eventID, clipID string,
	offsetMs int64,
) error {
	if a.store == nil {
		return eventclip.ErrClipUnavailable
	}
	err := a.store.AttachClip(ctx, string(kind), eventID, clipID, offsetMs)
	if errors.Is(err, record.ErrClipEventNotFound) {
		return fmt.Errorf("%w: %v", eventclip.ErrEventNotFound, err)
	}
	return err
}

type algorithmSnapshotReaderAdapter struct {
	store *algorithm.Store
}

func (a algorithmSnapshotReaderAdapter) FindSnapshotsByIDs(
	ctx context.Context,
	ids []string,
) ([]record.AlgorithmSnapshot, error) {
	rows, err := a.store.FindSnapshotsByIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	out := make([]record.AlgorithmSnapshot, len(rows))
	for i, r := range rows {
		out[i] = record.AlgorithmSnapshot{ID: r.ID, Name: r.Name, Version: r.Version}
	}
	return out, nil
}

type galleryFaceReaderAdapter struct {
	store *person.Store
}

func (a galleryFaceReaderAdapter) ResolveGalleryFaces(
	ctx context.Context,
	faceIDs []string,
) (map[string]record.GalleryFaceRef, error) {
	rows, err := a.store.ResolveGalleryFaces(ctx, faceIDs)
	if err != nil {
		return nil, err
	}
	out := make(map[string]record.GalleryFaceRef, len(rows))
	for id, r := range rows {
		out[id] = record.GalleryFaceRef{
			ImagePath:        r.ImagePath,
			PersonRowID:      r.PersonRowID,
			PersonExternalID: r.PersonExternalID,
			PersonName:       r.PersonName,
		}
	}
	return out, nil
}

type spatialTrajectoryReaderAdapter struct {
	store *record.Store
}

func toSpatialPoints(rows []record.TrajectoryPoint) []spatial.RawDetectionPoint {
	out := make([]spatial.RawDetectionPoint, len(rows))
	for i, r := range rows {
		out[i] = spatial.RawDetectionPoint{
			CapturedAt: r.CapturedAt,
			CameraID:   r.CameraID,
			CropPath:   r.CropPath,
			ImagePath:  r.ImagePath,
			Details:    r.Details,
			Score:      r.Score,
		}
	}
	return out
}

func (a spatialTrajectoryReaderAdapter) QueryVehicleCaptures(
	ctx context.Context,
	f spatial.TrajectoryFilter,
) ([]spatial.RawDetectionPoint, error) {
	rows, err := a.store.QueryVehicleTrajectoryPoints(ctx, f.CameraIDs, f.MatchKey, f.Start, f.End)
	if err != nil {
		return nil, err
	}
	return toSpatialPoints(rows), nil
}

func (a spatialTrajectoryReaderAdapter) QueryPersonRecognitions(
	ctx context.Context,
	f spatial.TrajectoryFilter,
) ([]spatial.RawDetectionPoint, error) {
	rows, err := a.store.QueryPersonTrajectoryPoints(ctx, f.CameraIDs, f.MatchKey, f.Start, f.End)
	if err != nil {
		return nil, err
	}
	return toSpatialPoints(rows), nil
}
