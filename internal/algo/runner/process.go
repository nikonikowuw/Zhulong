package algorunner

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/algo/ipc"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
)

const (
	// runnerExitBrokerUnavailable is the runner's exit code when it could not
	// reach every frame broker socket.
	runnerExitBrokerUnavailable = algoipc.RunnerExitBrokerUnavailable

	// runnerExitWorkerCrashed is the runner's exit code when one per-stream worker
	// thread failed with an uncaught exception. Secondary channel only: the stderr
	// stage record is the primary signal (see the note in watchExit).
	runnerExitWorkerCrashed = algoipc.RunnerExitWorkerCrashed

	// runnerExitWorkerStalled is the runner's exit code when one per-stream worker
	// stopped making progress and the skeleton's watchdog ended the process.
	runnerExitWorkerStalled = algoipc.RunnerExitWorkerStalled

	// logDrainTimeout bounds how long the exit path waits for the pipe readers to
	// consume what the child already wrote before closing the read ends.
	logDrainTimeout = 100 * time.Millisecond

	// flagBroker and flagAlgorithmID are the argv flags the host writes and the
	// orphan sweep parses back out of a leftover runner's cmdline. They are shared
	// constants because a rename compiles cleanly while the sweep silently stops
	// matching: the first pass (delete exactly the sockets named by a reaped
	// runner's argv) degrades to a no-op, and only the second, directory-wide pass
	// still reclaims them.
	flagBroker      = "--broker"
	flagAlgorithmID = "--algorithm-id"
)

// Lifecycle errors. They are sentinels so callers can classify an outcome instead
// of matching message text.
//
// They are unexported on purpose: nothing outside this package drives the process
// lifecycle, and an exported sentinel becomes a compatibility promise the moment
// it ships.
var (
	// errProcessAlreadyRunning reports a second Start on a live runner process.
	errProcessAlreadyRunning = errors.New("runner process is already running")

	// errProcessNotTerminated reports a runner that survived both SIGTERM and
	// SIGKILL within the stop timeout.
	errProcessNotTerminated = errors.New("runner process failed to terminate after SIGKILL")
)

// exitDiagnosis is how a runner failure stage is reported.
//
// It is a table rather than an if/else chain because the same variable (the
// process exit code, and later the failure stage it implied) used to be compared
// three times in a row: a table cannot drift out of sync with the case list, and
// a new stage means a new row.
type exitDiagnosis struct {
	// reason is the stable machine-readable log field.
	reason string
	// message is the human-readable log message.
	message string
	// level is the severity. A distinguishable failure (broker unreachable, a
	// worker thread died) is an Error worth its own investigation; an ordinary
	// non-zero exit is a Warn.
	level zapcore.Level
}

// exitFailureStages maps a runner exit code to the failure stage it implies.
//
// This is the secondary channel: the stderr stage record is primary, because exit
// codes are more fragile to native changes.
var exitFailureStages = map[int]string{
	runnerExitBrokerUnavailable: algoipc.FailureStageBrokerConnect,
	runnerExitWorkerCrashed:     algoipc.FailureStageWorkerException,
	runnerExitWorkerStalled:     algoipc.FailureStageWorkerStalled,
}

// failureStageDiagnoses maps a failure stage to how it is logged. Both channels
// (exit code and stderr marker) converge here, so the same failure never gets two
// different explanations depending on which channel noticed it first.
var failureStageDiagnoses = map[string]exitDiagnosis{
	algoipc.FailureStageBrokerConnect: {
		// The runner could not connect to every broker socket it was given. This is
		// a distinguishable signal, NOT an ordinary plugin crash. We do not fake
		// success or change watchdog restart/circuit-breaker behaviour.
		reason:  "broker_unavailable",
		message: "runner exited because it could not connect to its frame broker sockets",
		level:   zapcore.ErrorLevel,
	},
	algoipc.FailureStageBrokerLost: {
		// broker 在半途断开：相机掉线/重连会把 socket 连同流一起回收。
		// 这不是包缺陷，与 connect 失败归为同一类环境故障（见 isDependencyFailure）。
		reason:  "broker_lost",
		message: "runner lost its frame broker connection",
		level:   zapcore.ErrorLevel,
	},
	algoipc.FailureStageWorkerException: {
		// One per-stream worker threw inside the package skeleton (typically an
		// allocation failure while serializing a result). Same restart/rollback
		// path as any other crash; reported apart so "the algorithm misbehaved"
		// is not buried under "the process exited unexpectedly".
		reason:  "worker_exception",
		message: "runner worker thread failed with an uncaught exception",
		level:   zapcore.ErrorLevel,
	},
	algoipc.FailureStageWorkerStalled: {
		// One per-stream worker hung inside process() and the package watchdog
		// ended the process. Same restart path as any other crash; reported apart
		// because "the algorithm is too slow / deadlocked" is not the same
		// investigation as "the algorithm crashed".
		reason:  "worker_stalled",
		message: "runner worker thread stopped making progress and was terminated by its watchdog",
		level:   zapcore.ErrorLevel,
	},
}

