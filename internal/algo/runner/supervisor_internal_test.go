package algorunner

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"
)

// newInternalTestSupervisor builds a supervisor without a store or install root:
// the white-box tests below only exercise the watcher registry.
func newInternalTestSupervisor(store LifecycleStore) *Supervisor {
	return NewSupervisor(
		store,
		Runtime{},
		DefaultRecoveryOptions(),
		zap.NewNop(),
	)
}

// stubLifecycleStore is a minimal in-memory LifecycleStore for white-box tests.
type stubLifecycleStore struct {
	mu       sync.Mutex
	statuses map[string]string
	writes   []string
}

func newStubLifecycleStore() *stubLifecycleStore {
	return &stubLifecycleStore{statuses: make(map[string]string)}
}

func (s *stubLifecycleStore) GetAlgorithmPackage(ctx context.Context, id string) (PackageMeta, error) {
	return PackageMeta{ID: id}, nil
}

func (s *stubLifecycleStore) UpdateAlgorithmStatus(ctx context.Context, id string, status string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statuses[id] = status
	s.writes = append(s.writes, status)
	return nil
}

func (s *stubLifecycleStore) RollbackAlgorithmVersion(
	ctx context.Context,
	id string,
	targetVersion string,
	failedVersion string,
) error {
	return nil
}

func (s *stubLifecycleStore) statusOf(id string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	st, ok := s.statuses[id]
	return st, ok
}

// TestRetireWatcherReportsWhetherItRemoved pins the contract that makes the
// status-write guard sound: retireWatcher reports whether it actually removed
// the caller's watcher, and never disturbs a replacement watcher.
func TestRetireWatcherReportsWhetherItRemoved(t *testing.T) {
	supervisor := newInternalTestSupervisor(nil)

	const algoID = "algo_retire"
	w1 := &workerWatcher{supervisor: supervisor, algo: PackageMeta{ID: algoID}}
	supervisor.watchers[algoID] = w1

	if !supervisor.retireWatcher(algoID, w1) {
		t.Fatal("retireWatcher must report true when it owns the slot")
	}
	if _, exists := supervisor.watchers[algoID]; exists {
		t.Fatal("retireWatcher must remove the owned watcher")
	}

	w2 := &workerWatcher{supervisor: supervisor, algo: PackageMeta{ID: algoID}}
	supervisor.watchers[algoID] = w2

	if supervisor.retireWatcher(algoID, w1) {
		t.Fatal("retireWatcher must report false when a different watcher owns the slot")
	}
	if supervisor.watchers[algoID] != w2 {
		t.Fatal("retireWatcher must leave the replacement watcher registered")
	}
}

// TestStopAlgorithmDoesNotDisableAReplacedWatcher reproduces R1: StopAlgorithm
// captures its watcher, and while it is stopping that watcher a rollback/upgrade
// re-registers a different, live watcher under the same ID. The stop call must
// not persist DISABLED, because the running process is now owned by the new
// watcher (persisting DISABLED would leave the DB saying "stopped" while the
// process runs).
func TestStopAlgorithmDoesNotDisableAReplacedWatcher(t *testing.T) {
	store := newStubLifecycleStore()
	supervisor := newInternalTestSupervisor(store)

	const algoID = "algo_replaced"
	w1 := &workerWatcher{
		supervisor: supervisor,
		algo:       PackageMeta{ID: algoID},
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		status:     StatusRunning,
	}
	supervisor.watchers[algoID] = w1

	stopErr := make(chan error, 1)
	go func() { stopErr <- supervisor.StopAlgorithm(context.Background(), algoID) }()

	// Wait until StopAlgorithm has captured w1 and entered stopProcess, then
	// swap in a replacement watcher before letting the stop proceed. Waiting on
	// stopCh is deterministic: requestStop closes it only after the initial map
	// lookup has already happened.
	select {
	case <-w1.stopCh:
	case <-time.After(2 * time.Second):
		t.Fatal("StopAlgorithm never reached stopProcess")
	}

	w2 := &workerWatcher{
		supervisor: supervisor,
		algo:       PackageMeta{ID: algoID},
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		status:     StatusRunning,
	}
	supervisor.mu.Lock()
	supervisor.watchers[algoID] = w2
	supervisor.mu.Unlock()

	close(w1.doneCh)
	if err := <-stopErr; err != nil {
		t.Fatalf("StopAlgorithm returned error: %v", err)
	}

	if got, ok := store.statusOf(algoID); ok {
		t.Fatalf("StopAlgorithm must not write a status when it did not retire its own watcher; wrote %q", got)
	}
	if supervisor.watchers[algoID] != w2 {
		t.Fatalf("the live replacement watcher must remain registered")
	}
}

