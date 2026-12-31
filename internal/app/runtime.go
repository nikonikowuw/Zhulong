package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"syscall"

	"github.com/nikonikowuw/Zhulong/internal/engine/nativelog"
	"github.com/nikonikowuw/Zhulong/internal/platform/logsink"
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

// stage is one step of the startup or teardown sequence. The policy that used to
// be scattered across Start (required vs degraded) and duplicated across close*
// methods now lives in these fields:
//
//   - required: a start failure aborts the boot and walks the rollback order.
//   - stopOnStartError: a required stage whose partial start still needs its own
//     Stop (today only database, matching the old explicit Close on failure).
//   - started: "Stop must run". Degradable stages set it even when Start failed;
//     required stages set it on success (plus stopOnStartError).
type stage struct {
	name             string
	required         bool
	stopOnStartError bool
	start            func(context.Context) error
	stop             func(context.Context) error
	started          bool
}

// nativeLifecycleState is the sub-state of the one native stage. The three
// pieces must be torn down in order (engine, sink, queue) and a failure at any
// step must abort the rest: unregistering the log callback while the engine is
// still alive would leave it calling into a stopped queue.
type nativeLifecycleState struct {
	queueStarted   bool
	sinkRegistered bool
	engineStarted  bool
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
	logPressure *logsink.Pressure
	logSink     loggerOutput
	levelReload *logLevelReloader
	listen      func(string, string) (net.Listener, error)
	shutdown    func(context.Context) error

	stages      []*stage
	stopOrder   []string
	nativeState *nativeLifecycleState

	listener       net.Listener
	serveDone      chan error
	recordCancel   context.CancelFunc
	loggerSynced   bool
	startAttempted bool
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
	LogPressure *logsink.Pressure
	LogSink     loggerOutput
}

func newLifecycleRuntime(p runtimeParams) *lifecycleRuntime {
	var shutdown func(context.Context) error
	if p.Server != nil {
		shutdown = p.Server.Shutdown
	}
	r := &lifecycleRuntime{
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
	r.ensureStages()
	return r
}

// ensureStages lazily builds the stage list for runtimes assembled directly in
// tests, and is idempotent for runtimes created through newLifecycleRuntime.
func (r *lifecycleRuntime) ensureStages() {
	if r.stages != nil {
		return
	}
	r.stages = r.buildStages()
	r.stopOrder = lifecycleStopOrder
}

func (r *lifecycleRuntime) stage(name string) *stage {
	for _, s := range r.stages {
		if s.name == name {
			return s
		}
	}
	return nil
}

func (r *lifecycleRuntime) stageStarted(name string) bool {
	s := r.stage(name)
	return s != nil && s.started
}

func (r *lifecycleRuntime) Start(ctx context.Context) error {
	if r.startAttempted {
		return errors.New("application is already started")
	}
	r.startAttempted = true
	r.ensureStages()

	if err := r.startStages(ctx); err != nil {
		return err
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

// startStages walks the explicit startup list. Required failures abort and walk
// the shared teardown order; degradable failures are recorded and still marked
// started because only their own Stop releases half-acquired resources.
func (r *lifecycleRuntime) startStages(ctx context.Context) error {
	for _, s := range r.stages {
		if s.start != nil {
			if err := ctx.Err(); err != nil {
				return r.failStart(err, r.rollback(ctx)...)
			}
		}
		var err error
		if s.start != nil {
			err = s.start(ctx)
		}
		if err == nil {
			s.started = true
			continue
		}
		if s.required {
			if s.stopOnStartError {
				s.started = true
			}
			return r.failStart(err, r.rollback(ctx)...)
		}
		s.started = true
		r.degradedStart(s.name, err)
	}
	return nil
}

// rollback releases whatever a failed Start acquired, in the one stop order.
func (r *lifecycleRuntime) rollback(ctx context.Context) []error {
	return r.runStops(ctx)
}

// runStops walks lifecycleStopOrder. Both a clean Stop and a failed Start's
// rollback use this single list, so the two paths cannot drift apart: keeping
// two hand-maintained copies used to give a failed startup a different order
// than a clean shutdown.
//
// The relative order is the contract in backend/host-runtime-contract.md §3:
// camera before algorithm before native.Close, and record before the snapshot
// worker drains before storage loses the media root. camera must precede
// native.Close in particular because StreamHub.Close releases
// engine.AIResultSubscription handles, which are backed by native state.
//
// A stage clears started only after its Stop succeeds. A failed Stop therefore
// stays "active" for the teardown tail's native-log retention check.
func (r *lifecycleRuntime) runStops(ctx context.Context) []error {
	r.ensureStages()
	var stopErrors []error
	for _, name := range r.stopOrder {
		s := r.stage(name)
		if s == nil || !s.started || s.stop == nil {
			continue
		}
		if err := s.stop(ctx); err != nil {
			stopErrors = append(stopErrors, err)
			continue
		}
		s.started = false
	}
	return stopErrors
}

func (r *lifecycleRuntime) Stop(ctx context.Context) error {
	stopErrors := r.runStops(ctx)
	stopErrors = append(stopErrors, r.finalizeLogger()...)
	return errors.Join(stopErrors...)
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
	allErrors := make([]error, 0, 1+len(cleanup)+2)
	allErrors = append(allErrors, startupErr)
	allErrors = append(allErrors, cleanup...)
	allErrors = append(allErrors, r.finalizeLogger()...)
	return errors.Join(allErrors...)
}

// finalizeLogger syncs and closes the application logger only once native
// logging is confirmed inactive; otherwise it retains the logger and reports an
// error so native callbacks cannot write into a closed sink.
func (r *lifecycleRuntime) finalizeLogger() []error {
	if r.nativeActive() {
		return []error{errors.New("native logging may still be active; application logger retained")}
	}
	return []error{r.syncLogger(), r.closeLogSink()}
}

// nativeActive reports whether any native piece still needs its Stop to run.
// It must be consulted before the teardown tail decides to close the logger.
func (r *lifecycleRuntime) nativeActive() bool {
	s := r.nativeState
	return s != nil && (s.engineStarted || s.sinkRegistered || s.queueStarted)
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
		// Write directly to stderr because sink.Close() above already closed the
		// primary log destination; logging through r.logger would fail with
		// errLogSinkClosed and drop the degradation details.
		if _, err := fmt.Fprintf(
			os.Stderr,
			"zhulong: application log sink was degraded (dropped_records=%d): %v\n",
			lost,
			sinkErr,
		); err != nil {
			// Intentionally ignored: diagnostic stderr write failure is non-actionable.
		}
	}
	if closeErr != nil {
		return fmt.Errorf("close application log sink: %w", closeErr)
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