// unexpectedExit is the diagnosis for a non-zero exit code without a dedicated row.
var unexpectedExit = exitDiagnosis{
	reason:  "unexpected_exit",
	message: "runner process exited unexpectedly",
	level:   zapcore.WarnLevel,
}

// ProcessConfig defines options for launching a package process.
type ProcessConfig struct {
	AlgorithmID   string
	AlgorithmName string
	// ExecutablePath is the package's own executable (resolved by ResolveEntry).
	// The host passes no argument that selects an algorithm: the executable *is*
	// the algorithm, so its argv only carries runtime plumbing.
	ExecutablePath string
	BrokerSocks    []string
	// ConfigJSON is the package's **process-level** configuration, passed as
	// `--config <inline json>`. Empty means "do not pass the flag" so the skeleton
	// keeps its own `{}` default. Per-stream task configuration travels over
	// MSG_TASK_CONFIG instead — argv cannot express a per-broker value.
	ConfigJSON        string
	EnvFile           string
	ExtraEnv          map[string]string
	Logger            *zap.Logger
	DisableMotionGate bool
}

// RunnerProcess supervises one algorithm package subprocess.
type RunnerProcess struct {
	config ProcessConfig
	logger *zap.Logger

	// mu guards the process lifecycle fields below. Short readers (State, Done,
	// PID, FailureStage, RunningDuration, LastRunDuration) take it, so it is never held across a
	// signal or a wait on the child. Start is the one exception: it holds mu for
	// the duration of the spawn, because cmd, state and doneCh must be published
	// atomically — otherwise Stop could see a Starting process with no cmd, and
	// recordExit could publish an exit before cmd is set. Everything that only
	// depends on the immutable config (the .env read) is done before the lock.
	mu           sync.Mutex
	cmd          *exec.Cmd
	state        string
	doneCh       chan struct{}
	exitErr      error
	exitCode     int
	failureStage string
	startTime    time.Time
	// lastRun is how long the most recent child ran, snapshotted by recordExit
	// while state was still Running. RunningDuration cannot answer that after the
	// exit: it returns 0 as soon as state leaves StatusRunning, which is exactly
	// the moment the supervise loop asks.
	lastRun time.Duration

	// signalMu prevents syscall.Kill(-pid, sig) from racing cmd.Wait() releasing
	// the child PID for reuse. Lock order when nested: signalMu -> mu.
	signalMu sync.RWMutex
	reaped   bool

	// logRateMu guards the runner output rate limiter and drop counters. It is
	// separate from mu because the log path is a hot loop that must never contend
	// with lifecycle calls.
	logRateMu sync.Mutex
	logRate   [runnerLogSourceCount]runnerLogWindow
	logStats  [runnerLogSourceCount]runnerLogStats
	reported  [runnerLogSourceCount]runnerLogStats
}

// NewRunnerProcess creates a new RunnerProcess instance.
func NewRunnerProcess(cfg ProcessConfig) *RunnerProcess {
	l := cfg.Logger
	if l == nil {
		l = zap.NewNop()
	}
	return &RunnerProcess{
		config: cfg,
		logger: l,
		state:  StatusDisabled,
	}
}

