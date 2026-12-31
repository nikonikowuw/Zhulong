package app

// Cross-domain adapters.
//
// Every adapter in this file exists to keep two domain packages from importing
// each other: one side owns the data, the other owns the interface it is asked
// to satisfy, and the translation lives in the assembly layer. None of them
// holds state beyond the single collaborator it was built with, which is what
// lets the same value be passed to a constructor in a foreign package.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"

	"github.com/nikonikowuw/Zhulong/internal/alertpush"
	"github.com/nikonikowuw/Zhulong/internal/algo/catalog"
	"github.com/nikonikowuw/Zhulong/internal/algo/faceextract"
	"github.com/nikonikowuw/Zhulong/internal/algo/runner"
	"github.com/nikonikowuw/Zhulong/internal/audit"
	"github.com/nikonikowuw/Zhulong/internal/camera"
	"github.com/nikonikowuw/Zhulong/internal/engine"
	"github.com/nikonikowuw/Zhulong/internal/eventclip"
	"github.com/nikonikowuw/Zhulong/internal/gb28181"
	"github.com/nikonikowuw/Zhulong/internal/host/systeminfo"
	"github.com/nikonikowuw/Zhulong/internal/mediafile"
	"github.com/nikonikowuw/Zhulong/internal/openapi"
	"github.com/nikonikowuw/Zhulong/internal/person"
	"github.com/nikonikowuw/Zhulong/internal/platform/apperr"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
	"github.com/nikonikowuw/Zhulong/internal/record"
	"github.com/nikonikowuw/Zhulong/internal/storage"
	"github.com/nikonikowuw/Zhulong/internal/task"
	"github.com/nikonikowuw/Zhulong/internal/task/schedule"
)

type appBrokerPathResolver struct {
	taskStore *task.Store
	streamHub *camera.StreamHub
	logger    *zap.Logger
}

// log returns the resolver's logger, tolerating the nil logger used by tests that
// only exercise the pure filtering paths.
func (r *appBrokerPathResolver) log() *zap.Logger {
	if r.logger == nil {
		return zap.NewNop()
	}
	return r.logger
}

// TaskConfigsFor 解析某个算法包在每一路流上的任务级配置
// （stream_id → config_json）。
//
// 与 SyncBrokerSubscriptions 的分工：那边决定「订阅哪些流」，
// 这边只回答「每路流的算法配置是什么」。
// 两者都按 enabled + 排程过滤，否则会给一个休眠中的流推配置：
// 那条流的 broker 已经不存在，推送只会换来一条无意义的 NOT_FOUND 告警。
//
// ⚠️ 同一个相机 + 同一个算法在库中只应有一条 enabled 任务
// （子表 UNIQUE(task_id, algorithm_id)，但不同 task 仍可指向同一相机）。
// 真的出现两份时取任务顺序里的第一条并告警：
// 静默挑一个会让「改了配置没生效」变成无解问题。
func (r *appBrokerPathResolver) TaskConfigsFor(
	ctx context.Context,
	algorithmID string,
) (map[uint64]string, error) {
	return r.taskConfigsFor(ctx, algorithmID, false)
}

// TaskRegionsFor resolves the full-frame region snapshot independently of plugin parameters.
func (r *appBrokerPathResolver) TaskRegionsFor(
	ctx context.Context,
	algorithmID string,
) (map[uint64]string, error) {
	return r.taskConfigsFor(ctx, algorithmID, true)
}

func (r *appBrokerPathResolver) taskConfigsFor(
	ctx context.Context,
	algorithmID string,
	regions bool,
) (map[uint64]string, error) {
	if r.taskStore == nil || r.streamHub == nil {
		return nil, nil
	}
	tasks, err := r.taskStore.ListTasksByAlgorithm(ctx, algorithmID)
	if err != nil {
		return nil, fmt.Errorf("list tasks for algorithm %q: %w", algorithmID, err)
	}

	configs := make(map[uint64]string, len(tasks))
	owner := make(map[uint64]string, len(tasks))
	for _, tsk := range tasks {
		if !tsk.Enabled {
			continue
		}
		for _, algo := range tsk.Algorithms {
			if algo.AlgorithmID != algorithmID || !algo.Enabled {
				continue
			}
			sched, err := schedule.Parse(algo.ScheduleJSON)
			if err == nil && sched != nil && !sched.IsActiveAt(time.Now()) {
				continue
			}

			streamID, err := r.streamHub.ResolveAIStreamID(ctx, tsk.CameraID)
			if err != nil {
				return nil, fmt.Errorf("resolve stream id for camera %q: %w", tsk.CameraID, err)
			}

			cfg := algo.ConfigJSON
			if regions {
				cfg = algo.RegionConfigJSON
			}
			if cfg == "" {
				cfg = "{}"
			}
			if prev, ok := configs[streamID]; ok {
				if prev != cfg {
					r.log().Warn(
						"duplicate task config for the same stream and algorithm; keeping the first",
						zap.String("algorithm_id", algorithmID),
						zap.Uint64("stream_id", streamID),
						zap.String("kept_task_id", owner[streamID]),
						zap.String("dropped_task_id", tsk.ID),
					)
				}
				continue
			}
			configs[streamID] = cfg
			owner[streamID] = tsk.ID
		}
	}
	return configs, nil
}

