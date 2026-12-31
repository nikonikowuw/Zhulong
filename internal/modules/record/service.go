package record

// Core record service construction, lifecycle, pending alarm sweep, and snapshot callbacks.

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/contracts/aitypes"
)

const (
	// pendingAlarmTimeout 是「记录已落库、抓拍尚未完成」事件的兜底超时。
	// 超过它仍没有快照回调，就降级为「图片未就绪」分发出去，避免事件无限悬挂。
	pendingAlarmTimeout = 5 * time.Second

	// pendingAlarmSweepInterval 是上面兜底扫描的周期。
	pendingAlarmSweepInterval = 500 * time.Millisecond

	// maxPendingAlarms 是在飞事件的硬上限：满了就退化为「先分发、不等图」，
	// 内存不得随写盘速度波动而增长。
	maxPendingAlarms = 256
)

type pendingAlarmEntry struct {
	alarm     AlarmEvent
	createdAt time.Time
}

// ingestFrame 是一次推理结果在写库期间共享的只读上下文。
//
// 打包 res / algo / capturedAt 的目的不是省参数，而是消灭**派生真值**：
// 目录日期与抓拍路径都从 capturedAt 现算（见 relPath），不再作为 dateStr 参数
// 沿调用链复制，避免某处传错日期导致图写进别的目录。
type ingestFrame struct {
	res        aitypes.InferenceResult
	algo       AlgorithmSnapshot
	capturedAt time.Time
}

// relPath 生成 snapshots/{camera}/{YYYY-MM-DD}/{id}{suffix} 形式的相对路径。
// 布局只由 snapshotRelDir 定义一次，与 mediafile / storage 的目录契约同源。
func (f ingestFrame) relPath(id, suffix string) string {
	return path.Join(snapshotRelDir(f.res.CameraID, f.capturedAt), id+suffix)
}

// Service coordinates perception records, alarms, cooldown deduplication, and persistence.
type Service struct {
	store      *Store
	cooldown   *CooldownManager
	tracker    *targetTracker
	algorithms *AlgorithmResolver
	logger     *zap.Logger

	// depsMu 保护两个装配期注入的外部依赖。
	//
	// 注入本应在 Start 之前完成，但「靠调用方时序保证无竞争」不是并发安全，
	// 只是没被 -race 撞到。读侧每次处理一条推理结果取一次快照，代价可忽略。
	depsMu        sync.RWMutex
	snapshots     *SnapshotStore
	alarmListener AlarmListener
	galleryReader GalleryFaceReader
	clipTrigger   ClipTrigger
	clipPolicies  ClipPolicyProvider
	clipMeta      ClipMetaReader

	pendingMu     sync.Mutex
	pendingAlarms map[string]*pendingAlarmEntry
	sweeperStop   chan struct{}
	sweeperDone   chan struct{}
	accepting     bool
}

// ServiceOptions carries same-domain collaborators known at construction.
//
// The clip trigger and policy source are fixed before the service starts, so
// they are construction inputs rather than late-bound setters.
type ServiceOptions struct {
	ClipTrigger        ClipTrigger
	ClipPolicyProvider ClipPolicyProvider
	ClipMetaReader     ClipMetaReader
}

// NewService creates a new record Service without optional collaborators.
func NewService(store *Store, logger *zap.Logger) *Service {
	return NewServiceWithOptions(store, logger, ServiceOptions{})
}

// NewServiceWithOptions creates a record Service with its construction-time
// collaborators already installed.
func NewServiceWithOptions(store *Store, logger *zap.Logger, opts ServiceOptions) *Service {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Service{
		store:         store,
		cooldown:      NewCooldownManager(DefaultCooldown),
		tracker:       newTargetTracker(defaultTrackerConfig()),
		algorithms:    NewAlgorithmResolver(store, logger.Named("record.algorithms")),
		logger:        logger,
		pendingAlarms: map[string]*pendingAlarmEntry{},
		clipTrigger:   opts.ClipTrigger,
		clipPolicies:  opts.ClipPolicyProvider,
		clipMeta:      opts.ClipMetaReader,
	}
}

func (s *Service) clipMetaReader() ClipMetaReader {
	s.depsMu.RLock()
	defer s.depsMu.RUnlock()
	return s.clipMeta
}