// runnerArgs builds the package's argv. No --plugin and no --max-workers: the
// executable carries its own algorithm class and its own worker pool
// configuration.
func (p *RunnerProcess) runnerArgs() []string {
	args := make([]string, 0, len(p.config.BrokerSocks)*2+4)
	for _, sock := range p.config.BrokerSocks {
		if sock != "" {
			args = append(args, flagBroker, sock)
		}
	}
	if p.config.AlgorithmName != "" {
		args = append(args, "--name", p.config.AlgorithmName)
	}
	if p.config.AlgorithmID != "" {
		args = append(args, flagAlgorithmID, p.config.AlgorithmID)
	}
	if p.config.ConfigJSON != "" {
		args = append(args, "--config", p.config.ConfigJSON)
	}
	if p.config.DisableMotionGate {
		args = append(args, "--disable-motion-gate")
	}
	return args
}

// BuildProcessEnviron constructs a package subprocess environment by overlaying
// the host environment with values loaded from envFile (optional .env) and then
// extraEnv. Each key appears exactly once so C getenv() never depends on scan order.
//
// A missing envFile is ignored; real read/parse failures are logged with a stable
// redacted reason (never exposing the package path) while preserving any entries
// parsed before the error.
func BuildProcessEnviron(envFile string, extraEnv map[string]string, logger *zap.Logger) []string {
	overlay := make(map[string]string)
	if envFile != "" {
		loaded, err := LoadDotEnv(envFile)
		if err != nil && logger != nil {
			// A missing file is optional (LoadDotEnv turns os.IsNotExist into an
			// empty map + nil error), so any error here is a real read/parse
			// failure (e.g. a line longer than bufio.Scanner's 64KB token limit).
			// Log it and continue with the variables that were parsed: a broken
			// .env must be observable without blocking the runner.
			//
			// The error is reduced to a stable reason instead of being logged
			// verbatim: a read failure surfaces as *fs.PathError, and the package
			// directory path must not reach the host log (same rule the runner
			// output path follows).
			logger.Warn("failed to load runner dotenv file",
				zap.String("reason", envFailureReason(err)),
			)
		}
		maps.Copy(overlay, loaded)
	}
	maps.Copy(overlay, extraEnv)

	return mergeEnviron(os.Environ(), overlay)
}

// runnerEnv builds the child environment: the host environment overlaid with the
// package's .env values and then with the configured extras.
//
// Each key appears exactly once. Appending to os.Environ() instead would leave
// duplicates, and which of the two values a library's getenv() returns then
// depends on scan order rather than on the host's intent.
func (p *RunnerProcess) runnerEnv() []string {
	return BuildProcessEnviron(p.config.EnvFile, p.config.ExtraEnv, p.logger)
}

// envFailureReason classifies an env-file error without exposing any path.
//
// The reason set is intentionally small and stable: operators alert on it, so it
// must not become "the raw error text". A bufio.Scanner token-overflow (a line
// longer than 64KB) is reported as parse_error.
func envFailureReason(err error) string {
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return "missing_file"
	case errors.Is(err, fs.ErrPermission):
		return "permission_denied"
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return "read_error"
	}
	return "parse_error"
}

// mergeEnviron overrides base with overlay, keeping one entry per key.
func mergeEnviron(base []string, overlay map[string]string) []string {
	merged := make(map[string]string, len(base)+len(overlay))
	order := make([]string, 0, len(base)+len(overlay))
	for _, kv := range base {
		key, value, found := strings.Cut(kv, "=")
		if !found {
			continue
		}
		if _, seen := merged[key]; !seen {
			order = append(order, key)
		}
		merged[key] = value
	}
	for key, value := range overlay {
		if _, seen := merged[key]; !seen {
			order = append(order, key)
		}
		merged[key] = value
	}

	env := make([]string, 0, len(order))
	for _, key := range order {
		env = append(env, key+"="+merged[key])
	}
	return env
}