// SyncBrokerSubscriptions 解析某个算法包当前应当订阅的全部
// FrameBroker socket 路径，
// 并把该包的订阅关系同步到它在 DB 中的最新任务集合。
//
// 它同时承担三件事，且三者必须在同一次同步里完成，
// 否则订阅关系会与 DB 中的任务集合漂移：
//  1. 按该包 enabled 的任务解析出每一路相机的 AI 流路径
//     （失败即整体失败）；
//  2. 提交订阅关系：新出现的相机 attach，已不在任务集合里的相机 release；
//  3. 按「该相机上所有 enabled 任务的 max(sample_fps)」下发发布节流率。
//
// ⚠️ 解析失败时不提交任何订阅变更，并回收阶段 1 中新获取且无人订阅的流，
// 避免部分成功导致 RTSP/解码器/FrameBroker 泄漏。
func (r *appBrokerPathResolver) SyncBrokerSubscriptions(
	ctx context.Context,
	algorithmID string,
) ([]string, error) {
	if r.taskStore == nil || r.streamHub == nil {
		return nil, nil
	}
	tasks, err := r.taskStore.ListTasksByAlgorithm(ctx, algorithmID)
	if err != nil {
		return nil, fmt.Errorf("list tasks for algorithm %q: %w", algorithmID, err)
	}

	// 该包要求订阅的相机及其本包内的最大采样率；
	// order 保持 DB 的稳定顺序。
	wanted := make(map[string]struct{}, len(tasks))
	order := make([]string, 0, len(tasks))
	for _, tsk := range tasks {
		if !tsk.Enabled {
			continue
		}
		for _, algo := range tsk.Algorithms {
			if algo.AlgorithmID == algorithmID && algo.Enabled {
				sched, err := schedule.Parse(algo.ScheduleJSON)
				if err == nil && sched != nil && !sched.IsActiveAt(time.Now()) {
					continue
				}
				if _, err := task.ValidateSampleFPS(algo.SampleFPS); err != nil {
					return nil, fmt.Errorf("task %q algo %q: %w", tsk.ID, algo.AlgorithmID, err)
				}
				if _, ok := wanted[tsk.CameraID]; !ok {
					wanted[tsk.CameraID] = struct{}{}
					order = append(order, tsk.CameraID)
				}
			}
		}
	}

	// 阶段 1：并发解析全部路径。任一路失败则整体失败，不触碰订阅关系，
	// 并回收本轮已 acquire 且无任何订阅者的 AI 流。
	//
	// 并发不是「顺手优化」：解析可能为了等 Native 8 秒宽限期结束而阻塞
	// （相机掉线后的重连窗口），串行解析会把 N 台掉线相机的等待时间
	// 叠加成 N×10 秒，而算法包重启路径就在这条链上。
	paths := make([]string, len(order))
	var resolvedMu sync.Mutex
	resolved := make([]string, 0, len(order))
	group, groupCtx := errgroup.WithContext(ctx)
	for i, cameraID := range order {
		group.Go(func() error {
			path, err := r.streamHub.ResolveAIStreamBrokerPath(groupCtx, cameraID)
			if err != nil {
				return fmt.Errorf("resolve broker path for camera %q: %w", cameraID, err)
			}
			paths[i] = path
			resolvedMu.Lock()
			resolved = append(resolved, cameraID)
			resolvedMu.Unlock()
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		for _, cameraID := range resolved {
			r.streamHub.ReleaseUnsubscribedAIStream(cameraID)
		}
		return nil, err
	}

	// 阶段 2：提交订阅关系。
	existing := r.streamHub.AICameraIDs()
	for _, cameraID := range order {
		r.streamHub.AttachAIStreamSubscriber(cameraID, algorithmID)
	}
	for _, cameraID := range existing {
		if _, ok := wanted[cameraID]; !ok {
			// 该相机已不在本包的任务集合中：注销订阅，
			// 最后一个订阅者离开时释放流与 broker。
			r.streamHub.ReleaseAIStreamSubscriber(cameraID, algorithmID)
		}
	}

	// 阶段 3：按全库 enabled 任务的 max(sample_fps) 下发节流率。
	// 一个 broker 只有一个发布率，因此必须跨算法包取 max（design.md §4.1）。
	rateByCamera, err := r.publishRateByCamera(ctx)
	if err != nil {
		return nil, err
	}
	for cameraID, fps := range rateByCamera {
		if err := r.streamHub.SetAIPublishRate(ctx, cameraID, fps); err != nil {
			return nil, fmt.Errorf("set AI publish rate for camera %q: %w", cameraID, err)
		}
	}

	return paths, nil
}

// taskCropListener 把「任务已保存」翻译成媒体层的视图刷新。
//
// 为什么不用 TaskChangeListener：后者驱动算法包重启，
// crop-only 编辑不应重启进程（Service 已按 sameTaskSemantics 过滤）；
// 而这里只关心「窗口变了，AI 流要跟上」。
type taskCropListener struct {
	hub    *camera.StreamHub
	logger *zap.Logger
}

// OnTaskSaved 在任务写库成功后刷新该相机的分析视图。
//
// ⚠️ 保存路径不能等媒体层：给刷新一个很小的上限，超时就放弃
// （日志留痕），下一次 acquire / 下一次保存会重新读取最新配置。
// 宁可慢一拍生效，也不能让保存失败。
func (l taskCropListener) OnTaskSaved(ctx context.Context, _, cameraID string) {
	if l.hub == nil || cameraID == "" {
		return
	}
	refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), taskCropRefreshTimeout)
	defer cancel()
	l.hub.RefreshTaskCrop(refreshCtx, cameraID)
	if l.logger != nil {
		l.logger.Debug("refresh AI view after task save", zap.String("camera_id", cameraID))
	}
}

