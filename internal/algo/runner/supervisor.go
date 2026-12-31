package algorunner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"
)

const (
	// stopAlgorithmTimeout bounds one graceful runner shutdown.
	stopAlgorithmTimeout = 3 * time.Second

	// gallerySyncAttempts is how many times a cold-start gallery push is tried
	// before giving up and logging an error. Retrying is the only reliable
	// option: a freshly started runner spends seconds loading its inference
	// models before it connects the broker socket, and the Broker keeps no
	// replay cache for MSG_GALLERY_* — an early payload is not queued, it is
	// dropped. Measured cold-connect latency on the RK3568 board is ~1.5s, and
	// the ladder below spans about 30s, so slow flash or a busy NPU still fits.
	gallerySyncRetryInterval = 500 * time.Millisecond
	gallerySyncAttempts      = 60

	// gallerySyncTimeout bounds one cold-start gallery push, including the
	// provider query, so the goroutine always has an exit.
	gallerySyncTimeout = 10 * time.Second

	// galleryReconcileInterval is the cadence of the background reconcile pass.
	//
	// The gallery is state, not an event: the Broker keeps no replay cache for
	// MSG_GALLERY_*, so a runner that connects after the cold-start push can only
	// be corrected by a later full snapshot. Before this loop the only "later"
	// was a process restart, which made one lost push permanent. 30s balances the
	// convergence window against idle cost (one paged query plus a few hundred KB
	// of JSON, milliseconds on ARM).
	galleryReconcileInterval = 30 * time.Second

	// gallerySnapshotFollowUps bounds how many times one push may republish a
	// snapshot that raced a gallery mutation (see pushGallerySnapshot). One is
	// enough to close the window; anything larger turns a burst of enrollments
	// into a burst of full snapshots.
	gallerySnapshotFollowUps = 1

	// taskConfigPushTimeout bounds resolving + pushing the per-stream task config
	// before a spawn. It sits on the start path, so it must be much shorter than
	// the gallery's: a slow config query must never look like a hung start.
	taskConfigPushTimeout = 5 * time.Second
)

// Supervisor oversees all algorithm runner subprocesses, watching for crashes,
// managing exponential backoffs, circuit breakers, and automatic rollbacks.
type Supervisor struct {
	store  LifecycleStore
	rt     Runtime
	logger *zap.Logger
	opts   RecoveryOptions

	// mu guards the watcher registry and the late-bound collaborators. It is
	// never held across IO or a spawn: GetStatus takes an RLock and
	// Service.ListAlgorithms calls it once per algorithm, so a write lock held
	// over Lstat/fork turns every status read into a latency spike.
	mu                  sync.RWMutex
	watchers            map[string]*workerWatcher
	resolver            BrokerSubscriptionResolver
	gallerySyncProvider GallerySyncProvider
	galleryBroadcaster  *GalleryBroadcaster
	taskConfigProvider  TaskConfigProvider
	taskConfigCast      *TaskConfigBroadcaster

	// gallerySyncMu serializes full-snapshot pushes. Two ladders running at once
	// interleave shards carrying different sync_ids into the same runner, and the
	// runner resets its assembly context on every id change: the snapshot never
	// completes, yet each ladder sees non-zero socket writes and stops believing
	// the gallery landed. One push at a time keeps a sequence contiguous.
	//
	// It is never taken by StopAll, so a ladder waiting here cannot delay shutdown;
	// the ladder itself re-checks stopCh once it holds the lock.
	gallerySyncMu sync.Mutex

	// galleryReconcileStarted guards the reconcile loop against a second start
	// when SetGallerySync runs again during a re-wire.
	galleryReconcileStarted bool

	// galleryReconcileDone closes when the reconcile loop returns, so StopAll can
	// confirm the goroutine converged instead of leaving it to the runtime.
	galleryReconcileDone chan struct{}

	// stopCh is closed by StopAll so background goroutines (gallery sync) have a
	// deterministic exit instead of only their own timeout.
	stopCh   chan struct{}
	stopOnce sync.Once
}

var (
	ErrAlgorithmNotInCrashLoop = errors.New("algorithm is not in CRASH_LOOP")
	ErrAlgorithmAlreadyRunning = errors.New("algorithm worker is already running or supervised")
	ErrNoBrokerSockets         = errors.New("cannot start runner without broker sockets")
	ErrSupervisorStopped       = errors.New("algorithm supervisor is stopped")

	// Attach sentinels. Attach* is assembly-time only and may be called once.
	ErrNilDependency   = errors.New("algorunner: nil dependency")
	ErrAlreadyAttached = errors.New("algorunner: dependency already attached")
)

// errNoLifecycleStore reports a RestartAlgorithm call on a supervisor built
// without a store. It is unexported: only this package's own tests construct such
// a supervisor.
var errNoLifecycleStore = errors.New("no lifecycle store configured")

// NewSupervisor creates a Supervisor instance.
//
// Broker socket paths are resolved per algorithm package through
// SetBrokerSubscriptionResolver: the broker host lives in the native engine and derives
// one socket per physical stream, so there is no process-wide default to fall
// back to.
func NewSupervisor(
	store LifecycleStore,
	rt Runtime,
	opts RecoveryOptions,
	logger *zap.Logger,
) *Supervisor {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &Supervisor{
		store:    store,
		rt:       rt,
		logger:   logger.Named("algorithm.supervisor"),
		watchers: make(map[string]*workerWatcher),
		opts:     opts.normalize(),
		stopCh:   make(chan struct{}),

		galleryReconcileDone: make(chan struct{}),
	}
}

