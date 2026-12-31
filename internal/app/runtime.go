package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"syscall"

	"github.com/nikonikowuw/Zhulong/internal/nativelog"
	"go.uber.org/zap"
)

// regionConfigReloader is the narrow view of the region config cache that the startup
// sequence needs. Depending on the interface rather than the concrete cache keeps
// lifecycleRuntime decoupled from the task domain's implementation.
type regionConfigReloader interface {
	Reload(ctx context.Context) error
}

// clipPolicyReloader is the narrow view of the clip policy cache needed at startup.
type clipPolicyReloader interface {
	Reload(ctx context.Context) error
}

type databaseLifecycle interface {
	OpenAndMigrate(context.Context) error
	Close() error
}

type engineLifecycle interface {
	Start() error
	Close() error
}

type nativeLogEngineLifecycle interface {
	SetNativeLogSink(*nativelog.Queue) error
	Stop() error
	CloseNativeLogSink() error
}

type cameraLifecycle interface {
	InitCipher(context.Context) error
	Start(context.Context) error
	Stop()
}

// gb28181Lifecycle is a degradable subsystem: its Start failure must not abort the
// boot, because the web console is the only way to fix a bad stored config.
// Stop runs before camera so in-flight SIP dialogs release their media leases
// while the camera/engine side is still alive.
type gb28181Lifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type auditLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type networkLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type apiTokenLifecycle interface {
	Close() error
}

type alertPushLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type systemTimeLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type systemInfoLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type storageLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type fileStoreLifecycle interface {
	Close() error
}

type remoteStoreSyncer interface {
	SyncStore(context.Context) error
}

type pendingUploadRecoverer interface {
	RecoverPendingUploads(context.Context) error
}

type algorithmLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type personLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type asyncJobLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type recordLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

type spatialLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

// snapshotLifecycle 管理抓拍写盘 worker 的起停。
//
// ⚠️ 必须在 record 之前启动、在 record 之后停止：
// record 的 Stop 之后不再有新的抓拍任务入队，
// 但队列里已接收的任务仍需被执行完，
// 否则这些记录会留下指向不存在文件的路径。
type snapshotLifecycle interface {
	Start()
	Stop()
}

// recordingLifecycle manages the event-clip service (startup repair, poll loop, cleanup).
//
// Starts before record so triggers work immediately; stops after camera (which flushes
// native clips) and record/snapshot, before native.Close and storage.Stop.
type recordingLifecycle interface {
	Start(context.Context) error
	Stop(context.Context) error
}

// scheduleWorkerLifecycle is the task scheduler loop. It must run after the
// database is open and the algorithm service is up (its first tick reads tasks
// and broadcasts schedule changes), and stop before the algorithm service and
// SQLite go away. The worker reports no start error today; a future error-returning
// implementation should be treated as a degradable subsystem by Start.
type scheduleWorkerLifecycle interface {
	Start()
	Stop()
}

type lifecycleRuntime struct {
	database    databaseLifecycle
	native      engineLifecycle
	nativeLog   *nativelog.Queue
	camera      cameraLifecycle
	gb28181     gb28181Lifecycle
	audit       auditLifecycle
	network     networkLifecycle
	systemTime  systemTimeLifecycle
	systemInfo  systemInfoLifecycle
	storage     storageLifecycle
	fileStore   fileStoreLifecycle
	algorithm   algorithmLifecycle
	person      personLifecycle
	asyncJobs   asyncJobLifecycle
	record      recordLifecycle
	snapshot    snapshotLifecycle
	recording   recordingLifecycle
	spatial     spatialLifecycle
	alertPush   alertPushLifecycle
	apiToken    apiTokenLifecycle
	taskWorker  scheduleWorkerLifecycle
	configCache regionConfigReloader
	clipPolicy  clipPolicyReloader
	server      *http.Server
	logger      *zap.Logger
	config      Config
	logLevel    zap.AtomicLevel
	logPressure *logPressure
	logSink     loggerOutput
	levelReload *logLevelReloader
	listen      func(string, string) (net.Listener, error)
	shutdown    func(context.Context) error

	listener            net.Listener
	serveDone           chan error
	recordCancel        context.CancelFunc
	databaseReady       bool
	nativeReady         bool
	nativeLogReady      bool
	nativeLogRegistered bool
	cameraReady         bool
	gb28181Ready        bool
	auditReady          bool
	networkReady        bool
	systemTimeReady     bool
	systemInfoReady     bool
	storageReady        bool
	fileStoreReady      bool
	algorithmReady      bool
	personReady         bool
	asyncJobsReady      bool
	recordReady         bool
	snapshotReady       bool
	recordingReady      bool
	spatialReady        bool
	alertPushReady      bool
	taskWorkerReady     bool
	httpReady           bool
	loggerSynced        bool
	startAttempted      bool
	// degraded lists the subsystems whose Start failed without aborting the boot,
	// so the startup summary can name them instead of scattering the fact across
	// one warning per subsystem.
	degraded []string
}