// taskCropRefreshTimeout 是「保存即生效」的等待上限。
//
// 只需覆盖一次 SQLite 读 + 一次 cgo SetView；150–200ms 在板端也足够。
const taskCropRefreshTimeout = 200 * time.Millisecond

// publishRateByCamera 返回每个相机上所有 enabled 分析任务的最大采样帧率。
func (r *appBrokerPathResolver) publishRateByCamera(
	ctx context.Context,
) (map[string]uint32, error) {
	tasks, err := r.taskStore.ListTasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("list analysis tasks for publish rate: %w", err)
	}
	rates := make(map[string]uint32)
	for _, tsk := range tasks {
		if !tsk.Enabled {
			continue
		}
		for _, algo := range tsk.Algorithms {
			if !algo.Enabled {
				continue
			}
			fps, err := task.ValidateSampleFPS(algo.SampleFPS)
			if err != nil {
				return nil, fmt.Errorf("task %q algo %q: %w", tsk.ID, algo.AlgorithmID, err)
			}
			if fps > rates[tsk.CameraID] {
				rates[tsk.CameraID] = fps
			}
		}
	}
	return rates, nil
}

type personGalleryAdapter struct {
	broadcaster *algorunner.GalleryBroadcaster
}

func (a *personGalleryAdapter) BroadcastUpsert(ctx context.Context, item person.GalleryItem) error {
	if a.broadcaster == nil {
		return nil
	}
	return a.broadcaster.BroadcastUpsert(ctx, algorunner.GalleryUpsertPayload{
		FaceID:     item.FaceID,
		PersonID:   item.PersonID,
		PersonName: item.PersonName,
		ImagePath:  item.ImagePath,
		Features:   item.Features,
	})
}

func (a *personGalleryAdapter) BroadcastDelete(ctx context.Context, faceID, personID string) error {
	if a.broadcaster == nil {
		return nil
	}
	return a.broadcaster.BroadcastDelete(ctx, faceID, personID)
}

// personKeyBackfillerAdapter bridges the person domain's first-time business-key binding
// onto recognitions already captured for that person.
//
// The translation lives here rather than in either domain: person owns the binding, the
// record store owns the recognitions table, and neither may reach into the other.
type personKeyBackfillerAdapter struct {
	store *record.Store
}

func (a *personKeyBackfillerAdapter) BackfillPersonExternalID(
	ctx context.Context,
	personRowID, externalID string,
) (int64, error) {
	if a.store == nil {
		return 0, nil
	}
	return a.store.BackfillPersonExternalID(ctx, personRowID, externalID)
}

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

type supervisorGallerySyncAdapter struct {
	service *person.Service
}

func (a *supervisorGallerySyncAdapter) GetGallerySyncData(
	ctx context.Context,
) ([]algorunner.GallerySyncItem, error) {
	if a.service == nil {
		return nil, nil
	}
	items, err := a.service.GetGallerySyncData(ctx)
	if err != nil {
		return nil, err
	}
	algoItems := make([]algorunner.GallerySyncItem, len(items))
	for i, item := range items {
		algoItems[i] = algorunner.GallerySyncItem{
			FaceID:     item.FaceID,
			PersonID:   item.PersonID,
			PersonName: item.PersonName,
			ImagePath:  item.ImagePath,
			Features:   item.Features,
		}
	}
	return algoItems, nil
}

// faceFeatureExtractorAdapter bridges internal/algo/faceextract to person.FaceFeatureExtractor.
//
// The translation lives here rather than in internal/person so the domain package
// keeps its "no dependency on process/pipe/codec" boundary. The mapping rules:
//
//   - an undecodable upload, or one the size guard rejects → person.ErrUnsupportedImageFormat
//     (the caller's input is unusable; answering 500 would blame the server);
//   - "no face in the photo" → person.ErrNoFaceDetected;
//   - "more than one face in the photo" → person.ErrMultipleFaces (a group shot must
//     be rejected instead of enrolling whichever face scored highest);
//   - anything else (crash, timeout, protocol desync, package missing) → the raw error,
//     which the service reports as a server failure.
//
// It never fabricates a vector: a zero embedding is indistinguishable from a real
// enrollment in storage and would silently never match.
type faceFeatureExtractorAdapter struct {
	client *faceextract.Client
}

func (a *faceFeatureExtractorAdapter) ExtractFaceFeature(
	ctx context.Context,
	imageBytes []byte,
) ([]float32, error) {
	if len(imageBytes) == 0 {
		return nil, fmt.Errorf("%w: empty image", person.ErrUnsupportedImageFormat)
	}

	pixels, width, height, err := faceextract.DecodeToRGB24(imageBytes)
	if err != nil {
		// Decoding happens on the host: the package skeleton links no codec.
		return nil, fmt.Errorf("%w: %v", person.ErrUnsupportedImageFormat, err)
	}

	features, err := a.client.Extract(ctx, faceextract.Frame{
		Width:  uint32(width),
		Height: uint32(height),
		Format: faceextract.FormatRGB24,
		Pixels: pixels,
	})
	if err != nil {
		switch {
		case errors.Is(err, faceextract.ErrNoFaceDetected):
			return nil, fmt.Errorf("%w: %v", person.ErrNoFaceDetected, err)
		case errors.Is(err, faceextract.ErrInvalidArgument):
			return nil, fmt.Errorf("%w: %v", person.ErrUnsupportedImageFormat, err)
		case errors.Is(err, faceextract.ErrAmbiguous):
			return nil, fmt.Errorf("%w: %v", person.ErrMultipleFaces, err)
		}
		return nil, err
	}
	return features, nil
}