// snapshotSink 返回已注入的抓拍落盘组件（未注入时为 nil）。
func (s *Service) snapshotSink() *SnapshotStore {
	s.depsMu.RLock()
	defer s.depsMu.RUnlock()
	return s.snapshots
}

// eventListener 返回已注入的事件监听器（未注入时为 nil）。
func (s *Service) eventListener() AlarmListener {
	s.depsMu.RLock()
	defer s.depsMu.RUnlock()
	return s.alarmListener
}

// TrackerStats returns read-only operational metrics of the target identity tracker.
func (s *Service) TrackerStats() TrackerStats {
	if s.tracker == nil {
		return TrackerStats{}
	}
	return s.tracker.Stats()
}

// SetCooldownWindow sets the deduplication window for tracking cooldowns.
func (s *Service) SetCooldownWindow(d time.Duration) {
	s.cooldown.SetCooldown(d)
}

// AttachSnapshotStore 注入抓拍落盘组件。仅允许在装配期调用一次。
//
// ⚠️ 用 Attach 而不是构造参数，是为了守住领域内聚：record 域由
// NewRecordComponents 一次性装配，而抓拍需要 camera.StreamHub 与 storage 两个
// 外部依赖，把它们塞进构造函数会让 record 域反过来依赖相机与存储的生命周期顺序。
// 未注入时进程仍能正常落库，只是路径字段留空（与「抓拍失败」表现一致）。
func (s *Service) AttachSnapshotStore(store *SnapshotStore) error {
	if store == nil {
		return ErrNilDependency
	}
	s.depsMu.Lock()
	if s.snapshots != nil {
		s.depsMu.Unlock()
		return ErrAlreadyAttached
	}
	s.snapshots = store
	s.depsMu.Unlock()

	store.SetJobObserver(s)
	return nil
}

// ErrNilDependency and ErrAlreadyAttached are record's Attach sentinels.
var (
	ErrNilDependency   = errors.New("record: nil dependency")
	ErrAlreadyAttached = errors.New("record: dependency already attached")
)

// GalleryFaceReader resolves runner-reported face IDs against the person domain.
type GalleryFaceReader interface {
	ResolveGalleryFaces(ctx context.Context, faceIDs []string) (map[string]GalleryFaceRef, error)
}

// AttachGalleryFaceReader installs the person-domain gallery lookup. Assembly-time only.
func (s *Service) AttachGalleryFaceReader(reader GalleryFaceReader) error {
	if reader == nil {
		return ErrNilDependency
	}
	s.depsMu.Lock()
	defer s.depsMu.Unlock()
	if s.galleryReader != nil {
		return ErrAlreadyAttached
	}
	s.galleryReader = reader
	return nil
}

// AttachAlgorithmSnapshotReader installs the algo/catalog identity lookup on the resolver.
func (s *Service) AttachAlgorithmSnapshotReader(reader AlgorithmSnapshotReader) error {
	if s.algorithms == nil {
		return ErrNilDependency
	}
	return s.algorithms.AttachSnapshotReader(reader)
}

func (s *Service) galleryFaceReader() GalleryFaceReader {
	s.depsMu.RLock()
	defer s.depsMu.RUnlock()
	return s.galleryReader
}

// AttachAlarmListener installs the alertpush dispatcher. It is assembly-time
// only and may be called once; alertpush is constructed after record.
func (s *Service) AttachAlarmListener(l AlarmListener) error {
	if l == nil {
		return ErrNilDependency
	}
	s.depsMu.Lock()
	defer s.depsMu.Unlock()
	if s.alarmListener != nil {
		return ErrAlreadyAttached
	}
	s.alarmListener = l
	return nil
}

// Start 启动兜底 sweeper 协程。
//
// ctx 是宿主生命周期：runtime 在 shutdown 时先 cancel 它再调 Stop，两条路径等价。
func (s *Service) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}

	s.pendingMu.Lock()
	if s.sweeperStop != nil {
		s.pendingMu.Unlock()
		return
	}
	stopCh := make(chan struct{})
	doneCh := make(chan struct{})
	s.sweeperStop = stopCh
	s.sweeperDone = doneCh
	s.accepting = true
	s.pendingMu.Unlock()

	go s.sweepPending(ctx, stopCh, doneCh)
}