// AttachBrokerSubscriptionResolver installs the resolver for multi-stream
// broker subscriptions.
//
// The resolver is late-bound because it lives in the native engine, which is
// created after the supervisor. It must be attached before the first
// StartAlgorithm/RestartAlgorithm call.
func (s *Supervisor) AttachBrokerSubscriptionResolver(resolver BrokerSubscriptionResolver) error {
	if resolver == nil {
		return ErrNilDependency
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resolver != nil {
		return ErrAlreadyAttached
	}
	s.resolver = resolver
	return nil
}

// AttachGallerySync installs the gallery sync provider and broadcaster used by
// runner cold starts. Call StartGalleryReconcile during lifecycle boot to launch
// the background reconcile loop so construction/attach failures never leak a
// goroutine.
func (s *Supervisor) AttachGallerySync(
	provider GallerySyncProvider,
	broadcaster *GalleryBroadcaster,
) error {
	if provider == nil || broadcaster == nil {
		return ErrNilDependency
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gallerySyncProvider != nil || s.galleryBroadcaster != nil {
		return ErrAlreadyAttached
	}
	s.gallerySyncProvider = provider
	s.galleryBroadcaster = broadcaster
	return nil
}

// StartGalleryReconcile launches the periodic gallery reconciliation loop once
// if gallery sync collaborators are attached and the supervisor is not stopped.
func (s *Supervisor) StartGalleryReconcile() {
	s.mu.Lock()
	if s.gallerySyncProvider == nil || s.galleryBroadcaster == nil || s.galleryReconcileStarted || isChanClosed(s.stopCh) {
		s.mu.Unlock()
		return
	}
	if s.galleryReconcileDone == nil {
		// A supervisor assembled by hand (tests, future refactors) has no done
		// channel; creating it here keeps shutdown a join instead of a panic.
		s.galleryReconcileDone = make(chan struct{})
	}
	s.galleryReconcileStarted = true
	s.mu.Unlock()

	go s.galleryReconcileLoop(galleryReconcileInterval, s.countLiveRunners)
}

// AttachTaskConfig wires the per-stream task configuration path: the provider
// turns (algorithm, streams) into config JSON, the broadcaster pushes it to each
// stream's FrameBroker, which replays it to every package that connects later.
func (s *Supervisor) AttachTaskConfig(
	provider TaskConfigProvider,
	broadcaster *TaskConfigBroadcaster,
) error {
	if provider == nil || broadcaster == nil {
		return ErrNilDependency
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.taskConfigProvider != nil || s.taskConfigCast != nil {
		return ErrAlreadyAttached
	}
	s.taskConfigProvider = provider
	s.taskConfigCast = broadcaster
	return nil
}

// pushTaskConfigs seeds each stream's broker cache with the current task config.
//
// Called **before** the child is spawned: the package receives the configuration
// as a handshake replay instead of racing its first frames against a push. A push
// that fails is logged and ignored — the package then falls back to its compiled
// defaults, which is exactly the pre-existing behaviour.
func (s *Supervisor) pushTaskConfigs(algoID string) {
	s.pushTaskConfigsContext(context.Background(), algoID)
}

// pushTaskConfigsContext is the cancellable counterpart of pushTaskConfigs used on
// respawn paths so a concurrent StopAlgorithm/StopAll aborts an in-flight lookup
// instead of stalling shutdown for taskConfigPushTimeout.
func (s *Supervisor) pushTaskConfigsContext(parent context.Context, algoID string) {
	s.mu.RLock()
	provider := s.taskConfigProvider
	broadcaster := s.taskConfigCast
	stopCh := s.stopCh
	s.mu.RUnlock()
	if provider == nil || broadcaster == nil {
		return
	}

	if parent == nil {
		parent = context.Background()
	}
	if parent.Err() != nil || isChanClosed(stopCh) {
		return
	}

	ctx, cancel := context.WithTimeout(parent, taskConfigPushTimeout)
	defer cancel()

	// Cancel promptly if the supervisor is shutting down; stopCh may be nil in
	// hand-constructed test supervisors, in which case only parent/timeout cancel ctx.
	var stopDone chan struct{}
	if stopCh != nil {
		stopDone = make(chan struct{})
		go func() {
			defer close(stopDone)
			select {
			case <-stopCh:
				cancel()
			case <-ctx.Done():
			}
		}()
		defer func() {
			cancel()
			<-stopDone
		}()
	}

	aborted := func() bool {
		return parent.Err() != nil || isChanClosed(stopCh)
	}

	if regions, ok := provider.(TaskRegionProvider); ok {
		snapshots, err := regions.TaskRegionsFor(ctx, algoID)
		if err != nil {
			if aborted() {
				return
			}
			// Resolve and push failures are logged apart: one names the lookup,
			// the other the broadcast, and an operator acting on the message must
			// not have to guess which side failed.
			s.logger.Warn("failed to resolve task regions",
				zap.String("id", algoID),
				zap.Error(err),
			)
		} else if err := broadcaster.BroadcastRegions(ctx, algoID, snapshots); err != nil {
			if aborted() {
				return
			}
			s.logger.Warn("failed to push task regions",
				zap.String("id", algoID),
				zap.Error(err),
			)
		}
	}
	if aborted() {
		return
	}
	configs, err := provider.TaskConfigsFor(ctx, algoID)
	if err != nil {
		if aborted() {
			return
		}
		s.logger.Warn("failed to resolve task configs for package",
			zap.String("id", algoID),
			zap.Error(err),
		)
		return
	}
	if err := broadcaster.BroadcastAlgorithm(ctx, algoID, configs); err != nil {
		if aborted() {
			return
		}
		s.logger.Warn("failed to push task configs to brokers",
			zap.String("id", algoID),
			zap.Int("streams", len(configs)),
			zap.Error(err),
		)
		return
	}
	if len(configs) > 0 {
		s.logger.Debug("task configs pushed to brokers",
			zap.String("id", algoID),
			zap.Int("streams", len(configs)),
		)
	}
}

func isChanClosed(ch <-chan struct{}) bool {
	if ch == nil {
		return false
	}
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// triggerGallerySyncAsync pushes the face gallery to the runners, off the caller's
// goroutine and outside every lock.
func (s *Supervisor) triggerGallerySyncAsync() {
	s.mu.RLock()
	provider := s.gallerySyncProvider
	broadcaster := s.galleryBroadcaster
	s.mu.RUnlock()

	s.dispatchGallerySync(provider, broadcaster)
}

// dispatchGallerySync pushes the full face gallery until a runner confirms
// receipt, or until the attempt budget is spent.
//
// The push cannot be a single fire-and-forget broadcast. The Broker accepts the
// payload whether or not anyone is subscribed — and unlike MSG_TASK_CONFIG it
// keeps no replay cache for MSG_GALLERY_* — so a push that races the runner's
// model loading disappears without a trace and the gallery stays empty for the
// life of that process.
func (s *Supervisor) dispatchGallerySync(provider GallerySyncProvider, broadcaster *GalleryBroadcaster) {
	if provider == nil || broadcaster == nil {
		return
	}

	go s.pushGalleryUntilDelivered(provider, broadcaster, gallerySyncRetryInterval, gallerySyncAttempts)
}

// pushGalleryUntilDelivered is the retry ladder behind dispatchGallerySync.
//
// Every attempt reloads the snapshot and mints a new sync_id: reusing either
// would let a late-but-stale snapshot overwrite a face enrolled while the
// previous attempt was in flight, and a reused sync_id would also collide with
// the runner's 5s assembly window (it resets its context only on a new id).
//
// The retry cadence and budget are parameters rather than reads of the package
// constants so white-box tests can drive the ladder without waiting 30s.
func (s *Supervisor) pushGalleryUntilDelivered(
	provider GallerySyncProvider,
	broadcaster *GalleryBroadcaster,
	retryInterval time.Duration,
	attempts int,
) {
	// One snapshot at a time: see gallerySyncMu. The lock is taken before the
	// stopCh check so a shutdown that lands mid-ladder still releases the queue.
	s.gallerySyncMu.Lock()
	defer s.gallerySyncMu.Unlock()

	select {
	case <-s.stopCh:
		// 停机后排队的推送直接作废：下一个 runner 起来时会再走一遍。
		return
	default:
	}

	if attempts < 1 {
		attempts = 1
	}
	if retryInterval < 0 {
		retryInterval = 0
	}

	for attempt := 1; ; attempt++ {
		items, syncID, delivered, err := s.pushGallerySnapshot(provider, broadcaster, gallerySnapshotFollowUps)
		if err == nil && delivered > 0 {
			s.logger.Info("cold-start gallery sync delivered",
				zap.String("sync_id", syncID),
				zap.Int("items_count", len(items)),
				zap.Int("delivered", delivered),
				zap.Int("attempts", attempt),
			)
			return
		}
		if err != nil {
			s.logger.Warn("cold-start gallery sync attempt failed",
				zap.Int("attempt", attempt),
				zap.Error(err),
			)
		}

		if attempt >= attempts {
			s.logger.Error("cold-start gallery sync never reached a runner",
				zap.Int("attempts", attempt),
				zap.String("sync_id", syncID),
				zap.Int("items_count", len(items)),
				zap.Duration("retry_interval", retryInterval),
				zap.Error(err),
			)
			return
		}

		select {
		case <-time.After(retryInterval):
		case <-s.stopCh:
			// 停机打断的重试不是故障：下一个 runner 起来时会再走一遍。
			return
		}
	}
}

// pushGallerySnapshot reads one snapshot and broadcasts it, republishing when a
// gallery mutation lands while the shards are in flight.
//
// A snapshot taken before an enrollment rolls that enrollment back on every
// runner it reaches, so a generation that moved mid-push must be answered with
// fresh data instead of being ignored. The bound matters more than the accuracy
// of one attempt: under continuous enrollment the remaining window is handed to
// the next reconcile tick rather than spun on here.
//
// followUps is a parameter instead of a constant read so the ladder and the
// reconcile loop can be driven by white-box tests without waiting on wall time.
func (s *Supervisor) pushGallerySnapshot(
	provider GallerySyncProvider,
	broadcaster *GalleryBroadcaster,
	followUps int,
) (items []GallerySyncItem, syncID string, delivered int, err error) {
	for republish := 0; ; republish++ {
		generation := broadcaster.Generation()
		items, syncID, delivered, err = s.pushGalleryOnce(provider, broadcaster)
		if err != nil || delivered == 0 {
			// Nobody took the shards: republishing would meet the same empty
			// broker, so the retry budget (ladder) or the next tick (reconcile)
			// is what has to find a connected runner.
			return items, syncID, delivered, err
		}
		if republish >= followUps || broadcaster.Generation() == generation {
			return items, syncID, delivered, nil
		}
		s.logger.Debug("gallery snapshot raced a gallery mutation; republishing",
			zap.String("sync_id", syncID),
			zap.Uint64("generation", generation),
		)
	}
}

// pushGalleryOnce runs one full-snapshot attempt and reports how many runners
// assembled it (0 = nobody did, retry needed).
func (s *Supervisor) pushGalleryOnce(
	provider GallerySyncProvider,
	broadcaster *GalleryBroadcaster,
) (items []GallerySyncItem, syncID string, delivered int, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), gallerySyncTimeout)
	defer cancel()

	items, err = provider.GetGallerySyncData(ctx)
	if err != nil {
		return nil, "", 0, fmt.Errorf("fetch gallery snapshot: %w", err)
	}
	syncID = "sync_" + strconv.FormatInt(time.Now().UnixNano(), 10)
	delivered, err = broadcaster.BroadcastSync(ctx, syncID, items)
	if err != nil {
		return items, syncID, 0, fmt.Errorf("broadcast gallery snapshot: %w", err)
	}
	return items, syncID, delivered, nil
}

// galleryReconcileLoop republishes the gallery snapshot on a fixed cadence.
//
// The interval and the liveness probe are parameters rather than reads of the
// package constants so white-box tests can drive convergence at a 10ms cadence
// instead of waiting out production timings.
func (s *Supervisor) galleryReconcileLoop(interval time.Duration, liveRunners func() int) {
	// Read the channel once: it is assigned before this goroutine starts, and a
	// nil channel must not turn shutdown into a panic.
	done := s.galleryReconcileDone
	if done != nil {
		defer close(done)
	}

	if interval <= 0 || liveRunners == nil {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-s.stopCh:
			return
		case <-ticker.C:
		}
		s.reconcileGallery(liveRunners)
	}
}

// reconcileGallery republishes the full snapshot once, whatever the previous
// attempt reported. That is the whole point of the pass: a push that reached
// *some* runner says nothing about the runner this snapshot was meant for.
func (s *Supervisor) reconcileGallery(liveRunners func() int) {
	s.mu.RLock()
	provider := s.gallerySyncProvider
	broadcaster := s.galleryBroadcaster
	s.mu.RUnlock()
	if provider == nil || broadcaster == nil {
		return
	}

	// Nothing to deliver to: skip the paged DB read and the multi-hundred-KB
	// marshalling instead of paying for them on an idle box.
	alive := liveRunners()
	if alive == 0 {
		return
	}

	// Give way to a ladder that is already pushing the same state. TryLock, not
	// Lock: queueing here would turn a 30s ladder into back-to-back snapshots
	// and make every tick drift behind it.
	if !s.gallerySyncMu.TryLock() {
		s.logger.Debug("gallery reconcile skipped: a snapshot push is already in flight")
		return
	}
	defer s.gallerySyncMu.Unlock()

	select {
	case <-s.stopCh:
		// Shutdown may have landed while this goroutine waited for the lock; it
		// must not write one more snapshot into a broker that is going away.
		return
	default:
	}

	items, syncID, delivered, err := s.pushGallerySnapshot(provider, broadcaster, gallerySnapshotFollowUps)
	alive = liveRunners()
	switch {
	case err != nil:
		s.logger.Warn("gallery reconcile failed",
			zap.String("sync_id", syncID),
			zap.Int("alive_runners", alive),
			zap.Error(err),
		)
	case delivered == 0:
		// The signal the old log could not produce: a runner is alive, yet not a
		// single one took the snapshot. Deliveries may be landing on another
		// algorithm's process that shares the broker.
		s.logger.Warn("gallery reconcile reached no runner",
			zap.String("sync_id", syncID),
			zap.Int("items_count", len(items)),
			zap.Int("alive_runners", alive),
			zap.Uint64("generation", broadcaster.Generation()),
		)
	default:
		// Debug on purpose: this fires every 30s, an Info line would drown the
		// warnings that actually need an operator.
		s.logger.Debug("gallery reconcile delivered",
			zap.String("sync_id", syncID),
			zap.Int("items_count", len(items)),
			zap.Int("delivered", delivered),
			zap.Int("alive_runners", alive),
			zap.Uint64("generation", broadcaster.Generation()),
		)
	}
}

// countLiveRunners mirrors SummaryCounts' notion of "worth pushing to": a
// watcher whose process exists or is about to. Backoff and crash-loop watchers
// have no runner attached, so a snapshot push would only cost marshalling.
func (s *Supervisor) countLiveRunners() int {
	s.mu.RLock()
	watchers := make([]*workerWatcher, 0, len(s.watchers))
	for _, w := range s.watchers {
		watchers = append(watchers, w)
	}
	s.mu.RUnlock()

	alive := 0
	for _, w := range watchers {
		switch w.currentStatus() {
		case StatusRunning, StatusStarting, StatusRollingBack:
			alive++
		}
	}
	return alive
}

// stopGalleryReconcile joins the reconcile loop after stopCh closed.
//
// Bounded by stopAlgorithmTimeout: a shutdown that lands mid-snapshot must not
// stall the caller, and the push itself aborts at its next stopCh check.
func (s *Supervisor) stopGalleryReconcile() {
	s.mu.RLock()
	started := s.galleryReconcileStarted
	s.mu.RUnlock()
	if !started {
		return
	}

	select {
	case <-s.galleryReconcileDone:
	case <-time.After(stopAlgorithmTimeout):
		// The loop is mid-push, and one push is bounded by gallerySyncTimeout
		// rather than by the shutdown budget. Say so instead of stalling the
		// caller for it; the snapshot in flight targets a runner that is being
		// torn down anyway.
		s.logger.Debug("gallery reconcile loop still finishing a snapshot push at shutdown")
	}
}

// brokerResolver snapshots the configured broker subscription resolver under a
// read lock so callers can invoke it without holding s.mu.
func (s *Supervisor) brokerResolver() BrokerSubscriptionResolver {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.resolver
}

// resolveBrokerSocks 解析算法包应当订阅的 broker socket 路径列表，
// 并驱动实现侧同步订阅关系。
//
// 解析失败必须向上传播：退化为「没有 broker」会让 runner 拿不到 --broker 而 exit 5，
// 进而触发退避重启与 CRASH_LOOP 熔断，且失败原因会被完全掩盖。
//
// ⚠️ 本函数会执行 IO（DB 查询 + 逐相机路径解析），因此**不得在持有 s.mu 时调用**：
// 否则整个解析期间所有 GetStatus（RLock）都会被阻塞，而 Service.ListAlgorithms
// 会对每个算法调用一次 GetStatus，导致列表接口出现随规模放大的延迟尖刺。
// 调用方应先用 brokerResolver() 取 resolver 快照，再在锁外调用本函数。
func (s *Supervisor) resolveBrokerSocks(
	ctx context.Context,
	resolver BrokerSubscriptionResolver,
	algoID string,
) ([]string, error) {
	if resolver == nil {
		return []string{}, nil
	}
	socks, err := resolver.SyncBrokerSubscriptions(ctx, algoID)
	if err != nil {
		return nil, fmt.Errorf("resolve broker paths for %q: %w", algoID, err)
	}
	return socks, nil
}

// processConfig builds the spawn configuration for one installed package,
// resolving its entry executable.
//
// Resolution happens on every (re)start instead of once at install time: a
// package directory can be replaced by an upgrade, and an old binary must never
// be reached through a stale path. Errors are returned verbatim (wrapped by the
// caller with the algorithm id) so that an unusable entry is reported as a
// package defect — see IsEntryError.
//
// It performs filesystem IO: call it outside s.mu and outside w.mu.
func (s *Supervisor) processConfig(algo PackageMeta, brokerSocks []string) (ProcessConfig, error) {
	entry, err := ResolveEntry(s.rt.PackageDir(algo.ID, algo.Version), algo.ID)
	if err != nil {
		return ProcessConfig{}, err
	}
	return ProcessConfig{
		AlgorithmID:       algo.ID,
		AlgorithmName:     algo.Name,
		ExecutablePath:    entry,
		BrokerSocks:       brokerSocks,
		EnvFile:           s.rt.EnvPath(algo.ID, algo.Version),
		ConfigJSON:        s.processConfigJSON(algo.ID),
		Logger:            s.logger,
		DisableMotionGate: algo.DisableMotionGate,
	}, nil
}

// algoConfigEnv is the host-environment key carrying a package's process-level
// configuration as inline JSON.
//
// It is deliberately the *only* source in this iteration: there is no
// algorithm-level configuration record in the database yet, and inventing one
// before the delivery channel existed would have meant shipping a schema with
// nothing to verify it against. Because the value reaches the package as argv it
// stays visible in `ps` — which is exactly why credentials must never go here.
const algoConfigEnv = "ZHULONG_ALGO_CONFIG"

// processConfigJSON resolves the inline JSON handed to `--config`. Invalid or
// non-object values are dropped with a warning instead of being forwarded: a
// typo in the host environment must fall back to the package defaults (one log
// line), not become an UNDEFINED behaviour inside a package we cannot inspect.
func (s *Supervisor) processConfigJSON(algoID string) string {
	raw := strings.TrimSpace(os.Getenv(algoConfigEnv))
	if raw == "" {
		return ""
	}
	// Decode into RawMessage values rather than `any`: the only question asked is
	// "is the top level a JSON object", and `null` must be rejected too — it
	// unmarshals into a nil map without an error.
	var object map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &object); err != nil || object == nil {
		s.logger.Warn("ignoring malformed process-level algorithm config",
			zap.String("algorithm_id", algoID),
			zap.String("env", algoConfigEnv),
			zap.String("reason", "not a JSON object"),
		)
		return ""
	}
	return raw
}