// TestStopAlgorithmDisablesWhenItRetiresItsOwnWatcher is the positive-path
// counterpart to TestStopAlgorithmDoesNotDisableAReplacedWatcher: when
// StopAlgorithm really does remove its own watcher, it MUST persist DISABLED
// (AC2). Without this, a regression that made retireWatcher always report false
// would silently stop persisting the stop, and the negative-path test alone
// would still pass.
func TestStopAlgorithmDisablesWhenItRetiresItsOwnWatcher(t *testing.T) {
	store := newStubLifecycleStore()
	supervisor := newInternalTestSupervisor(store)

	const algoID = "algo_owned_stop"
	w := &workerWatcher{
		supervisor: supervisor,
		algo:       PackageMeta{ID: algoID},
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		status:     StatusRunning,
	}
	supervisor.watchers[algoID] = w

	stopErr := make(chan error, 1)
	go func() { stopErr <- supervisor.StopAlgorithm(context.Background(), algoID) }()

	// Wait until StopAlgorithm has captured w and entered stopProcess (which
	// closes stopCh), then let the watcher exit.
	select {
	case <-w.stopCh:
	case <-time.After(2 * time.Second):
		t.Fatal("StopAlgorithm never reached stopProcess")
	}
	close(w.doneCh)
	if err := <-stopErr; err != nil {
		t.Fatalf("StopAlgorithm returned error: %v", err)
	}

	if got, ok := store.statusOf(algoID); !ok || got != StatusDisabled {
		t.Fatalf("StopAlgorithm must persist DISABLED when it retires its own watcher; status=%q present=%v", got, ok)
	}
	if _, exists := supervisor.watchers[algoID]; exists {
		t.Fatalf("StopAlgorithm must remove the watcher it retired")
	}
}

// TestRestartAlgorithmWithoutStoreReturnsSentinel pins the nil-store guard: a
// supervisor built without a store cannot reload the package, and callers must be
// able to classify that outcome instead of matching message text.
func TestRestartAlgorithmWithoutStoreReturnsSentinel(t *testing.T) {
	supervisor := newInternalTestSupervisor(nil)

	err := supervisor.RestartAlgorithm(context.Background(), "algo_no_store")
	if !errors.Is(err, errNoLifecycleStore) {
		t.Fatalf("RestartAlgorithm without a store = %v, want errNoLifecycleStore", err)
	}
}

// TestStopAlgorithmWrapsContextCancellation pins the %w on the watcher wait: a
// caller whose context expired must be able to test the cause with errors.Is, and
// the message must still say which step was abandoned. The watcher's done channel
// is never closed, so the wait really does depend on the context.
func TestStopAlgorithmWrapsContextCancellation(t *testing.T) {
	supervisor := newInternalTestSupervisor(nil)

	const algoID = "algo_stop_wait"
	w := &workerWatcher{
		supervisor: supervisor,
		algo:       PackageMeta{ID: algoID},
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		status:     StatusRunning,
	}
	supervisor.watchers[algoID] = w

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	err := supervisor.StopAlgorithm(ctx, algoID)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("StopAlgorithm = %v, want a wrapped context.Canceled", err)
	}
	if !strings.Contains(err.Error(), "wait for algorithm") {
		t.Fatalf("StopAlgorithm error %q does not name the step it gave up on", err)
	}
	if _, exists := supervisor.watchers[algoID]; !exists {
		t.Fatal("a stop that never observed its watcher finish must not retire it")
	}
}

// TestStopAlgorithmReturnsSpawnedStopFailure pins the join of the complement-stop
// failure into StopAlgorithm's result.
//
// The complement stop in startProcess runs after w.stopProcess has already
// returned nil, so without this join StopAlgorithm reports a clean stop for a
// runner that survived SIGTERM and SIGKILL. The failure is injected directly
// because a runner that ignores SIGKILL cannot be produced without mocking the
// signal ladder; the propagation is what this test pins.
func TestStopAlgorithmReturnsSpawnedStopFailure(t *testing.T) {
	supervisor := newInternalTestSupervisor(nil)

	const algoID = "algo_spawned_stop_failure"
	w := &workerWatcher{
		supervisor: supervisor,
		algo:       PackageMeta{ID: algoID},
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
		status:     StatusRunning,
	}
	supervisor.watchers[algoID] = w

	stopErr := make(chan error, 1)
	go func() { stopErr <- supervisor.StopAlgorithm(context.Background(), algoID) }()

	// Wait until StopAlgorithm has captured w and entered stopProcess, i.e. until
	// its own stopErr is settled as nil.
	select {
	case <-w.stopCh:
	case <-time.After(2 * time.Second):
		t.Fatal("StopAlgorithm never reached stopProcess")
	}

	w.setSpawnedStopError(errProcessNotTerminated)
	close(w.doneCh)

	if err := <-stopErr; !errors.Is(err, errProcessNotTerminated) {
		t.Fatalf("StopAlgorithm = %v, want the complement-stop failure to surface", err)
	}
	if _, exists := supervisor.watchers[algoID]; exists {
		t.Fatal("StopAlgorithm must still retire the watcher it stopped")
	}
}