// --- Northbound Device Liveness & Health Snapshot Adapter ---

type statusIdentitySource interface {
	DeviceID() string
}

type statusHardwareSource interface {
	GetHardwareStatus(ctx context.Context) (*systeminfo.SystemHardwareResponse, error)
}

type statusStorageSource interface {
	GetStatus(ctx context.Context) (*storage.StorageStatus, error)
	CanWrite() bool
}

type statusCameraSource interface {
	HealthSummary() camera.CameraHealthSummary
}

type statusRunnerSource interface {
	SummaryCounts() (active, failed int)
	GetStatus(id string) string
}

type statusAlgorithmSource interface {
	ListAlgorithms(ctx context.Context) ([]algorithm.Algorithm, error)
}

type statusTaskSource interface {
	CountEnabledTasks(ctx context.Context) (int, error)
}

type statusDecodeSource interface {
	Ready() bool
	GetDecodeStats() (engine.DecodeStats, error)
}

type statusLogSource interface {
	Health() (error, uint64)
}

// statusSnapshotAdapter builds one authoritative, sanitized operational snapshot and
// projects it into both alertpush's snake_case HeartbeatSnapshot and openapi's
// camelCase DeviceStatusResponse without letting either domain import siblings.
type statusSnapshotAdapter struct {
	identity              statusIdentitySource
	hardware              statusHardwareSource
	storage               statusStorageSource
	cameras               statusCameraSource
	runners               statusRunnerSource
	algorithms            statusAlgorithmSource
	tasks                 statusTaskSource
	decode                statusDecodeSource
	logSink               statusLogSource
	decodeBackend         string
	allowSoftwareFallback bool
	publicBaseURL         string
}

type unifiedStatusSnapshot struct {
	deviceID          string
	reportedAt        time.Time
	status            string
	reasons           []string
	arch              string
	uptimeSeconds     uint64
	publicBaseURL     string
	cpuUsagePercent   float64
	memoryUsedPercent float64
	npuSupported      bool
	npuLoadPercent    float64
	maxTemperatureC   float64
	storageStatus     string
	storageWritable   bool
	storageUsedPct    int
	storageFreeMB     int64
	cameras           camera.CameraHealthSummary
	enabledTasks      int
	runnersActive     int
	runnersFailed     int
	decodeBackend     string
	decodeHWAvailable bool
	decodeActive      int
	decodeMax         int
}

func (a *statusSnapshotAdapter) Snapshot(ctx context.Context) alertpush.HeartbeatSnapshot {
	raw := a.collect(ctx)
	return alertpush.HeartbeatSnapshot{
		ReportedAt: raw.reportedAt,
		Status:     raw.status,
		Reasons:    raw.reasons,
		Host: alertpush.HeartbeatHostPayload{
			Arch:          raw.arch,
			UptimeSeconds: raw.uptimeSeconds,
			PublicBaseURL: raw.publicBaseURL,
		},
		Resources: alertpush.HeartbeatResourcesPayload{
			CPUUsagePercent:   raw.cpuUsagePercent,
			MemoryUsedPercent: raw.memoryUsedPercent,
			NPUSupported:      raw.npuSupported,
			NPULoadPercent:    raw.npuLoadPercent,
			MaxTemperatureC:   raw.maxTemperatureC,
		},
		Storage: alertpush.HeartbeatStoragePayload{
			Status:      raw.storageStatus,
			Writable:    raw.storageWritable,
			UsedPercent: raw.storageUsedPct,
			FreeMB:      raw.storageFreeMB,
		},
		Workload: alertpush.HeartbeatWorkloadPayload{
			Cameras: alertpush.HeartbeatCamerasPayload{
				Enabled:  raw.cameras.Enabled,
				Online:   raw.cameras.Online,
				Offline:  raw.cameras.Offline,
				Degraded: raw.cameras.Degraded,
			},
			Tasks: alertpush.HeartbeatTasksPayload{
				Enabled: raw.enabledTasks,
			},
			Runners: alertpush.HeartbeatRunnersPayload{
				Active: raw.runnersActive,
				Failed: raw.runnersFailed,
			},
			Decode: alertpush.HeartbeatDecodePayload{
				Backend:           raw.decodeBackend,
				HardwareAvailable: raw.decodeHWAvailable,
				ActiveSessions:    raw.decodeActive,
				MaxSessions:       raw.decodeMax,
			},
		},
	}
}