// IsEntryError reports whether err came from entry resolution, i.e. the package
// on disk cannot be executed at all. Callers must not retry such a failure: a
// missing or legacy entry does not heal by itself, and retrying produces a
// backoff storm that looks like a crash loop while the real cause is an
// obsolete package.
func IsEntryError(err error) bool {
	isMissing := errors.Is(err, ErrMissingEntry)
	isLegacy := errors.Is(err, ErrLegacyEntry)
	isInvalid := errors.Is(err, ErrInvalidEntry)
	return isMissing || isLegacy || isInvalid
}

// persistStatus records an algorithm's runtime status on a background path.
//
// A nil store is allowed (read-only hosts, unit tests) and a write failure is
// logged rather than returned: every caller is a goroutine with no receiver for
// the error. Synchronous paths (ResetAlgorithm, RestartAlgorithm) return the
// error to their caller instead.
func (s *Supervisor) persistStatus(
	ctx context.Context,
	algoID, status, action string,
) {
	if s.store == nil {
		return
	}
	if err := s.store.UpdateAlgorithmStatus(ctx, algoID, status); err != nil {
		s.logger.Error("failed to persist algorithm status",
			zap.String("id", algoID),
			zap.String("status", status),
			zap.String("action", action),
			zap.Error(err),
		)
	}
}