// Start launches the runner subprocess with environment injection and output logging.
//
// The package .env is read before mu is taken; the spawn itself runs under mu, as
// described on the field comment.
//
// It deliberately does not use StartPinned, even though both spawn a child that
// must survive its caller's goroutine: StartPinned returns as soon as cmd.Start
// succeeds, while RunnerProcess.Start must additionally publish cmd/state/doneCh
// atomically and wire up the stdout/stderr log readers before the child is
// reaped. Start therefore owns the pinned goroutine itself (see the comment at the
// spawn below); StartPinned is the smaller contract for callers that only need the
// thread discipline.
func (p *RunnerProcess) Start() error {
	env := p.runnerEnv()

	p.mu.Lock()
	defer p.mu.Unlock()

	if p.state == StatusRunning || p.state == StatusStarting {
		return errProcessAlreadyRunning
	}
	p.beginStart()

	cmd := exec.Command(p.config.ExecutablePath, p.runnerArgs()...)

	// Run the runner in its own process group. Stop signals the whole group, so
	// grandchildren the runner spawns cannot leak while holding the broker socket
	// or shared memory after the runner itself has exited. On Linux this also
	// arms Pdeathsig, the only defence that survives host death without Go code
	// running (SIGKILL / OOM / native crash). See runnerSysProcAttr.
	cmd.SysProcAttr = runnerSysProcAttr()
	cmd.Dir = filepath.Dir(p.config.ExecutablePath)
	cmd.Env = env

	// Create pipes manually so cmd.Wait() does not close them prematurely while scanning.
	pipes, err := openRunnerPipes()
	if err != nil {
		p.failStart()
		return err
	}
	cmd.Stdout = pipes.stdoutW
	cmd.Stderr = pipes.stderrW

	// ⚠️ Pdeathsig is delivered when the *OS thread* that forked the child exits,
	// not when the process exits (go.dev/issue/27505). runtime.LockOSThread pins
	// the calling goroutine, and only that goroutine may unlock it, so the spawn
	// and the reap must happen on the SAME goroutine — a separate watcher calling
	// UnlockOSThread is a no-op on its own (unlocked) goroutine and leaves the
	// caller's pin behind. Pinning the caller is also wrong because Start's caller
	// (an HTTP handler, a start hook, a worker) is free to return at any time; when
	// that goroutine exits the runtime retires the M and the kernel SIGKILLs a
	// perfectly healthy runner.
	//
	// This goroutine therefore owns the thread for the whole child lifetime: pin,
	// spawn, report, wait for the caller to finish wiring, then reap and unlock.
	// The unlock happens only after cmd.Wait has returned, so a live runner is
	// never exposed to M reclamation.
	var logWg sync.WaitGroup
	started := make(chan error, 1)
	ready := make(chan struct{})
	go func() {
		runtime.LockOSThread()
		if err := cmd.Start(); err != nil {
			runtime.UnlockOSThread()
			started <- err
			return
		}
		started <- nil
		// Wait for Start to publish p.cmd/state and start the log readers before
		// reaping: an immediately-exiting child would otherwise reach the state
		// bookkeeping in watchExit while Start is still mutating the struct.
		<-ready
		p.watchExit(cmd, pipes, &logWg)
	}()

	if startErr := <-started; startErr != nil {
		pipes.close()
		p.failStart()
		return fmt.Errorf("start runner process: %w", startErr)
	}

	// Close parent's write ends immediately so EOF propagates when child terminates
	closePipes(pipes.stdoutW, pipes.stderrW)

	p.cmd = cmd
	p.startTime = time.Now()
	p.state = StatusRunning

	logWg.Add(2)
	go func() {
		defer logWg.Done()
		p.streamLogReader(pipes.stdoutR, "stdout", zapcore.DebugLevel)
		closePipes(pipes.stdoutR)
	}()
	go func() {
		defer logWg.Done()
		p.streamLogReader(pipes.stderrR, "stderr", zapcore.WarnLevel)
		closePipes(pipes.stderrR)
	}()

	// Everything the watcher needs is now initialised; let it proceed to Wait.
	close(ready)
	return nil
}

// beginStart resets the lifecycle fields for a fresh child. Callers must hold mu.
func (p *RunnerProcess) beginStart() {
	p.state = StatusStarting
	p.doneCh = make(chan struct{})
	p.reaped = false
	p.exitErr = nil
	p.exitCode = 0
	p.failureStage = ""
	p.lastRun = 0
}

// failStart publishes "not running" after a spawn that never produced a child.
// Callers must hold mu.
func (p *RunnerProcess) failStart() {
	p.state = StatusDisabled
	close(p.doneCh)
}