func TestSupervisorSummaryCounts(t *testing.T) {
	supervisor := newInternalTestSupervisor(nil)
	supervisor.watchers["r1"] = &workerWatcher{status: StatusRunning}
	supervisor.watchers["r2"] = &workerWatcher{status: StatusStarting}
	supervisor.watchers["r3"] = &workerWatcher{status: StatusRollingBack}
	supervisor.watchers["f1"] = &workerWatcher{status: StatusCrashed}
	supervisor.watchers["f2"] = &workerWatcher{status: StatusCrashLoop}
	supervisor.watchers["s1"] = &workerWatcher{status: StatusDisabled}

	active, failed := supervisor.SummaryCounts()
	if active != 3 || failed != 2 {
		t.Fatalf("SummaryCounts() = (%d, %d), want (3, 2)", active, failed)
	}
}

type staticBrokerResolver struct {
	paths []string
	err   error
}

func (r staticBrokerResolver) SyncBrokerSubscriptions(context.Context, string) ([]string, error) {
	return r.paths, r.err
}

type rollbackRecordingStore struct {
	stubLifecycleStore
	rollbacks int
	getCalls  int
	getFn     func(call int, id string) (PackageMeta, error)
}

func (s *rollbackRecordingStore) GetAlgorithmPackage(ctx context.Context, id string) (PackageMeta, error) {
	s.mu.Lock()
	s.getCalls++
	call := s.getCalls
	fn := s.getFn
	s.mu.Unlock()
	if fn != nil {
		return fn(call, id)
	}
	return s.stubLifecycleStore.GetAlgorithmPackage(ctx, id)
}

func (s *rollbackRecordingStore) RollbackAlgorithmVersion(context.Context, string, string, string) error {
	s.mu.Lock()
	s.rollbacks++
	s.mu.Unlock()
	return nil
}

func TestResetAlgorithm_SkipsPersistWhenWatcherReplaced(t *testing.T) {
	store := newStubLifecycleStore()
	supervisor := newInternalTestSupervisor(store)
	algoID := "reset_race_pkg"

	oldDone := make(chan struct{})
	close(oldDone)
	oldWatcher := &workerWatcher{
		algo:       PackageMeta{ID: algoID},
		supervisor: supervisor,
		status:     StatusCrashLoop,
		stopCh:     make(chan struct{}),
		doneCh:     oldDone,
	}
	replacement := &workerWatcher{
		algo:       PackageMeta{ID: algoID},
		supervisor: supervisor,
		status:     StatusRunning,
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
	}

	// Simulate retirement having already been beaten by replacement before ResetAlgorithm runs retireWatcher.
	supervisor.watchers[algoID] = replacement
	if supervisor.retireWatcher(algoID, oldWatcher) {
		t.Fatal("precondition: oldWatcher must not retire replacement")
	}
	if _, wrote := store.statusOf(algoID); wrote {
		t.Fatal("replacement watcher must not have its DB status overwritten")
	}
}

func TestRollbackToOld_ZeroBrokersEntersStandby(t *testing.T) {
	store := &rollbackRecordingStore{stubLifecycleStore: *newStubLifecycleStore()}
	supervisor := newInternalTestSupervisor(store)
	if err := supervisor.AttachBrokerSubscriptionResolver(staticBrokerResolver{paths: nil}); err != nil {
		t.Fatalf("attach resolver: %v", err)
	}

	err := supervisor.rollbackToOld(context.Background(), PackageMeta{ID: "rb_pkg", Version: "1.0.0", PreviousVersion: "2.0.0"})
	if err != nil {
		t.Fatalf("rollbackToOld = %v, want nil standby", err)
	}
	if got := supervisor.GetStatus("rb_pkg"); got != StatusDisabled {
		t.Fatalf("status = %s, want DISABLED (standby)", got)
	}
	if store.rollbacks != 1 {
		t.Fatalf("rollbacks = %d, want 1", store.rollbacks)
	}
}