// watcherFor returns the registered watcher for an algorithm, or nil.
func (s *Supervisor) watcherFor(algoID string) *workerWatcher {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.watchers[algoID]
}

// retireWatcher removes w from the watcher registry if it is still the watcher
// registered for algoID, reporting whether it actually removed w.
//
// The return value is the guard for status writes: when a rollback or upgrade has
// already re-registered the same algorithm ID, the registered watcher is a
// different (live) process, so this caller must not touch the persisted status.
func (s *Supervisor) retireWatcher(algoID string, w *workerWatcher) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watchers[algoID] != w {
		return false
	}
	delete(s.watchers, algoID)
	return true
}

// register publishes w as the watcher for its algorithm, reporting false when a
// concurrent caller already owns the slot or the supervisor is shutting down.
func (s *Supervisor) register(w *workerWatcher) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if isChanClosed(s.stopCh) {
		return false
	}
	if _, exists := s.watchers[w.algo.ID]; exists {
		return false
	}
	s.watchers[w.algo.ID] = w
	return true
}

// StartAlgorithm spawns and watches a runner subprocess for an algorithm.
//
// Three phases, and the ordering is the point: a cheap existence check, then all
// IO (broker resolution, entry resolution, the spawn itself) outside every lock,
// then a single write-locked publication. Anything expensive inside the lock
// blocks GetStatus for the whole fleet.
func (s *Supervisor) StartAlgorithm(ctx context.Context, algo PackageMeta) error {
	if isChanClosed(s.stopCh) {
		return ErrSupervisorStopped
	}
	if s.watcherFor(algo.ID) != nil {
		return ErrAlgorithmAlreadyRunning
	}

	resolver := s.brokerResolver()
	brokerSocks, err := s.resolveBrokerSocks(ctx, resolver, algo.ID)
	if err != nil {
		return err
	}
	if isChanClosed(s.stopCh) {
		return ErrSupervisorStopped
	}
	if resolver != nil && len(brokerSocks) == 0 {
		return ErrNoBrokerSockets
	}

	return s.spawnWatcher(newWorkerWatcher(s, algo, brokerSocks))
}