func (a *statusSnapshotAdapter) DeviceStatus(
	ctx context.Context,
) (openapi.DeviceStatusResponse, error) {
	raw := a.collect(ctx)
	return openapi.DeviceStatusResponse{
		DeviceID:   raw.deviceID,
		ReportedAt: raw.reportedAt,
		Status:     raw.status,
		Reasons:    raw.reasons,
		Host: openapi.DeviceHostInfo{
			Arch:          raw.arch,
			UptimeSeconds: raw.uptimeSeconds,
			PublicBaseURL: raw.publicBaseURL,
		},
		Resources: openapi.DeviceResourcesInfo{
			CPUUsagePercent:   raw.cpuUsagePercent,
			MemoryUsedPercent: raw.memoryUsedPercent,
			NPUSupported:      raw.npuSupported,
			NPULoadPercent:    raw.npuLoadPercent,
			MaxTemperatureC:   raw.maxTemperatureC,
		},
		Storage: openapi.DeviceStorageInfo{
			Status:      raw.storageStatus,
			Writable:    raw.storageWritable,
			UsedPercent: raw.storageUsedPct,
			FreeMB:      raw.storageFreeMB,
		},
		Workload: openapi.DeviceWorkloadInfo{
			Cameras: openapi.DeviceCamerasSummaryInfo{
				Enabled:  raw.cameras.Enabled,
				Online:   raw.cameras.Online,
				Offline:  raw.cameras.Offline,
				Degraded: raw.cameras.Degraded,
			},
			Tasks: openapi.DeviceTasksSummaryInfo{
				Enabled: raw.enabledTasks,
			},
			Runners: openapi.DeviceRunnersSummaryInfo{
				Active: raw.runnersActive,
				Failed: raw.runnersFailed,
			},
			Decode: openapi.DeviceDecodeSummaryInfo{
				Backend:           raw.decodeBackend,
				HardwareAvailable: raw.decodeHWAvailable,
				ActiveSessions:    raw.decodeActive,
				MaxSessions:       raw.decodeMax,
			},
		},
	}, nil
}

const statusSnapshotCollectTimeout = 200 * time.Millisecond

func (a *statusSnapshotAdapter) collect(ctx context.Context) unifiedStatusSnapshot {
	collectCtx, cancel := context.WithTimeout(ctx, statusSnapshotCollectTimeout)
	defer cancel()

	decodeBackend := strings.ToLower(strings.TrimSpace(a.decodeBackend))
	if decodeBackend == "" {
		decodeBackend = "auto"
	}

	out := unifiedStatusSnapshot{
		reportedAt:      time.Now().UTC(),
		status:          "ready",
		reasons:         []string{},
		arch:            runtime.GOARCH,
		publicBaseURL:   strings.TrimSpace(a.publicBaseURL),
		storageStatus:   string(storage.StatusHealthy),
		storageWritable: true,
		decodeBackend:   decodeBackend,
	}

	if a.identity != nil {
		out.deviceID = strings.TrimSpace(a.identity.DeviceID())
	}

	a.collectHardware(collectCtx, &out)
	storageDegraded := a.collectStorage(collectCtx, &out)

	if a.cameras != nil {
		out.cameras = a.cameras.HealthSummary()
	}
	if a.tasks != nil {
		if cnt, err := a.tasks.CountEnabledTasks(collectCtx); err == nil {
			out.enabledTasks = cnt
		}
	}

	a.collectRunners(collectCtx, &out)
	decodeDegraded := a.collectDecode(decodeBackend, &out)
	logDegraded := a.isLogDegraded()

	// Deterministic reason order:
	// storage_unavailable -> camera_offline -> runner_failed -> decode_degraded -> log_degraded
	if storageDegraded {
		out.reasons = append(out.reasons, "storage_unavailable")
	}
	if out.cameras.Offline > 0 {
		out.reasons = append(out.reasons, "camera_offline")
	}
	if out.runnersFailed > 0 {
		out.reasons = append(out.reasons, "runner_failed")
	}
	if decodeDegraded {
		out.reasons = append(out.reasons, "decode_degraded")
	}
	if logDegraded {
		out.reasons = append(out.reasons, "log_degraded")
	}

	if len(out.reasons) > 0 {
		out.status = "degraded"
	}
	return out
}

func (a *statusSnapshotAdapter) collectHardware(ctx context.Context, out *unifiedStatusSnapshot) {
	if a.hardware == nil {
		return
	}
	hw, err := a.hardware.GetHardwareStatus(ctx)
	if err != nil || hw == nil {
		return
	}

	if arch := strings.TrimSpace(hw.Host.Arch); arch != "" {
		out.arch = arch
	}
	out.uptimeSeconds = hw.Host.UptimeSeconds
	out.cpuUsagePercent = round1Finite(hw.CPU.UsagePercent)
	out.memoryUsedPercent = round1Finite(hw.Memory.UsedPercent)
	out.npuSupported = hw.Heterogeneous.NPU.Supported
	out.npuLoadPercent = round1Finite(hw.Heterogeneous.NPU.LoadPercent)

	hottest := max(hw.CPU.Temperature, hw.Heterogeneous.NPU.Temperature)
	for _, z := range hw.Heterogeneous.Temperatures {
		hottest = max(hottest, z.Temperature)
	}
	out.maxTemperatureC = round1Finite(hottest)
}

func (a *statusSnapshotAdapter) collectStorage(
	ctx context.Context,
	out *unifiedStatusSnapshot,
) bool {
	if a.storage == nil {
		return false
	}

	out.storageWritable = a.storage.CanWrite()
	st, err := a.storage.GetStatus(ctx)
	if err != nil || st == nil {
		out.storageStatus = string(storage.StatusError)
		out.storageWritable = false
		return true
	}

	out.storageStatus = string(st.Status)
	out.storageWritable = st.CanWrite && out.storageWritable
	out.storageUsedPct = st.UsagePercent
	out.storageFreeMB = int64(st.FreeBytes / (1024 * 1024))

	isHaltedStatus := st.Status == storage.StatusEmergencyStopped || st.Status == storage.StatusError
	return !out.storageWritable || isHaltedStatus
}