type runtimeParams struct {
	Database    databaseLifecycle
	Native      engineLifecycle
	NativeLog   *nativelog.Queue
	Camera      cameraLifecycle
	GB28181     gb28181Lifecycle
	Audit       auditLifecycle
	Network     networkLifecycle
	SystemTime  systemTimeLifecycle
	SystemInfo  systemInfoLifecycle
	Storage     storageLifecycle
	FileStore   fileStoreLifecycle
	Algorithm   algorithmLifecycle
	Person      personLifecycle
	AsyncJobs   asyncJobLifecycle
	Record      recordLifecycle
	Snapshot    snapshotLifecycle
	Recording   recordingLifecycle
	Spatial     spatialLifecycle
	AlertPush   alertPushLifecycle
	APIToken    apiTokenLifecycle
	TaskWorker  scheduleWorkerLifecycle
	ConfigCache regionConfigReloader
	ClipPolicy  clipPolicyReloader
	Server      *http.Server
	Logger      *zap.Logger
	Config      Config
	LogLevel    zap.AtomicLevel
	LogPressure *logPressure
	LogSink     loggerOutput
}

func newLifecycleRuntime(p runtimeParams) *lifecycleRuntime {
	var shutdown func(context.Context) error
	if p.Server != nil {
		shutdown = p.Server.Shutdown
	}
	return &lifecycleRuntime{
		database:    p.Database,
		native:      p.Native,
		nativeLog:   p.NativeLog,
		camera:      p.Camera,
		gb28181:     p.GB28181,
		audit:       p.Audit,
		network:     p.Network,
		systemTime:  p.SystemTime,
		systemInfo:  p.SystemInfo,
		storage:     p.Storage,
		fileStore:   p.FileStore,
		algorithm:   p.Algorithm,
		person:      p.Person,
		asyncJobs:   p.AsyncJobs,
		record:      p.Record,
		snapshot:    p.Snapshot,
		recording:   p.Recording,
		spatial:     p.Spatial,
		alertPush:   p.AlertPush,
		apiToken:    p.APIToken,
		taskWorker:  p.TaskWorker,
		configCache: p.ConfigCache,
		clipPolicy:  p.ClipPolicy,
		server:      p.Server,
		logger:      p.Logger,
		config:      p.Config,
		logLevel:    p.LogLevel,
		logPressure: p.LogPressure,
		logSink:     p.LogSink,
		listen:      net.Listen,
		shutdown:    shutdown,
	}
}