// spawnWatcher resolves the package entry, spawns the child and registers w.
//
// It must be called without s.mu and without w.mu: both the entry resolution and
// the spawn do IO. The published status is RUNNING; callers that need a
// different pre-spawn status (rollback) set it before calling.
func (s *Supervisor) spawnWatcher(w *workerWatcher) error {
	if isChanClosed(s.stopCh) {
		return ErrSupervisorStopped
	}
	cfg, err := s.processConfig(w.algo, w.brokerSocks)
	if err != nil {
		return fmt.Errorf("resolve package entry for %q %q: %w", w.algo.ID, w.algo.Version, err)
	}

	// Cheap re-check before paying for a fork: if shutdown started or a
	// concurrent caller registered this ID while the entry was being resolved,
	// do not spawn a child that cannot be owned.
	if isChanClosed(s.stopCh) {
		return ErrSupervisorStopped
	}
	if s.watcherFor(w.algo.ID) != nil {
		return ErrAlgorithmAlreadyRunning
	}

	// 先把任务级配置灌进各流的 FrameBroker 缓存，再拉起子进程：新进程握手时立刻收到
	// 重放，不需要和首帧赛跑。放在 spawn 之前而不是进程起来之后，是因为「没有客户端在
	// 监听」的广播会打到 0 个连接，只能靠 Broker 侧缓存兜住。
	s.pushTaskConfigs(w.algo.ID)

	process := NewRunnerProcess(cfg)
	w.setProcess(process)
	if err := process.Start(); err != nil {
		w.setStatus(StatusCrashed)
		return fmt.Errorf("start package process: %w", err)
	}

	w.setStatus(StatusRunning)
	if !s.register(w) {
		s.abortSpawn(w)
		if isChanClosed(s.stopCh) {
			return ErrSupervisorStopped
		}
		return ErrAlgorithmAlreadyRunning
	}

	// 底库走不了 Broker 缓存那条路（FrameBroker 只重放任务级配置），只能由宿主在
	// 进程起来后反复推，直到有 runner 认领。放在注册之后：注册失败的分支已经 abort，
	// 不该再为一个不存在的 runner 拉起重试循环。
	s.triggerGallerySyncAsync()

	go w.superviseLoop()
	return nil
}