func (a *statusSnapshotAdapter) collectRunners(ctx context.Context, out *unifiedStatusSnapshot) {
	if a.runners != nil {
		out.runnersActive, out.runnersFailed = a.runners.SummaryCounts()
	}
	if a.algorithms == nil {
		return
	}
	list, err := a.algorithms.ListAlgorithms(ctx)
	if err != nil {
		return
	}
	for _, algo := range list {
		if algo.Status != algorithm.StatusCrashLoop {
			continue
		}
		if a.runners != nil {
			live := a.runners.GetStatus(algo.ID)
			if live == algorunner.StatusCrashed || live == algorunner.StatusCrashLoop {
				continue
			}
		}
		out.runnersFailed++
	}
}

func (a *statusSnapshotAdapter) collectDecode(
	decodeBackend string,
	out *unifiedStatusSnapshot,
) bool {
	if a.decode == nil {
		return false
	}
	if !a.decode.Ready() {
		return true
	}
	stats, err := a.decode.GetDecodeStats()
	if err != nil {
		return true
	}

	out.decodeHWAvailable = stats.HardwareAvailable
	out.decodeActive = stats.ActiveSessions
	out.decodeMax = stats.MaxSessions

	requiresHardware := decodeBackend == "mpp" || decodeBackend == "ascend" || !a.allowSoftwareFallback
	return requiresHardware && !stats.HardwareAvailable
}

func (a *statusSnapshotAdapter) isLogDegraded() bool {
	if a.logSink == nil {
		return false
	}
	sinkErr, dropped := a.logSink.Health()
	return sinkErr != nil || dropped > 0
}