func (r *lifecycleRuntime) Start(ctx context.Context) error {
	if r.startAttempted {
		return errors.New("application is already started")
	}
	r.startAttempted = true

	if r.logSink != nil {
		if err := r.logSink.Prepare(); err != nil {
			return r.failStart(fmt.Errorf("prepare application log sink: %w", err))
		}
		// A file destination that could not be opened degrades to stderr instead of
		// aborting the boot (see resilientSink), so the failure has to be reported
		// here or it disappears. Health is cheap by contract: it must not touch the
		// file, or /health would inherit the disk's latency.
		if sinkErr, dropped := r.logSink.Health(); sinkErr != nil || dropped > 0 {
			r.degradedStart("logging", sinkErr)
		}
	}
	if err := r.database.OpenAndMigrate(ctx); err != nil {
		startupErr := fmt.Errorf("open database and apply migrations: %w", err)
		return r.failStart(startupErr, r.database.Close())
	}
	r.databaseReady = true

	if r.configCache != nil {
		if err := r.configCache.Reload(ctx); err != nil {
			r.degradedStart("region_config_cache", err)
		}
	}
	if r.clipPolicy != nil {
		if err := r.clipPolicy.Reload(ctx); err != nil {
			r.degradedStart("clip_policy_cache", err)
		}
	}

	if r.audit != nil {
		if err := r.audit.Start(ctx); err != nil {
			startupErr := fmt.Errorf("start audit service: %w", err)
			return r.failStart(startupErr, r.closeDatabase(ctx))
		}
		r.auditReady = true
	}

	// The remaining domains are optional at runtime: a failure downgrades the host
	// instead of aborting the boot, because a broken algorithm supervisor must not
	// cost the operator the whole web console.
	//
	// ready is set even when Start failed, on purpose: ready means "Stop must run",
	// not "started cleanly". A subsystem that failed half way still owns a worker,
	// a file handle or a socket, and only its own Stop releases them.
	if r.network != nil {
		if err := r.network.Start(ctx); err != nil {
			r.degradedStart("network", err)
		}
		r.networkReady = true
	}

	if r.systemTime != nil {
		if err := r.systemTime.Start(ctx); err != nil {
			r.degradedStart("system_time", err)
		}
		r.systemTimeReady = true
	}

	if r.systemInfo != nil {
		if err := r.systemInfo.Start(ctx); err != nil {
			r.degradedStart("system_info", err)
		}
		r.systemInfoReady = true
	}

	if r.fileStore != nil {
		r.fileStoreReady = true
	}

	if r.storage != nil {
		// Registered before Start so a first probe that already finds the disk full
		// still reaches the logger.
		if observer, ok := r.storage.(writeStateObserver); ok {
			observer.RegisterWriteObserver(r.applyStorageWriteState)
		}
		if err := r.storage.Start(ctx); err != nil {
			r.degradedStart("storage", err)
		}
		r.storageReady = true
	}

	if r.person != nil {
		if err := r.person.Start(ctx); err != nil {
			r.degradedStart("person", err)
		}
		r.personReady = true
	}

	// The job queue starts after person: its handlers are registered at graph
	// construction, and person's Start sweeps stale staging directories that a
	// running worker would otherwise race. Any failure is degraded, not fatal —
	// the console must still come up so the operator can see what is stuck.
	if r.asyncJobs != nil {
		if err := r.asyncJobs.Start(ctx); err != nil {
			r.degradedStart("async_jobs", err)
		}
		r.asyncJobsReady = true
	}

	// 底图目录的创建属于 spatial 的启动职责（构造函数保持纯粹）。
	// 失败降级而不是阻断：控制台仍要能起来，
	// 上传与读图会各自返回 5xx 而不是整机不可用。
	if r.spatial != nil {
		if err := r.spatial.Start(ctx); err != nil {
			r.degradedStart("spatial", err)
		}
		r.spatialReady = true
	}

	// 抓拍 worker 必须先于 record 启动：
	// record 在 Start 之后就可能开始接收 AI 结果并登记抓拍任务，
	// worker 未就绪会让队列迅速积满并持续丢弃。
	if r.recording != nil {
		if err := r.recording.Start(ctx); err != nil {
			r.degradedStart("recording", err)
		}
		r.recordingReady = true
	}

	if r.snapshot != nil {
		r.snapshot.Start()
		r.snapshotReady = true
	}

	if r.record != nil {
		recordCtx, cancel := context.WithCancel(context.Background())
		r.recordCancel = cancel
		if err := r.record.Start(recordCtx); err != nil {
			r.degradedStart("record", err)
		}
		r.recordReady = true
	}

	if r.nativeLog != nil {
		if err := r.nativeLog.Start(); err != nil {
			return r.failStart(fmt.Errorf("start native log queue: %w", err), r.rollback(ctx)...)
		}
		r.nativeLogReady = true
		logEngine, ok := r.native.(nativeLogEngineLifecycle)
		if !ok {
			return r.failStart(
				errors.New("native engine does not support log callback lifecycle"),
				r.rollback(ctx)...,
			)
		}
		if err := logEngine.SetNativeLogSink(r.nativeLog); err != nil {
			return r.failStart(fmt.Errorf("register native log callback: %w", err), r.rollback(ctx)...)
		}
		r.nativeLogRegistered = true
	}

	if err := r.native.Start(); err != nil {
		return r.failStart(fmt.Errorf("start native engine: %w", err), r.rollback(ctx)...)
	}
	r.nativeReady = true

	if r.camera != nil {
		if err := r.camera.InitCipher(ctx); err != nil {
			return r.failStart(fmt.Errorf("initialize camera cipher: %w", err), r.rollback(ctx)...)
		}
		if syncer, ok := r.storage.(remoteStoreSyncer); ok {
			if err := syncer.SyncStore(ctx); err != nil {
				r.degradedStart("storage_remote", err)
			} else if rec, ok := r.recording.(pendingUploadRecoverer); ok {
				if recErr := rec.RecoverPendingUploads(ctx); recErr != nil {
					r.degradedStart("recording_recovery", recErr)
				}
			}
		}
		if err := r.camera.Start(ctx); err != nil {
			return r.failStart(fmt.Errorf("start camera scheduler: %w", err), r.rollback(ctx)...)
		}
		r.cameraReady = true
	}

	// GB28181 接入属于可降级子系统：
	// 配置无效或 listener bind 失败时只记录降级，
	// 不能连带整个 Web 管理面起不来（现场只能通过 UI 修改该配置）。
	// ready 置位表示「必须执行 Stop」，不是「启动成功」。
	if r.gb28181 != nil {
		if err := r.gb28181.Start(ctx); err != nil {
			r.degradedStart("gb28181", err)
		}
		r.gb28181Ready = true
	}

	if r.alertPush != nil {
		if err := r.alertPush.Start(ctx); err != nil {
			r.degradedStart("alertpush", err)
		}
		r.alertPushReady = true
	}

	// 算法管理必须在 native 引擎启动与 camera 初始化之后启动：
	// 这样开机自动拉起 active 算法时，能够成功解密 URI
	// 并通过 Engine.AcquireStream 建立 AI 物理流。
	if r.algorithm != nil {
		if err := r.algorithm.Start(ctx); err != nil {
			r.degradedStart("algorithm", err)
		}
		r.algorithmReady = true
	}

	// The schedule worker used to start from an Fx hook that raced the SQLite
	// migration. Starting it here, after the database and algorithm service are
	// up, makes its first tick observe a fully constructed host.
	if r.taskWorker != nil {
		r.taskWorker.Start()
		r.taskWorkerReady = true
	}

	tlsConfig, err := BuildTLSConfig(r.config)
	if err != nil {
		return r.failStart(fmt.Errorf("configure TLS listener: %w", err), r.rollback(ctx)...)
	}

	listener, err := r.listen("tcp", r.server.Addr)
	if err != nil {
		return r.failStart(fmt.Errorf("listen on %s: %w", r.server.Addr, err), r.rollback(ctx)...)
	}
	if tlsConfig != nil {
		listener = tls.NewListener(listener, tlsConfig)
	}
	r.listener = listener
	r.serveDone = make(chan error, 1)
	go func() {
		serveErr := r.server.Serve(listener)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			r.logger.Error("HTTP server stopped unexpectedly", zap.Error(serveErr))
		}
		r.serveDone <- serveErr
		close(r.serveDone)
	}()
	r.httpReady = true
	if r.config.ConfigPath != "" {
		r.levelReload = newLogLevelReloader(r.config.ConfigPath, r.config, r.logLevel, r.logger)
		r.levelReload.Start()
	}
	if tlsConfig != nil {
		r.logger.Info(
			"HTTPS (TLS) server started",
			zap.String("address", listener.Addr().String()),
			zap.String("tls_mode", r.config.TLSMode),
		)
	} else {
		r.logger.Info("HTTP server started", zap.String("address", listener.Addr().String()))
	}
	// One aggregated line, because the per-subsystem warnings above are easy to
	// lose in a long boot log and nothing else reports a degraded host at boot:
	// /health names a degraded logger in its components map, but its status stays
	// database + engine readiness so an unwritable log file cannot pull a working
	// NVR out of rotation.
	if len(r.degraded) > 0 {
		r.logger.Warn("host started with degraded subsystems; see the warnings above",
			zap.Strings("subsystems", r.degraded))
	}
	return nil
}