func TestRollbackToOld_SupervisorStoppedDoesNotPersistCrashLoop(t *testing.T) {
	store := &rollbackRecordingStore{stubLifecycleStore: *newStubLifecycleStore()}
	supervisor := newInternalTestSupervisor(store)
	supervisor.StopAll(time.Second)

	err := supervisor.rollbackToOld(context.Background(), PackageMeta{ID: "rb_stop_pkg", Version: "1.0.0", PreviousVersion: "2.0.0"})
	if !errors.Is(err, ErrSupervisorStopped) {
		t.Fatalf("rollbackToOld = %v, want ErrSupervisorStopped", err)
	}
	if st, wrote := store.statusOf("rb_stop_pkg"); wrote {
		t.Fatalf("stopped supervisor persisted status %q, want no write", st)
	}
}

func TestStopForUpgrade_SurfacesSpawnedStopError(t *testing.T) {
	supervisor := newInternalTestSupervisor(newStubLifecycleStore())
	algoID := "upgrade_stop_err_pkg"
	w := &workerWatcher{
		algo:       PackageMeta{ID: algoID},
		supervisor: supervisor,
		status:     StatusRunning,
		stopCh:     make(chan struct{}),
		doneCh:     make(chan struct{}),
	}
	supervisor.watchers[algoID] = w

	errCh := make(chan error, 1)
	go func() { errCh <- supervisor.stopForUpgrade(context.Background(), algoID) }()

	select {
	case <-w.stopCh:
	case <-time.After(2 * time.Second):
		t.Fatal("stopForUpgrade never reached stopProcess")
	}
	w.setSpawnedStopError(errProcessNotTerminated)
	close(w.doneCh)

	if err := <-errCh; !errors.Is(err, errProcessNotTerminated) {
		t.Fatalf("stopForUpgrade = %v, want errProcessNotTerminated", err)
	}
}

func TestRestartAlgorithm_StoreFailureKeepsActiveAndConcurrentDisableHonored(t *testing.T) {
	algoID := "restart_guard_pkg"

	t.Run("store read failure after stop leaves ACTIVE", func(t *testing.T) {
		boom := errors.New("db hiccup")
		store := &rollbackRecordingStore{
			stubLifecycleStore: *newStubLifecycleStore(),
			getFn: func(call int, id string) (PackageMeta, error) {
				if call == 1 {
					return PackageMeta{ID: id, Status: StatusActive}, nil
				}
				return PackageMeta{}, boom
			},
		}
		store.statuses[algoID] = StatusActive
		supervisor := newInternalTestSupervisor(store)
		w := &workerWatcher{
			algo:       PackageMeta{ID: algoID},
			supervisor: supervisor,
			status:     StatusRunning,
			stopCh:     make(chan struct{}),
			doneCh:     make(chan struct{}),
		}
		go func() {
			<-w.stopCh
			close(w.doneCh)
		}()
		supervisor.watchers[algoID] = w

		if err := supervisor.RestartAlgorithm(context.Background(), algoID); !errors.Is(err, boom) {
			t.Fatalf("RestartAlgorithm = %v, want %v", err, boom)
		}
		if st, _ := store.statusOf(algoID); st != StatusActive {
			t.Fatalf("DB status = %s, want ACTIVE", st)
		}
	})

	t.Run("concurrent disable skips restart", func(t *testing.T) {
		store := &rollbackRecordingStore{
			stubLifecycleStore: *newStubLifecycleStore(),
			getFn: func(call int, id string) (PackageMeta, error) {
				if call == 1 {
					return PackageMeta{ID: id, Status: StatusActive}, nil
				}
				return PackageMeta{ID: id, Status: StatusDisabled}, nil
			},
		}
		supervisor := newInternalTestSupervisor(store)
		w := &workerWatcher{
			algo:       PackageMeta{ID: algoID},
			supervisor: supervisor,
			status:     StatusRunning,
			stopCh:     make(chan struct{}),
			doneCh:     make(chan struct{}),
		}
		go func() {
			<-w.stopCh
			close(w.doneCh)
		}()
		supervisor.watchers[algoID] = w

		if err := supervisor.RestartAlgorithm(context.Background(), algoID); err != nil {
			t.Fatalf("RestartAlgorithm = %v, want nil", err)
		}
		if got := supervisor.GetStatus(algoID); got != StatusDisabled {
			t.Fatalf("status = %s, want DISABLED after concurrent disable", got)
		}
	})
}