// watchExit reaps the child and records how it ended. It runs on the goroutine
// that called runtime.LockOSThread and cmd.Start (see Start).
func (p *RunnerProcess) watchExit(cmd *exec.Cmd, pipes *runnerPipes, logWg *sync.WaitGroup) {
	// Never release the spawn thread before the child is reaped, or Pdeathsig
	// would fire on a healthy runner. This is the only unlock site, and only a
	// goroutine that actually holds the lock may unlock it.
	defer runtime.UnlockOSThread()

	// Wait without reaping first so we can flip p.reaped under signalMu.Lock
	// after all in-flight signalRunner callers leave RLock, guaranteeing
	// cmd.Wait never releases a PID while Kill(-pid, sig) could still run.
	waitExitWithoutReap(cmd.Process.Pid)
	p.signalMu.Lock()
	p.mu.Lock()
	p.reaped = true
	p.mu.Unlock()
	p.signalMu.Unlock()

	err := cmd.Wait()
	p.drainRunnerLogs(pipes, logWg)
	p.recordExit(cmd, err)
}

// drainRunnerLogs waits for the pipe readers to consume what the child already
// wrote. If an orphaned grandchild keeps a write end open, the wait is bounded
// and the read ends are closed to unblock the readers.
func (p *RunnerProcess) drainRunnerLogs(pipes *runnerPipes, logWg *sync.WaitGroup) {
	logDone := make(chan struct{})
	go func() {
		logWg.Wait()
		close(logDone)
	}()

	select {
	case <-logDone:
	case <-time.After(logDrainTimeout):
		closePipes(pipes.stdoutR, pipes.stderrR)
		<-logDone
	}
}

// recordExit publishes the exit status, diagnosis and state of a reaped child.
func (p *RunnerProcess) recordExit(cmd *exec.Cmd, err error) {
	p.mu.Lock()
	defer p.mu.Unlock()

	// Snapshot the uptime BEFORE the state flips: RunningDuration reports 0 from
	// then on, and the supervise loop needs this value to decide whether a
	// dependency failure starts a fresh restart ladder (watcher.handleExit).
	p.lastRun = time.Since(p.startTime)

	p.exitErr = err
	switch {
	case cmd.ProcessState != nil:
		p.exitCode = cmd.ProcessState.ExitCode()
	case err != nil:
		p.exitCode = -1
	}

	// Secondary failure-stage channel: exit codes are more fragile to native
	// changes than the stderr marker, so the stderr marker is primary and an exit
	// code only fills in or overrides the stage for codes the skeleton defines.
	if stage, ok := exitFailureStages[p.exitCode]; ok {
		p.failureStage = stage
	}

	if p.state == StatusRunning {
		p.state = StatusCrashed
		p.logCrashLocked(err)
	}

	close(p.doneCh)
}

// logCrashLocked reports how the runner ended, using the failure stage as the
// single source of the explanation. Callers must hold mu.
func (p *RunnerProcess) logCrashLocked(err error) {
	diagnosis, known := failureStageDiagnoses[p.failureStage]
	if !known {
		diagnosis = unexpectedExit
	}

	fields := []zap.Field{
		zap.Int("exit_code", p.exitCode),
		zap.String("reason", diagnosis.reason),
		zap.String("source", "process_exit"),
	}
	if !known {
		fields = append(fields, zap.Bool("error_present", err != nil))
	}
	p.logger.Log(diagnosis.level, diagnosis.message, fields...)
}

// FailureStage returns the failure-stage diagnosis for this exit (an empty string
// means unrecognised).
//
// The supervise loop uses it to tell "an environment dependency is unavailable"
// apart from "the package is defective": the two need different self-healing
// strategies, and counting a camera disconnect as a package crash would turn one
// network blip into a sticky CRASH_LOOP.
func (p *RunnerProcess) FailureStage() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.failureStage
}

// setFailureStage records a failure stage observed on the runner's stderr.
func (p *RunnerProcess) setFailureStage(stage string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.failureStage = stage
}

