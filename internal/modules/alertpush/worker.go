package alertpush

// Per-destination event delivery queue and heartbeat loop.

import (
	"context"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/contracts/eventtypes"
)

type destinationWorkerOptions struct {
	dest                    *AlertDestination
	sender                  Sender
	filter                  destinationFilter
	fingerprint             string
	heartbeatInterval       time.Duration
	noJitter                bool
	failureBackoffThreshold int64
	failureBackoffBase      time.Duration
	failureBackoffMax       time.Duration
	snapshotProvider        HeartbeatSnapshotProvider
	publicBaseURL           string
	seqCounter              *atomic.Uint64
	sourceResolver          SourceResolver
	onWillStale             func()
	initialStatus           *AlertDestinationStatus
	logger                  *zap.Logger
}

type destinationWorker struct {
	id                      string
	name                    string
	channelType             string
	eventsEnabled           bool
	heartbeatEnabled        bool
	heartbeatInterval       time.Duration
	noJitter                bool
	failureBackoffThreshold int64
	failureBackoffBase      time.Duration
	failureBackoffMax       time.Duration
	snapshotProvider        HeartbeatSnapshotProvider
	publicBaseURL           string
	seqCounter              *atomic.Uint64
	sourceResolver          SourceResolver
	onWillStale             func()
	filter                  destinationFilter
	sender                  Sender
	queue                   chan queuedEvent
	backoffResetCh          chan struct{}
	// enqueueMu makes seq assignment and enqueue one step, so concurrent Dispatch calls
	// cannot reorder sequence numbers inside the queue.
	enqueueMu           sync.Mutex
	totalDispatched     atomic.Int64
	dropped             atomic.Int64
	state               atomic.Value // string
	lastError           atomic.Value // string
	lastAttemptAt       atomic.Pointer[time.Time]
	lastSuccessAt       atomic.Pointer[time.Time]
	lastFailureAt       atomic.Pointer[time.Time]
	consecutiveFailures atomic.Int64
	fingerprint         string
	started             atomic.Bool
	suppressOffline     atomic.Bool
	stopOnce            sync.Once
	stopCh              chan struct{}
	wg                  sync.WaitGroup
	doneCh              chan struct{}
	logger              *zap.Logger
}

func newDestinationWorker(opts destinationWorkerOptions) *destinationWorker {
	eventsEnabled := opts.dest.EventsEnabled
	heartbeatEnabled := opts.dest.HeartbeatEnabled
	if !eventsEnabled && !heartbeatEnabled {
		// Legacy unit test struct literals omit both capability flags; treat as events-only.
		eventsEnabled = true
	}

	hbInterval := opts.heartbeatInterval
	if hbInterval <= 0 {
		hbInterval = time.Duration(DefaultHeartbeatIntervalSeconds) * time.Second
	}

	seqCounter := opts.seqCounter
	if seqCounter == nil {
		seqCounter = &atomic.Uint64{}
	}

	backoffThreshold := opts.failureBackoffThreshold
	if backoffThreshold <= 0 {
		backoffThreshold = defaultFailureBackoffThreshold
	}
	backoffBase := opts.failureBackoffBase
	if backoffBase <= 0 {
		backoffBase = defaultFailureBackoffBase
	}
	backoffMax := opts.failureBackoffMax
	if backoffMax <= 0 {
		backoffMax = defaultFailureBackoffMax
	}

	w := &destinationWorker{
		id:                      opts.dest.ID,
		name:                    opts.dest.Name,
		channelType:             opts.dest.ChannelType,
		eventsEnabled:           eventsEnabled,
		heartbeatEnabled:        heartbeatEnabled,
		heartbeatInterval:       hbInterval,
		noJitter:                opts.noJitter,
		failureBackoffThreshold: backoffThreshold,
		failureBackoffBase:      backoffBase,
		failureBackoffMax:       backoffMax,
		snapshotProvider:        opts.snapshotProvider,
		publicBaseURL:           opts.publicBaseURL,
		seqCounter:              seqCounter,
		sourceResolver:          opts.sourceResolver,
		onWillStale:             opts.onWillStale,
		filter:                  opts.filter,
		sender:                  opts.sender,
		queue:                   make(chan queuedEvent, workerQueueCapacity),
		backoffResetCh:          make(chan struct{}, 1),
		fingerprint:             opts.fingerprint,
		stopCh:                  make(chan struct{}),
		doneCh:                  make(chan struct{}),
		logger:                  opts.logger.With(zap.String("destination_id", opts.dest.ID)),
	}

	initialState := StateUnverified
	if opts.dest.ChannelType == ChannelTypeMQTT {
		initialState = StateConnecting
	}
	w.state.Store(initialState)
	w.lastError.Store("")

	// Carry forward cumulative counters and historical timestamps across hot-reloads
	// while resetting health state so updated config is evaluated cleanly.
	if st := opts.initialStatus; st != nil {
		w.inheritStatus(*st)
	}
	return w
}