// stopSequence is the single authoritative teardown order. Both Stop and the
// startup rollback walk this one list, so the two paths cannot drift apart:
// keeping two hand-maintained copies used to give a failed startup a different
// order than a clean shutdown.
//
// The relative order is the contract in backend/host-runtime-contract.md §3: camera
// before algorithm before native.Close, and record before the snapshot worker
// drains before storage loses the media root. camera must precede native.Close
// in particular because StreamHub.Close releases engine.AIResultSubscription
// handles, which are backed by native state.
//
// Every close* self-checks its readiness flag, so walking the whole sequence is
// equivalent to truncating it at the failure point and never closes twice.
func (r *lifecycleRuntime) stopSequence() []func(context.Context) error {
	return []func(context.Context) error{
		// The schedule worker reads tasks and broadcasts to the algorithm service;
		// its clip-policy listener can also call StreamHub.RefreshRecorders. Quiesce
		// it before camera (StreamHub), algorithm and SQLite are torn down.
		r.closeTaskWorker,
		// GB28181 before camera: stop SIP ingress and release media leases while
		// camera and the native engine are still alive to serve the teardown.
		r.closeGB28181,
		r.closeCamera,
		// The job worker can call into person and the native engine; it must be
		// quiesced before either is torn down.
		r.closeAsyncJobs,
		r.closeAlgorithm,
		r.closePerson,
		r.closeSpatial,
		r.closeAlertPush,
		r.closeRecordAndSnapshot,
		r.closeRecording,
		r.closeStorage,
		r.closeFileStore,
		r.closeSystemInfo,
		r.closeSystemTime,
		r.closeNetwork,
		r.closeAudit,
		r.closeAPIToken,
		r.closeNative,
		r.closeDatabase,
	}
}