// Stop 停止 sweeper 并丢弃未完成条目。
func (s *Service) Stop() {
	s.pendingMu.Lock()
	s.accepting = false
	stopCh := s.sweeperStop
	doneCh := s.sweeperDone
	s.sweeperStop = nil
	s.sweeperDone = nil
	clear(s.pendingAlarms)
	s.pendingMu.Unlock()

	if stopCh != nil {
		close(stopCh)
		<-doneCh
	}
}

// sweepPending 把超时未等到快照的事件降级分发出去。
func (s *Service) sweepPending(ctx context.Context, stopCh <-chan struct{}, doneCh chan<- struct{}) {
	defer close(doneCh)

	ticker := time.NewTicker(pendingAlarmSweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// 宿主取消 recordCtx：不再分发新事件，剩余条目由 Stop 清空。
			return
		case <-stopCh:
			return
		case now := <-ticker.C:
			listener := s.eventListener()
			if listener == nil {
				continue
			}
			for _, ev := range s.expirePending(now) {
				listener.OnAlarm(context.Background(), ev)
			}
		}
	}
}

// expirePending 摘除并返回所有已超时的待关联事件。
func (s *Service) expirePending(now time.Time) []AlarmEvent {
	s.pendingMu.Lock()
	defer s.pendingMu.Unlock()

	expired := []AlarmEvent{}
	for id, entry := range s.pendingAlarms {
		if now.Sub(entry.createdAt) <= pendingAlarmTimeout {
			continue
		}
		delete(s.pendingAlarms, id)
		expired = append(expired, withoutEvidence(entry.alarm))
	}
	return expired
}

// OnSnapshotJobDone 实现 SnapshotJobObserver 接口。
func (s *Service) OnSnapshotJobDone(targetTable, targetID string, result SnapshotJobResult) {
	switch targetTable {
	case tableAlarms, tableRecognitions, tableCaptures:
	default:
		return
	}

	s.pendingMu.Lock()
	if !s.accepting {
		s.pendingMu.Unlock()
		return
	}
	entry, ok := s.pendingAlarms[targetID]
	if !ok {
		s.pendingMu.Unlock()
		return
	}
	delete(s.pendingAlarms, targetID)
	s.pendingMu.Unlock()

	// 只记录真正写成的路径：调用方用 map 存在性判断「这张图可用」。
	written := make(map[string]struct{}, len(result.Outputs))
	for _, out := range result.Outputs {
		if out.Written {
			written[out.RelPath] = struct{}{}
		}
	}

	ev := entry.alarm
	_, imageWritten := written[ev.ImagePath]
	ev.ImageReady = ev.ImagePath != "" && imageWritten
	if !ev.ImageReady {
		ev.ImagePath = ""
	}
	_, cropWritten := written[ev.CropPath]
	ev.CropReady = ev.CropPath != "" && cropWritten
	if !ev.CropReady {
		ev.CropPath = ""
	}

	if listener := s.eventListener(); listener != nil {
		listener.OnAlarm(context.Background(), ev)
	}
}

// EnsureAlarmEvidenceLocks backfills .lock sidecars for historical alarm images.
// It is best-effort at startup: a failure is logged by the lifecycle, and the
// storage evidence guard still fails closed for any alarm IDs it can query.
func (s *Service) EnsureAlarmEvidenceLocks(ctx context.Context) error {
	if s == nil || s.store == nil {
		return nil
	}
	sink := s.snapshotSink()
	if sink == nil {
		return nil
	}

	paths, err := s.store.AlarmEvidencePaths(ctx)
	if err != nil {
		return fmt.Errorf("list alarm evidence paths: %w", err)
	}
	if len(paths) == 0 {
		return nil
	}

	written, err := sink.EnsureEvidenceLocks(ctx, paths)
	if err != nil {
		return fmt.Errorf("backfill alarm evidence locks: %w", err)
	}
	s.logger.Info("alarm evidence lock backfill completed",
		zap.Int("paths", len(paths)),
		zap.Int("written", written),
	)

	return nil
}