// inheritStatus merges cumulative counters and historical timestamps from a retired
// worker (after its drain completes) without clobbering any drops already accrued while
// the replacement worker waited to start.
func (w *destinationWorker) inheritStatus(st AlertDestinationStatus) {
	if st.TotalDispatched > 0 {
		w.totalDispatched.Add(st.TotalDispatched)
	}
	if st.Dropped > 0 {
		w.dropped.Add(st.Dropped)
	}
	if st.LastAttemptAt != nil && w.lastAttemptAt.Load() == nil {
		t := *st.LastAttemptAt
		w.lastAttemptAt.Store(&t)
	}
	if st.LastSuccessAt != nil && w.lastSuccessAt.Load() == nil {
		t := *st.LastSuccessAt
		w.lastSuccessAt.Store(&t)
	}
	if st.LastFailureAt != nil && w.lastFailureAt.Load() == nil {
		t := *st.LastFailureAt
		w.lastFailureAt.Store(&t)
	}
}

func (w *destinationWorker) start() {
	if !w.started.CompareAndSwap(false, true) {
		return
	}

	hbCtx, hbCancel := context.WithCancel(context.Background())
	hbStopDone := make(chan struct{})
	go func() {
		defer close(hbStopDone)
		select {
		case <-w.stopCh:
			hbCancel()
		case <-hbCtx.Done():
		}
	}()

	if mqttSender, ok := w.sender.(*MQTTSender); ok {
		w.initMQTTConnection(hbCtx, mqttSender)
	}

	w.wg.Add(1)
	go w.runEvents()

	if w.heartbeatEnabled {
		w.wg.Add(1)
		go w.runHeartbeats(hbCtx)
	}

	go func() {
		w.wg.Wait()
		hbCancel()
		<-hbStopDone
		w.closeSender()
		close(w.doneCh)
	}()
}

func (w *destinationWorker) initMQTTConnection(stopCtx context.Context, mqttSender *MQTTSender) {
	mqttSender.SetConnectionHooks(
		func() {
			w.recordSuccess()
		},
		func(lostErr error) {
			reason := classifyError(lostErr)
			if reason == "" {
				reason = "not_connected"
			}
			w.recordFailure(reason)
			w.logger.Warn("mqtt broker connection lost",
				zap.String("reason", reason),
				zap.Error(lostErr),
			)
		},
	)

	if mqttSender.IsConnected() {
		w.recordSuccess()
		return
	}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		if connectErr := mqttSender.ConnectContext(stopCtx); connectErr != nil {
			if stopCtx.Err() != nil {
				return
			}
			reason := classifyError(connectErr)
			w.recordFailure(reason)
			w.logger.Debug("initial mqtt connect attempt failed", zap.Error(connectErr))
		}
	}()
}

func (w *destinationWorker) runEvents() {
	defer w.wg.Done()

	// Bind in-flight deliveries and retirement drain to a single bounded grace window
	// after stopCh closes so slow Webhook retries (up to 92s) can never breach the
	// host's 60s shutdown timeout.
	eventCtx, eventCancel := context.WithCancel(context.Background())
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		select {
		case <-w.stopCh:
			timer := time.NewTimer(retirementDrainTimeout)
			defer timer.Stop()
			select {
			case <-timer.C:
				eventCancel()
			case <-eventCtx.Done():
			}
		case <-eventCtx.Done():
		}
	}()
	defer func() {
		eventCancel()
		<-watcherDone
	}()

	for {
		if cooldown := w.failureCooldownDuration(); cooldown > 0 {
			timer := time.NewTimer(cooldown)
			select {
			case <-w.stopCh:
				timer.Stop()
				w.drainQueuedEvents(eventCtx)
				return
			case <-w.backoffResetCh:
				timer.Stop()
			case <-timer.C:
			}
		}

		select {
		case <-w.stopCh:
			w.drainQueuedEvents(eventCtx)
			return
		case qe := <-w.queue:
			ctx, cancel := context.WithTimeout(eventCtx, w.eventSendBudget())
			err := w.sender.Send(ctx, w.delivery(ctx, qe))
			cancel()

			switch {
			case err == nil:
				w.totalDispatched.Add(1)
				w.recordSuccess()
			case eventCtx.Err() != nil:
				w.logger.Debug("in-flight dispatch canceled on worker shutdown", zap.Error(err))
			default:
				reason := classifyError(err)
				w.recordFailure(reason)
				w.logger.Warn("destination dispatch failed", zap.Error(err))
			}
		}
	}
}