// rollback releases whatever a failed Start acquired, in stop order.
func (r *lifecycleRuntime) rollback(ctx context.Context) []error {
	var rollbackErrors []error
	for _, stop := range r.stopSequence() {
		if err := stop(ctx); err != nil {
			rollbackErrors = append(rollbackErrors, err)
		}
	}
	return rollbackErrors
}

// degradedStart records an optional subsystem that failed to start. The host
// keeps running, but the failure must stay visible: it goes into the one-line
// startup summary and is logged with the cause at the moment it happens.
func (r *lifecycleRuntime) degradedStart(subsystem string, startErr error) {
	r.degraded = append(r.degraded, subsystem)
	r.logger.Warn("subsystem failed to start; host continues degraded",
		zap.String("subsystem", subsystem), zap.Error(startErr))
}

func (r *lifecycleRuntime) failStart(startupErr error, cleanup ...error) error {
	if r.nativeReady || r.nativeLogRegistered || r.nativeLogReady {
		cleanup = append(
			cleanup,
			errors.New("native logging may still be active; application logger retained"),
		)
	} else {
		cleanup = append(cleanup, r.syncLogger(), r.closeLogSink())
	}
	allErrors := append([]error{startupErr}, cleanup...)
	return errors.Join(allErrors...)
}

// writeStateObserver is implemented by the storage lifecycle when the emergency
// gate can report filesystem write-block transitions. It is optional so the host
// does not require a storage domain to exist.
type writeStateObserver interface {
	RegisterWriteObserver(func(blocked bool))
}

// applyStorageWriteState sheds log volume while the media filesystem is in an
// emergency write stop. The gate has already refused new recording and snapshot
// files at that point; continuing to write Debug/Info records into the same
// budget would undercut the gate it is reacting to.
//
// Only the edges are reported: Evaluate runs on every storage tick, and a record
// per tick would itself be the volume this method exists to remove.
func (r *lifecycleRuntime) applyStorageWriteState(blocked bool) {
	if r.logPressure == nil || !r.logPressure.SetPressure(blocked) {
		return
	}
	if blocked {
		r.logger.Warn("storage writes blocked; run log volume reduced to warn and above")
		return
	}
	r.logger.Info("storage writes resumed; run log volume restored")
}

func (r *lifecycleRuntime) closeLogSink() error {
	if r.logSink == nil {
		return nil
	}
	sink := r.logSink
	r.logSink = nil
	closeErr := sink.Close()
	// A degraded logger is reported, not fatal. The cause already reached the startup
	// summary and /health; returning it here as well would turn a host that kept
	// recording video into a failed unit for its service manager, and systemd would
	// answer that with a restart loop.
	if sinkErr, lost := sink.Health(); sinkErr != nil || lost > 0 {
		r.logger.Warn("application log sink was degraded",
			zap.Uint64("dropped_records", lost),
			zap.Error(sinkErr),
		)
	}
	if closeErr != nil {
		return fmt.Errorf("close application log sink: %w", closeErr)
	}
	return nil
}