// signalRunner sends sig to the runner's process group. The runner is started
// with Setpgid (see Start), so its pgid equals its pid and the negative-pid
// form reaches every descendant. If the process group is unavailable (for
// example the process is already gone, reported as ESRCH), the call is treated
// as a no-op; any other error falls back to signalling the process directly.
//
// cmd is passed in rather than read from p.cmd so callers keep using the same
// lock-captured handle they already validated, instead of re-reading a field
// that Start owns under p.mu.
// signalRunner signals the runner's process group while holding signalMu.RLock
// so cmd.Wait cannot reap and recycle the PID mid-signal. If the group signal
// reports ESRCH (e.g. a child moved to a new group via setsid), fall back to
// signalling the child PID directly.
func (p *RunnerProcess) signalRunner(cmd *exec.Cmd, sig syscall.Signal) error {
	p.signalMu.RLock()
	defer p.signalMu.RUnlock()

	p.mu.Lock()
	alreadyGone := (p.cmd == cmd && p.reaped) || isChanClosed(p.doneCh)
	p.mu.Unlock()
	if alreadyGone {
		return nil
	}

	pid := cmd.Process.Pid
	if err := syscall.Kill(-pid, sig); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			directErr := cmd.Process.Signal(sig)
			if errors.Is(directErr, os.ErrProcessDone) || errors.Is(directErr, syscall.ESRCH) {
				return nil
			}
			return directErr
		}
		return cmd.Process.Signal(sig)
	}
	return nil
}

// Stop gracefully shuts down the process: SIGTERM -> wait up to timeout -> SIGKILL.
func (p *RunnerProcess) Stop(timeout time.Duration) error {
	p.mu.Lock()
	cmd := p.cmd
	state := p.state
	doneCh := p.doneCh
	noProcessHandle := cmd == nil || cmd.Process == nil
	alreadyDone := isChanClosed(doneCh)
	if !noProcessHandle && !alreadyDone && state != StatusDisabled {
		// Mark target state as disabled to prevent treating clean stop as crash.
		p.state = StatusDisabled
	}
	p.mu.Unlock()

	if noProcessHandle || alreadyDone || state == StatusDisabled {
		return nil
	}

	return p.terminate(cmd, doneCh, timeout)
}

// terminate is Stop's signalling ladder, split out so Stop's locking stays
// readable.
func (p *RunnerProcess) terminate(cmd *exec.Cmd, doneCh <-chan struct{}, timeout time.Duration) error {
	if err := p.signalRunner(cmd, syscall.SIGTERM); err != nil && !errors.Is(err, os.ErrProcessDone) {
		p.logger.Debug("signal SIGTERM to runner process", zap.Error(err))
	}

	termTimer := time.NewTimer(timeout)
	defer termTimer.Stop()

	select {
	case <-doneCh:
		return nil
	case <-termTimer.C:
	}

	p.logger.Warn("runner process did not exit within timeout, killing with SIGKILL",
		zap.Int("pid", cmd.Process.Pid),
	)
	if err := p.signalRunner(cmd, syscall.SIGKILL); err != nil && !errors.Is(err, os.ErrProcessDone) {
		p.logger.Warn("kill runner process with SIGKILL", zap.Error(err))
	}

	killTimer := time.NewTimer(timeout)
	defer killTimer.Stop()
	select {
	case <-doneCh:
		return nil
	case <-killTimer.C:
		p.logger.Error("runner process did not exit after SIGKILL timeout", zap.Int("pid", cmd.Process.Pid))
		return errProcessNotTerminated
	}
}

// Done returns a channel that is closed when the runner process terminates.
func (p *RunnerProcess) Done() <-chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.doneCh
}

// State returns the current status of the process.
func (p *RunnerProcess) State() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state
}

// PID returns the OS process ID, or 0 if not running.
func (p *RunnerProcess) PID() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.cmd != nil && p.cmd.Process != nil {
		return p.cmd.Process.Pid
	}
	return 0
}

// RunningDuration returns how long the current process has been alive.
func (p *RunnerProcess) RunningDuration() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state != StatusRunning {
		return 0
	}
	return time.Since(p.startTime)
}

// LastRunDuration returns how long the most recent child ran before it exited.
//
// Unlike RunningDuration it is meaningful after the exit — which is when the
// supervise loop reads it — because recordExit snapshots the uptime before the
// state leaves StatusRunning.
func (p *RunnerProcess) LastRunDuration() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.lastRun
}