// abortSpawn reaps a child that lost the registration race. Leaving it running
// would mean an unsupervised process holding broker sockets that the winning
// watcher's restart could never bind again.
func (s *Supervisor) abortSpawn(w *workerWatcher) {
	process := w.currentProcess()
	if process == nil {
		return
	}
	if err := process.Stop(time.Second); err != nil {
		s.logger.Warn("failed to stop runner that lost the registration race",
			zap.String("id", w.algo.ID),
			zap.Error(err),
		)
	}
}

// StopAlgorithm gracefully stops an algorithm runner and ceases supervision.
func (s *Supervisor) StopAlgorithm(ctx context.Context, algoID string) error {
	w := s.watcherFor(algoID)
	if w == nil {
		return nil
	}

	stopErr := w.stopProcess(stopAlgorithmTimeout)

	// The watcher loop must be observed to finish before the registry entry is
	// dropped, but the wait is bounded by the caller's context: an HTTP request
	// that already gave up must not keep this goroutine parked.
	select {
	case <-w.doneCh:
	case <-ctx.Done():
		return fmt.Errorf("wait for algorithm %q to stop: %w", algoID, ctx.Err())
	}

	// The complement stop in startProcess runs after stopProcess has already
	// returned, so its failure cannot reach stopErr above. Reading it here — after
	// doneCh, i.e. after the only writer has finished — keeps "the child is still
	// running" from being reported as a clean stop. errors.Join(nil, nil) is nil,
	// so the common path stays nil.
	stopErr = errors.Join(stopErr, w.spawnedStopError())

	// Only persist DISABLED when this call actually retired its own watcher. If a
	// rollback/upgrade re-registered a live watcher under the same ID, the DB
	// must keep reflecting that running process.
	if s.retireWatcher(algoID, w) {
		s.persistStatus(
			ctx,
			algoID,
			StatusDisabled,
			"stop",
		)
	}
	return stopErr
}