func (w *destinationWorker) failureCooldownDuration() time.Duration {
	failures := w.consecutiveFailures.Load()
	if failures < w.failureBackoffThreshold {
		return 0
	}
	shift := failures - w.failureBackoffThreshold
	if shift > 10 {
		shift = 10
	}
	delay := w.failureBackoffBase << shift
	if delay <= 0 || delay > w.failureBackoffMax {
		return w.failureBackoffMax
	}
	return delay
}

func (w *destinationWorker) drainQueuedEvents(eventCtx context.Context) {
	drainCtx, cancel := context.WithTimeout(eventCtx, retirementDrainTimeout)
	defer cancel()
	for {
		if drainCtx.Err() != nil {
			w.discardRemainingQueueOnTimeout()
			return
		}
		select {
		case qe := <-w.queue:
			if err := w.sender.Send(drainCtx, w.delivery(drainCtx, qe)); err != nil {
				w.logger.Debug("failed to send drained event on retirement", zap.Error(err))
			} else {
				w.totalDispatched.Add(1)
			}
		case <-drainCtx.Done():
			w.discardRemainingQueueOnTimeout()
			return
		default:
			return
		}
	}
}

func (w *destinationWorker) discardRemainingQueueOnTimeout() {
	var discarded int64
	for {
		select {
		case <-w.queue:
			discarded++
		default:
			if discarded > 0 {
				w.dropped.Add(discarded)
				w.logger.Warn("dropped queued events after retirement drain timeout",
					zap.Int64("dropped_count", discarded),
				)
			}
			return
		}
	}
}

// enqueue assigns the next sequence number and queues the event without blocking. When
// the queue is full the oldest event is dropped; its sequence number becomes a gap the
// receiver can observe.
func (w *destinationWorker) enqueue(ev eventtypes.AlarmEvent) {
	w.enqueueMu.Lock()
	defer w.enqueueMu.Unlock()

	qe := queuedEvent{ev: ev, seq: w.seqCounter.Add(1)}
	select {
	case w.queue <- qe:
		return
	default:
	}
	select {
	case <-w.queue:
		w.dropped.Add(1)
	default:
	}
	select {
	case w.queue <- qe:
	default:
		w.dropped.Add(1)
	}
}

// delivery resolves source metadata off the Dispatch hot path. The lookup gets its own
// short deadline derived from parent so it can neither outlive the send nor stall it.
func (w *destinationWorker) delivery(parent context.Context, qe queuedEvent) Delivery {
	d := Delivery{Event: qe.ev, Seq: qe.seq}
	if w.sourceResolver == nil {
		return d
	}
	ctx, cancel := context.WithTimeout(parent, sourceResolveTimeout)
	defer cancel()
	d.Source = w.sourceResolver.ResolveSource(ctx, qe.ev.CameraID, qe.ev.AlgorithmID)
	return d
}

func (w *destinationWorker) runHeartbeats(stopCtx context.Context) {
	defer w.wg.Done()

	var prevErrReason string
	timer := time.NewTimer(w.initialHeartbeatDelay())
	defer timer.Stop()

	for {
		select {
		case <-w.stopCh:
			return
		case <-timer.C:
			if mqttSender, ok := w.sender.(*MQTTSender); ok && mqttSender.hasStaleWillDeviceID() {
				if w.onWillStale != nil {
					w.onWillStale()
					timer.Reset(min(5*time.Second, w.nextHeartbeatDelay()))
					continue
				}
			}

			sendCtx, cancel := context.WithTimeout(stopCtx, w.heartbeatSendBudget())
			snap := resolveHeartbeatSnapshot(sendCtx, w.snapshotProvider, w.publicBaseURL)
			seq := w.seqCounter.Add(1)
			err := w.sender.SendHeartbeat(sendCtx, snap, seq)
			cancel()

			if stopCtx.Err() != nil {
				return
			}

			prevErrReason = w.recordHeartbeatOutcome(err, prevErrReason)
			timer.Reset(w.nextHeartbeatDelay())
		}
	}
}