func (r *lifecycleRuntime) Stop(ctx context.Context) error {
	var stopErrors []error
	if r.levelReload != nil {
		r.levelReload.Stop()
		r.levelReload = nil
	}

	if r.httpReady {
		if err := r.shutdown(ctx); err != nil {
			stopErrors = append(stopErrors, fmt.Errorf("shut down HTTP server: %w", err))
			if closeErr := r.server.Close(); closeErr != nil {
				stopErrors = append(stopErrors, fmt.Errorf("force close HTTP server: %w", closeErr))
			}
		}
		select {
		case serveErr := <-r.serveDone:
			if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				stopErrors = append(stopErrors, fmt.Errorf("HTTP server: %w", serveErr))
			}
		case <-ctx.Done():
			if closeErr := r.server.Close(); closeErr != nil {
				stopErrors = append(stopErrors, fmt.Errorf("force close HTTP server: %w", closeErr))
			}
		}
		r.httpReady = false
		r.listener = nil
	}

	for _, stop := range r.stopSequence() {
		if err := stop(ctx); err != nil {
			stopErrors = append(stopErrors, err)
		}
	}
	if r.nativeReady || r.nativeLogRegistered || r.nativeLogReady {
		stopErrors = append(
			stopErrors,
			errors.New("native logging may still be active; application logger retained"),
		)
	} else {
		if err := r.syncLogger(); err != nil {
			stopErrors = append(stopErrors, err)
		}
		if err := r.closeLogSink(); err != nil {
			stopErrors = append(stopErrors, err)
		}
	}
	return errors.Join(stopErrors...)
}

// closeCamera stops the health scheduler and the StreamHub. It runs before
// closeAlgorithm per backend/host-runtime-contract.md §3.
func (r *lifecycleRuntime) closeGB28181(ctx context.Context) error {
	if !r.gb28181Ready {
		return nil
	}
	r.gb28181Ready = false
	if r.gb28181 == nil {
		return nil
	}
	return r.gb28181.Stop(ctx)
}

func (r *lifecycleRuntime) closeCamera(context.Context) error {
	if !r.cameraReady {
		return nil
	}
	r.cameraReady = false
	if r.camera != nil {
		r.camera.Stop()
	}
	return nil
}