// RestartAlgorithm stops the running algorithm instance (if active) and restarts it,
// re-resolving broker paths for newly added or removed tasks.
//
// ⚠️ 重启是「同版本换订阅集」，不是停用：DB 中的状态必须保持 ACTIVE。
// StopAlgorithm 会把状态写成 DISABLED，因此这里在重新拉起后要写回 ACTIVE；
// 重启失败时同样要写回，否则一次失败的任务变更会静默停用该算法包。
func (s *Supervisor) RestartAlgorithm(ctx context.Context, algoID string) error {
	status := s.GetStatus(algoID)
	wasActive := status == StatusRunning || status == StatusStarting
	if wasActive {
		if err := s.StopAlgorithm(ctx, algoID); err != nil {
			return fmt.Errorf("stop algorithm for restart: %w", err)
		}
	}
	if s.store == nil {
		return errNoLifecycleStore
	}
	algo, err := s.store.GetAlgorithmPackage(ctx, algoID)
	if err != nil {
		return fmt.Errorf("get algorithm for restart: %w", err)
	}

	// ErrNoBrokerSockets is not a failure here: every task was removed or
	// disabled, so the runner retires to standby and the package stays ACTIVE.
	startErr := s.StartAlgorithm(ctx, algo)
	if startErr != nil && !errors.Is(startErr, ErrNoBrokerSockets) {
		return startErr
	}

	// StopAlgorithm wrote DISABLED above; both the standby and the restarted case
	// must end up ACTIVE again.
	if wasActive {
		if err := s.store.UpdateAlgorithmStatus(ctx, algoID, StatusActive); err != nil {
			return fmt.Errorf("restore algorithm status after restart: %w", err)
		}
	}
	return nil
}

// UpgradeAlgorithm gracefully transitions from an old version to a new version with rollback observation.
func (s *Supervisor) UpgradeAlgorithm(ctx context.Context, newAlgo PackageMeta, oldAlgo PackageMeta) error {
	if err := s.stopForUpgrade(ctx, oldAlgo.ID); err != nil {
		return err
	}

	// 锁外解析新版本的 broker 路径（resolver 会做 DB/订阅 IO）。
	resolver := s.brokerResolver()
	brokerSocks, err := s.resolveBrokerSocks(ctx, resolver, newAlgo.ID)
	if err != nil {
		// 解析失败时不启动新版本，直接回滚到旧版本。
		s.logger.Warn("failed to resolve broker paths for new version, attempting immediate rollback",
			zap.String("algorithm", newAlgo.ID),
			zap.Error(err),
		)
		return s.rollbackToOld(ctx, oldAlgo)
	}
	if resolver != nil && len(brokerSocks) == 0 {
		// 新版本无活跃任务，平滑进入待命态，无需拉起子进程
		return nil
	}

	w := newWorkerWatcher(s, newAlgo, brokerSocks)
	w.withRollbackGuard(RollbackGuardOptions{
		PackageID:       newAlgo.ID,
		NewVersion:      newAlgo.Version,
		PreviousVersion: oldAlgo.Version,
		GuardWindow:     s.opts.RollbackGuardWindow,
		Logger:          s.logger,
	})

	startErr := s.spawnWatcher(w)
	if startErr == nil {
		return nil
	}
	if errors.Is(startErr, ErrAlgorithmAlreadyRunning) {
		// 解析期间已有并发调用为同一 ID 注册了活跃 watcher：不覆盖它。
		return startErr
	}
	// 新版本启动即失败：立即回滚。
	s.logger.Warn("new algorithm failed to start, attempting immediate rollback",
		zap.String("algorithm", newAlgo.ID),
		zap.Error(startErr),
	)
	return s.rollbackToOld(ctx, oldAlgo)
}

// stopForUpgrade detaches and stops the old watcher.
//
// The watcher is removed from the registry before it is stopped, so a concurrent
// StartAlgorithm sees "no watcher" instead of a half-stopped one, and the stop
// itself happens outside s.mu.
func (s *Supervisor) stopForUpgrade(ctx context.Context, algoID string) error {
	s.mu.Lock()
	oldWatcher, exists := s.watchers[algoID]
	if exists {
		delete(s.watchers, algoID)
	}
	s.mu.Unlock()

	if !exists {
		return nil
	}

	stopErr := oldWatcher.stopProcess(stopAlgorithmTimeout)
	select {
	case <-oldWatcher.doneCh:
	case <-ctx.Done():
		return fmt.Errorf("wait for algorithm %q to stop: %w", algoID, ctx.Err())
	}
	if stopErr != nil {
		s.logger.Warn("failed to stop old algorithm process during upgrade",
			zap.String("id", algoID),
			zap.Error(stopErr),
		)
	}
	return nil
}