func (w *destinationWorker) recordHeartbeatOutcome(err error, prevReason string) string {
	if err == nil {
		w.recordSuccess()
		if prevReason != "" {
			w.logger.Info("destination heartbeat recovered")
		}
		return ""
	}

	reason := classifyError(err)
	w.recordFailure(reason)
	if prevReason != reason {
		w.logger.Warn("destination heartbeat failed",
			zap.String("reason", reason),
			zap.Error(err),
		)
		return reason
	}
	w.logger.Debug("destination heartbeat still failing",
		zap.String("reason", reason),
		zap.Error(err),
	)
	return reason
}

func (w *destinationWorker) recordSuccess() {
	now := time.Now().UTC()
	w.state.Store(StateConnected)
	w.lastError.Store("")
	w.consecutiveFailures.Store(0)
	w.lastAttemptAt.Store(&now)
	w.lastSuccessAt.Store(&now)
	select {
	case w.backoffResetCh <- struct{}{}:
	default:
	}
}

func (w *destinationWorker) recordFailure(reason string) {
	now := time.Now().UTC()
	w.state.Store(StateFailed)
	w.lastError.Store(reason)
	w.consecutiveFailures.Add(1)
	w.lastAttemptAt.Store(&now)
	w.lastFailureAt.Store(&now)
}

func (w *destinationWorker) eventSendBudget() time.Duration {
	if b, ok := w.sender.(timeoutBudgets); ok {
		if d := b.EventSendBudget(); d > 0 {
			return d
		}
	}
	return defaultSendBudget
}

func (w *destinationWorker) heartbeatSendBudget() time.Duration {
	if b, ok := w.sender.(timeoutBudgets); ok {
		if d := b.HeartbeatSendBudget(); d > 0 {
			return d
		}
	}
	return defaultSendBudget
}

func (w *destinationWorker) initialHeartbeatDelay() time.Duration {
	if w.noJitter {
		return 0
	}
	maxJitter := min(2*time.Second, w.heartbeatInterval/10)
	if maxJitter <= 0 {
		return 0
	}
	return time.Duration(rand.Int64N(int64(maxJitter)))
}

func (w *destinationWorker) nextHeartbeatDelay() time.Duration {
	if w.noJitter {
		return w.heartbeatInterval
	}
	window := w.heartbeatInterval / 20 // ±5%
	if window <= 0 {
		return w.heartbeatInterval
	}
	delta := rand.Int64N(int64(window)*2+1) - int64(window)
	return w.heartbeatInterval + time.Duration(delta)
}

func (w *destinationWorker) stopForReload() {
	w.suppressOffline.Store(true)
	w.stop()
}

func (w *destinationWorker) stop() {
	w.stopOnce.Do(func() {
		close(w.stopCh)
	})

	if w.started.Load() {
		<-w.doneCh
		return
	}
	w.closeSender()
}

func (w *destinationWorker) closeSender() {
	if w.sender == nil {
		return
	}
	if w.suppressOffline.Load() {
		if mqttSender, ok := w.sender.(*MQTTSender); ok {
			if closeErr := mqttSender.closeWithoutOffline(); closeErr != nil {
				w.logger.Debug("close destination mqtt sender on reload", zap.Error(closeErr))
			}
			return
		}
	}
	if closeErr := w.sender.Close(); closeErr != nil {
		w.logger.Debug("close destination sender", zap.Error(closeErr))
	}
}

func (w *destinationWorker) getStatus() AlertDestinationStatus {
	st, ok := w.state.Load().(string)
	if !ok || st == "" {
		st = StateUnverified
	}
	lastErr, ok := w.lastError.Load().(string)
	if !ok {
		lastErr = ""
	}

	return AlertDestinationStatus{
		State:               st,
		LastError:           lastErr,
		LastAttemptAt:       w.lastAttemptAt.Load(),
		LastSuccessAt:       w.lastSuccessAt.Load(),
		LastFailureAt:       w.lastFailureAt.Load(),
		ConsecutiveFailures: w.consecutiveFailures.Load(),
		TotalDispatched:     w.totalDispatched.Load(),
		Dropped:             w.dropped.Load(),
		Queued:              int64(len(w.queue)),
		QueueCapacity:       workerQueueCapacity,
	}
}