func (r *lifecycleRuntime) closeNetwork(ctx context.Context) error {
	if !r.networkReady {
		return nil
	}
	r.networkReady = false
	if r.network != nil {
		if err := r.network.Stop(ctx); err != nil {
			return fmt.Errorf("stop network service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeStorage(ctx context.Context) error {
	if !r.storageReady {
		return nil
	}
	r.storageReady = false
	if r.storage != nil {
		if err := r.storage.Stop(ctx); err != nil {
			return fmt.Errorf("stop storage service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeFileStore(context.Context) error {
	if !r.fileStoreReady {
		return nil
	}
	r.fileStoreReady = false
	if r.fileStore != nil {
		if err := r.fileStore.Close(); err != nil {
			return fmt.Errorf("close filestore manager: %w", err)
		}
	}
	return nil
}

// closeTaskWorker stops the periodic schedule evaluator before the algorithm
// service and database are torn down. Start reports no error, so neither does Stop
// beyond the readiness bookkeeping.
func (r *lifecycleRuntime) closeTaskWorker(context.Context) error {
	if !r.taskWorkerReady {
		return nil
	}
	r.taskWorkerReady = false
	if r.taskWorker != nil {
		r.taskWorker.Stop()
	}
	return nil
}

func (r *lifecycleRuntime) closeAlgorithm(ctx context.Context) error {
	if !r.algorithmReady {
		return nil
	}
	r.algorithmReady = false
	if r.algorithm != nil {
		if err := r.algorithm.Stop(ctx); err != nil {
			return fmt.Errorf("stop algorithm service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeSpatial(ctx context.Context) error {
	if !r.spatialReady {
		return nil
	}
	r.spatialReady = false
	if r.spatial != nil {
		if err := r.spatial.Stop(ctx); err != nil {
			return fmt.Errorf("stop spatial service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeAlertPush(ctx context.Context) error {
	if !r.alertPushReady {
		return nil
	}
	r.alertPushReady = false
	if r.alertPush != nil {
		if err := r.alertPush.Stop(ctx); err != nil {
			return fmt.Errorf("stop alert push dispatcher: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closePerson(ctx context.Context) error {
	if !r.personReady {
		return nil
	}
	r.personReady = false
	if r.person != nil {
		if err := r.person.Stop(ctx); err != nil {
			return fmt.Errorf("stop person service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeAsyncJobs(ctx context.Context) error {
	if !r.asyncJobsReady {
		return nil
	}
	r.asyncJobsReady = false
	if r.asyncJobs != nil {
		if err := r.asyncJobs.Stop(ctx); err != nil {
			return fmt.Errorf("stop async job service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeRecord(ctx context.Context) error {
	if r.recordCancel != nil {
		r.recordCancel()
		r.recordCancel = nil
	}
	if !r.recordReady {
		return nil
	}
	r.recordReady = false
	if r.record != nil {
		if err := r.record.Stop(ctx); err != nil {
			return fmt.Errorf("stop record service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeRecordAndSnapshot(ctx context.Context) error {
	err := r.closeRecord(ctx)
	r.closeSnapshot()
	return err
}

// closeSnapshot 在 record 之后停止抓拍 worker，把已入队的写盘任务做完。
func (r *lifecycleRuntime) closeSnapshot() {
	if !r.snapshotReady {
		return
	}
	r.snapshotReady = false
	if r.snapshot != nil {
		r.snapshot.Stop()
	}
}

func (r *lifecycleRuntime) closeRecording(ctx context.Context) error {
	if !r.recordingReady {
		return nil
	}
	r.recordingReady = false
	if r.recording != nil {
		if err := r.recording.Stop(ctx); err != nil {
			return fmt.Errorf("stop recording service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeSystemInfo(ctx context.Context) error {
	if !r.systemInfoReady {
		return nil
	}
	r.systemInfoReady = false
	if r.systemInfo != nil {
		if err := r.systemInfo.Stop(ctx); err != nil {
			return fmt.Errorf("stop system info service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeSystemTime(ctx context.Context) error {
	if !r.systemTimeReady {
		return nil
	}
	r.systemTimeReady = false
	if r.systemTime != nil {
		if err := r.systemTime.Stop(ctx); err != nil {
			return fmt.Errorf("stop system time service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeAudit(ctx context.Context) error {
	if !r.auditReady {
		return nil
	}
	r.auditReady = false
	if r.audit != nil {
		if err := r.audit.Stop(ctx); err != nil {
			return fmt.Errorf("stop audit service: %w", err)
		}
	}
	return nil
}

func (r *lifecycleRuntime) closeAPIToken(context.Context) error {
	if r.apiToken == nil {
		return nil
	}
	r.logger.Info("draining API token in-flight updates")
	if err := r.apiToken.Close(); err != nil {
		r.logger.Warn("failed to close API token service gracefully", zap.Error(err))
		return err
	}
	return nil
}

func (r *lifecycleRuntime) closeNative(ctx context.Context) error {
	if r.nativeReady {
		if native, ok := r.native.(nativeLogEngineLifecycle); ok {
			if err := native.Stop(); err != nil {
				return fmt.Errorf("stop native engine: %w", err)
			}
		}
		if err := r.native.Close(); err != nil {
			return fmt.Errorf("close native engine: %w", err)
		}
		r.nativeReady = false
	}

	if r.nativeLogRegistered {
		native, ok := r.native.(nativeLogEngineLifecycle)
		if !ok {
			return errors.New("native engine lost native log callback lifecycle")
		}
		if err := native.CloseNativeLogSink(); err != nil {
			return fmt.Errorf("unregister native log callback: %w", err)
		}
		r.nativeLogRegistered = false
	}

	if r.nativeLogReady {
		pending, err := r.nativeLog.Stop(ctx)
		if err != nil {
			return fmt.Errorf("stop native log queue with %d pending records: %w", pending, err)
		}
		if pending != 0 {
			return fmt.Errorf("stop native log queue left %d pending records", pending)
		}
		r.nativeLogReady = false
	}
	return nil
}

// closeDatabase ignores the shutdown context: closing SQLite is a local syscall,
// and every domain that writes to it has already stopped by this stage.
func (r *lifecycleRuntime) closeDatabase(context.Context) error {
	if !r.databaseReady {
		return nil
	}
	r.databaseReady = false
	if err := r.database.Close(); err != nil {
		return fmt.Errorf("close database: %w", err)
	}
	return nil
}

func (r *lifecycleRuntime) syncLogger() error {
	if r.loggerSynced {
		return nil
	}
	r.loggerSynced = true
	if r.logger == nil {
		return nil
	}
	err := r.logger.Sync()
	isIgnorableSyncErr := errors.Is(err, syscall.EINVAL) || errors.Is(err, syscall.ENOTTY)
	if err != nil && !isIgnorableSyncErr {
		return fmt.Errorf("sync application logger: %w", err)
	}
	return nil
}