// rollbackToOld restores the previous version after a failed upgrade.
//
// Both IO steps (broker resolution, entry resolution + spawn) run outside s.mu;
// only the registration takes the write lock.
func (s *Supervisor) rollbackToOld(ctx context.Context, oldAlgo PackageMeta) error {
	brokerSocks, err := s.resolveBrokerSocks(ctx, s.brokerResolver(), oldAlgo.ID)
	if err != nil {
		// 回滚目标同样解析不出 broker 路径：不启动半瘫的回滚进程，向上报错。
		return fmt.Errorf("resolve broker paths for rollback target %q: %w", oldAlgo.ID, err)
	}

	w := newWorkerWatcher(s, oldAlgo, brokerSocks)
	w.setStatus(StatusRollingBack)

	if startErr := s.spawnWatcher(w); startErr != nil {
		if errors.Is(startErr, ErrAlgorithmAlreadyRunning) {
			return startErr
		}
		// The rollback target itself cannot run: the package is definitively
		// broken, so record CRASH_LOOP instead of leaving a stale ACTIVE status.
		w.setStatus(StatusCrashLoop)
		s.persistStatus(
			ctx,
			oldAlgo.ID,
			StatusCrashLoop,
			"rollback_start_failure",
		)
		return fmt.Errorf("rollback failed: %w", startErr)
	}

	if s.store == nil {
		return nil
	}
	if err := s.store.RollbackAlgorithmVersion(
		ctx,
		oldAlgo.ID,
		oldAlgo.Version,
		oldAlgo.PreviousVersion,
	); err != nil {
		s.logger.Error("failed to persist rolled back algorithm version to db",
			zap.String("id", oldAlgo.ID),
			zap.String("version", oldAlgo.Version),
			zap.Error(err),
		)
	}
	return nil
}

// ResetAlgorithm clears the circuit breaker for an algorithm in CRASH_LOOP.
func (s *Supervisor) ResetAlgorithm(ctx context.Context, algoID string) error {
	w := s.watcherFor(algoID)
	if w == nil {
		return s.resetFromStore(ctx, algoID)
	}

	if w.currentStatus() != StatusCrashLoop {
		return ErrAlgorithmNotInCrashLoop
	}

	select {
	case <-w.doneCh:
	case <-ctx.Done():
		return fmt.Errorf("wait for algorithm %q to stop: %w", algoID, ctx.Err())
	}

	s.retireWatcher(algoID, w)
	if s.store == nil {
		return nil
	}
	if err := s.store.UpdateAlgorithmStatus(ctx, algoID, StatusDisabled); err != nil {
		return fmt.Errorf("persist disabled status for reset: %w", err)
	}
	return nil
}

// resetFromStore clears a persisted CRASH_LOOP that has no live watcher, e.g. the
// host restarted while the package was broken.
func (s *Supervisor) resetFromStore(ctx context.Context, algoID string) error {
	if s.store == nil {
		return nil
	}
	algo, err := s.store.GetAlgorithmPackage(ctx, algoID)
	if err != nil {
		return err
	}
	switch algo.Status {
	case StatusDisabled:
		return nil
	case StatusCrashLoop:
		return s.store.UpdateAlgorithmStatus(ctx, algoID, StatusDisabled)
	default:
		return ErrAlgorithmNotInCrashLoop
	}
}

// GetStatus returns the current runtime status of an algorithm.
func (s *Supervisor) GetStatus(algoID string) string {
	w := s.watcherFor(algoID)
	if w == nil {
		return StatusDisabled
	}
	return w.currentStatus()
}

// SummaryCounts returns the number of active (running/starting/rolling-back) and
// failed (crashed/crash-loop) runner watchers currently tracked in memory.
func (s *Supervisor) SummaryCounts() (active, failed int) {
	if s == nil {
		return 0, 0
	}
	s.mu.RLock()
	watchers := make([]*workerWatcher, 0, len(s.watchers))
	for _, w := range s.watchers {
		watchers = append(watchers, w)
	}
	s.mu.RUnlock()

	for _, w := range watchers {
		switch w.currentStatus() {
		case StatusRunning, StatusStarting, StatusRollingBack:
			active++
		case StatusCrashed, StatusCrashLoop:
			failed++
		}
	}
	return active, failed
}

// StopAll stops all managed processes gracefully on application shutdown.
func (s *Supervisor) StopAll(timeout time.Duration) {
	s.stopOnce.Do(func() { close(s.stopCh) })
	s.stopGalleryReconcile()

	s.mu.Lock()
	watchers := make([]*workerWatcher, 0, len(s.watchers))
	for _, w := range s.watchers {
		watchers = append(watchers, w)
	}
	s.watchers = make(map[string]*workerWatcher)
	s.mu.Unlock()

	var wg sync.WaitGroup
	for _, w := range watchers {
		wg.Add(1)
		go func(watcher *workerWatcher) {
			defer wg.Done()
			if stopErr := watcher.stopProcess(timeout); stopErr != nil {
				s.logger.Warn("failed to stop worker process on shutdown",
					zap.String("id", watcher.algo.ID),
					zap.Error(stopErr),
				)
			}
			// One-shot wait, not a loop, so time.After is safe here: it bounds the
			// watcher loop's own exit and reports if it never happens.
			select {
			case <-watcher.doneCh:
			case <-time.After(timeout):
				s.logger.Error("worker watcher did not finish after shutdown timeout",
					zap.String("id", watcher.algo.ID),
				)
			}
		}(w)
	}
	wg.Wait()
}