func round1Finite(v float64) float64 {
	isInvalid := math.IsNaN(v) || math.IsInf(v, 0)
	if isInvalid || v < 0 {
		return 0
	}
	return math.Round(v*10) / 10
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

// alertSourceCameraReader and alertSourceAlgorithmReader are the narrow read paths the
// alert source resolver needs; *camera.CameraService and *algorithm.Service satisfy them.
type alertSourceCameraReader interface {
	Get(ctx context.Context, id string) (*camera.CameraResponse, error)
}

type alertSourceAlgorithmReader interface {
	GetAlgorithm(ctx context.Context, id string) (*algorithm.Algorithm, error)
}

const (
	defaultAlertSourceCacheTTL = 15 * time.Second
	maxAlertSourceCacheEntries = 512
)

type cachedCameraSource struct {
	name      string
	expiresAt time.Time
}

type cachedAlgorithmSource struct {
	name      string
	version   string
	expiresAt time.Time
}

// alertSourceResolver implements alertpush.SourceResolver from camera and algorithm data.
// Successful lookups are cached with a short bounded TTL so multi-destination fan-out
// does not repeat identical SQLite queries; errors are never cached and degrade to empty names.
type alertSourceResolver struct {
	cameras    alertSourceCameraReader
	algorithms alertSourceAlgorithmReader
	logger     *zap.Logger

	cacheTTL time.Duration
	now      func() time.Time

	mu          sync.RWMutex
	cameraCache map[string]cachedCameraSource
	algoCache   map[string]cachedAlgorithmSource
}

func newAlertSourceResolver(
	cameras *camera.CameraService,
	algorithms *algorithm.Service,
	logger *zap.Logger,
) *alertSourceResolver {
	if logger == nil {
		logger = zap.NewNop()
	}
	r := &alertSourceResolver{
		logger:      logger.Named("alertpush.source"),
		cacheTTL:    defaultAlertSourceCacheTTL,
		now:         time.Now,
		cameraCache: make(map[string]cachedCameraSource),
		algoCache:   make(map[string]cachedAlgorithmSource),
	}
	// Assign only non-nil concrete pointers so a missing optional dependency stays a
	// true nil interface instead of a typed nil that would panic on call.
	if cameras != nil {
		r.cameras = cameras
	}
	if algorithms != nil {
		r.algorithms = algorithms
	}
	return r
}

func (r *alertSourceResolver) currentTime() time.Time {
	if r.now != nil {
		return r.now()
	}
	return time.Now()
}

func (r *alertSourceResolver) ttl() time.Duration {
	if r.cacheTTL > 0 {
		return r.cacheTTL
	}
	return defaultAlertSourceCacheTTL
}

func (r *alertSourceResolver) ResolveSource(
	ctx context.Context,
	cameraID, algorithmID string,
) alertpush.SourceInfo {
	src := alertpush.SourceInfo{
		Camera: &alertpush.CameraSourceInfo{ID: cameraID},
	}
	if name, ok := r.resolveCameraName(ctx, strings.TrimSpace(cameraID)); ok {
		src.Camera.Name = name
	}

	algoID := strings.TrimSpace(algorithmID)
	if algoID == "" {
		return src
	}
	src.Algorithm = &alertpush.AlgorithmSourceInfo{ID: algorithmID}
	if name, version, ok := r.resolveAlgorithmMeta(ctx, algoID); ok {
		src.Algorithm.Name = name
		src.Algorithm.Version = version
	}
	return src
}

func (r *alertSourceResolver) resolveCameraName(ctx context.Context, cameraID string) (string, bool) {
	if r.cameras == nil || cameraID == "" {
		return "", false
	}
	now := r.currentTime()

	r.mu.RLock()
	if entry, ok := r.cameraCache[cameraID]; ok && now.Before(entry.expiresAt) {
		r.mu.RUnlock()
		return entry.name, entry.name != ""
	}
	r.mu.RUnlock()

	cam, err := r.cameras.Get(ctx, cameraID)
	if err != nil || cam == nil {
		if r.logger != nil {
			r.logger.Debug("resolve alert camera name", zap.String("camera_id", cameraID), zap.Error(err))
		}
		return "", false
	}

	r.mu.Lock()
	if r.cameraCache == nil || len(r.cameraCache) >= maxAlertSourceCacheEntries {
		r.cameraCache = make(map[string]cachedCameraSource)
	}
	r.cameraCache[cameraID] = cachedCameraSource{
		name:      cam.Name,
		expiresAt: now.Add(r.ttl()),
	}
	r.mu.Unlock()
	return cam.Name, cam.Name != ""
}

func (r *alertSourceResolver) resolveAlgorithmMeta(
	ctx context.Context,
	algorithmID string,
) (string, string, bool) {
	if r.algorithms == nil || algorithmID == "" {
		return "", "", false
	}
	now := r.currentTime()

	r.mu.RLock()
	if entry, ok := r.algoCache[algorithmID]; ok && now.Before(entry.expiresAt) {
		r.mu.RUnlock()
		return entry.name, entry.version, true
	}
	r.mu.RUnlock()

	algo, err := r.algorithms.GetAlgorithm(ctx, algorithmID)
	if err != nil || algo == nil {
		if r.logger != nil {
			r.logger.Debug("resolve alert algorithm", zap.String("algorithm_id", algorithmID), zap.Error(err))
		}
		return "", "", false
	}

	r.mu.Lock()
	if r.algoCache == nil || len(r.algoCache) >= maxAlertSourceCacheEntries {
		r.algoCache = make(map[string]cachedAlgorithmSource)
	}
	r.algoCache[algorithmID] = cachedAlgorithmSource{
		name:      algo.Name,
		version:   algo.Version,
		expiresAt: now.Add(r.ttl()),
	}
	r.mu.Unlock()
	return algo.Name, algo.Version, true
}

var alertGalleryNamespaces = map[string]bool{
	filestore.NamespaceFaces: true,
}

const defaultGalleryPresignTTL = 10 * time.Minute

// alertGalleryMediaAdapter exposes read-only access strictly to single-level faces/<file>
// keys in filestore so alertpush can deliver face gallery reference images (multipart,
// base64, signed URL, and S3 presign redirect) without opening /media/content/* to faces/.
type alertGalleryMediaAdapter struct {
	store        filestore.Store
	deliveryMode mediafile.DeliveryModeProvider
	defaultTTL   time.Duration
}

func newAlertGalleryMediaAdapter(
	store filestore.Store,
	deliveryMode mediafile.DeliveryModeProvider,
	defaultTTL time.Duration,
) *alertGalleryMediaAdapter {
	if store == nil {
		return nil
	}
	if defaultTTL <= 0 {
		defaultTTL = defaultGalleryPresignTTL
	}
	return &alertGalleryMediaAdapter{
		store:        store,
		deliveryMode: deliveryMode,
		defaultTTL:   defaultTTL,
	}
}

func validateAlertGalleryKey(relPath string) (string, error) {
	cleanKey, err := filestore.ValidateKeyInNamespaces(relPath, alertGalleryNamespaces)
	if err != nil {
		return "", err
	}
	if strings.Count(cleanKey, "/") != 1 {
		return "", apperr.Invalid(
			"MEDIA_PATH_INVALID",
			"Gallery media path must be a single-level faces/<filename> key",
			filestore.ErrInvalidKey,
		)
	}
	return cleanKey, nil
}

func (a *alertGalleryMediaAdapter) OpenContent(
	ctx context.Context,
	relPath string,
) (io.ReadSeekCloser, filestore.ObjectInfo, error) {
	if a == nil || a.store == nil {
		return nil, filestore.ObjectInfo{}, apperr.Unavailable(
			"MEDIA_ROOT_UNAVAILABLE",
			"Gallery media store is not configured",
			filestore.ErrStoreUnavailable,
		)
	}
	cleanKey, err := validateAlertGalleryKey(relPath)
	if err != nil {
		return nil, filestore.ObjectInfo{}, err
	}
	rc, info, err := a.store.Open(ctx, cleanKey)
	if err != nil {
		if errors.Is(err, filestore.ErrStoreUnavailable) {
			return nil, filestore.ObjectInfo{}, apperr.Unavailable(
				"MEDIA_ROOT_UNAVAILABLE",
				"Gallery media store is unavailable",
				err,
			)
		}
		return nil, filestore.ObjectInfo{}, err
	}
	return rc, info, nil
}

func (a *alertGalleryMediaAdapter) PresignMediaURL(
	ctx context.Context,
	relPath string,
	ttl time.Duration,
) (string, bool, error) {
	if a == nil || a.store == nil || a.deliveryMode == nil {
		return "", false, nil
	}
	cleanKey, err := validateAlertGalleryKey(relPath)
	if err != nil {
		return "", false, err
	}
	if !strings.EqualFold(strings.TrimSpace(a.deliveryMode.DeliveryMode(ctx)), "redirect") {
		return "", false, nil
	}
	presigner, ok := a.store.(filestore.Presigner)
	if !ok {
		return "", false, nil
	}
	if capable, ok := a.store.(filestore.PresignCapable); ok && !capable.SupportsPresign() {
		return "", false, nil
	}
	if spoolCheck, ok := a.store.(interface {
		ExistsInSpool(context.Context, string) (bool, error)
	}); ok {
		if inSpool, spoolErr := spoolCheck.ExistsInSpool(ctx, cleanKey); spoolErr == nil && inSpool {
			return "", false, nil
		}
	}
	if primaryCheck, ok := a.store.(interface {
		ExistsInPrimary(context.Context, string) (bool, error)
	}); ok {
		inPrimary, primaryErr := primaryCheck.ExistsInPrimary(ctx, cleanKey)
		if primaryErr != nil {
			return "", false, primaryErr
		}
		if !inPrimary {
			return "", false, nil
		}
	}
	if ttl <= 0 || ttl > a.defaultTTL {
		ttl = a.defaultTTL
	}
	urlStr, err := presigner.PresignGet(ctx, cleanKey, ttl)
	if err != nil {
		if filestore.IsPresignUnsupported(err) {
			return "", false, nil
		}
		return "", false, err
	}
	return urlStr, true, nil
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

// algorithmSpecAdapter bridges algorithm.Spec to task.AlgorithmSpec so
// algorithm does not import task.
type algorithmSpecAdapter struct {
	svc *algorithm.Service
}

func (a algorithmSpecAdapter) GetAlgorithmSpec(ctx context.Context, idOrName string) (*task.AlgorithmSpec, error) {
	spec, err := a.svc.GetAlgorithmSpec(ctx, idOrName)
	if err != nil {
		return nil, err
	}
	return &task.AlgorithmSpec{
		ID:               spec.ID,
		Name:             spec.Name,
		ConfigSchemaJSON: spec.ConfigSchemaJSON,
		ComputeCost:      spec.ComputeCost,
		Status:           spec.Status,
	}, nil
}

// storageAuditorAdapter bridges audit.Service to storage.SystemEventRecorder
// so storage does not import internal/audit directly.
type storageAuditorAdapter struct {
	svc *audit.Service
}

func (a storageAuditorAdapter) Record(entry storage.AuditEntry) {
	if a.svc == nil {
		return
	}
	a.svc.Record(audit.Entry{
		Username: entry.Username,
		IP:       entry.IP,
		Action:   entry.Action,
		Target:   entry.Target,
		Detail:   entry.Detail,
		Status:   entry.Status,
	})
}

func (a storageAuditorAdapter) RecordSystem(action, target, detail string, err error) {
	if a.svc == nil {
		return
	}
	a.svc.RecordSystem(action, target, detail, err)
}

func auditActorExtractor(ctx context.Context) (string, bool) {
	actor, ok := audit.FromContext(ctx)
	return actor.Username, ok
}

// gb28181CameraCreatorAdapter bridges camera.CameraService to gb28181.CameraCreator
// so gb28181 does not import internal/camera (CGO/FFmpeg).
type gb28181CameraCreatorAdapter struct {
	svc *camera.CameraService
}

func (a gb28181CameraCreatorAdapter) CreateGB28181Camera(
	ctx context.Context,
	params gb28181.CreateGB28181CameraParams,
) (*gb28181.CameraResponse, error) {
	resp, err := a.svc.CreateGB28181Camera(ctx, camera.CreateGB28181CameraParams{
		DeviceID:         params.DeviceID,
		ChannelID:        params.ChannelID,
		Name:             params.Name,
		ResolutionWidth:  params.ResolutionWidth,
		ResolutionHeight: params.ResolutionHeight,
	})
	if err != nil {
		return nil, err
	}
	streams := make([]gb28181.StreamResponse, len(resp.Streams))
	for i, s := range resp.Streams {
		var rs *gb28181.StreamStateInfo
		if s.RuntimeState != nil {
			rs = &gb28181.StreamStateInfo{
				LastCheckedAt:       s.RuntimeState.LastCheckedAt,
				LastSuccessAt:       s.RuntimeState.LastSuccessAt,
				Role:                s.RuntimeState.Role,
				Health:              s.RuntimeState.Health,
				Session:             s.RuntimeState.Session,
				EvidenceType:        s.RuntimeState.EvidenceType,
				Reason:              s.RuntimeState.Reason,
				ErrorMessage:        s.RuntimeState.ErrorMessage,
				ConsecutiveFailures: s.RuntimeState.ConsecutiveFailures,
			}
		}
		streams[i] = gb28181.StreamResponse{
			UpdatedAt:    s.UpdatedAt,
			CreatedAt:    s.CreatedAt,
			FPS:          s.FPS,
			RuntimeState: rs,
			RTSPURL:      s.RTSPURL,
			Transport:    s.Transport,
			Codec:        s.Codec,
			Host:         s.Host,
			FPSString:    s.FPSString,
			Protocol:     s.Protocol,
			Role:         s.Role,
			Width:        s.Width,
			Height:       s.Height,
			ID:           s.ID,
		}
	}
	return &gb28181.CameraResponse{
		UpdatedAt:     resp.UpdatedAt,
		CreatedAt:     resp.CreatedAt,
		LastSuccessAt: resp.LastSuccessAt,
		LastCheckedAt: resp.LastCheckedAt,
		Name:          resp.Name,
		ID:            resp.ID,
		Health:        resp.Health,
		Session:       resp.Session,
		Reason:        resp.Reason,
		Streams:       streams,
		Revision:      resp.Revision,
		Stale:         resp.Stale,
		Degraded:      resp.Degraded,
		Enabled:       resp.Enabled,
	}, nil
}
