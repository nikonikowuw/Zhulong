package algorunner

// Asynchronous face gallery snapshot pushes and periodic reconciliation.

import (
	"context"
	"fmt"
	"strconv"
	"time"

	"go.uber.org/zap"
)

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

	s.mu.RLock()
	stopping := s.stopping || isChanClosed(s.stopCh)
	if !stopping {
		s.gallerySyncWG.Add(1)
	}
	s.mu.RUnlock()
	if stopping {
		return
	}

	go func() {
		defer s.gallerySyncWG.Done()
		s.pushGalleryUntilDelivered(provider, broadcaster, gallerySyncRetryInterval, gallerySyncAttempts)
	}()
}

func (s *Supervisor) waitGallerySyncs(timeout time.Duration) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.gallerySyncWG.Wait()
	}()
	if timeout <= 0 {
		timeout = stopAlgorithmTimeout
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		s.logger.Debug("gallery sync goroutine still finishing at shutdown")
	}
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

		timer := time.NewTimer(retryInterval)
		select {
		case <-timer.C:
		case <-s.stopCh:
			timer.Stop()
			// 停机打断的重试不是故障：下一个 runner 起来时会再走一遍。
			return
		}
		timer.Stop()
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
		if republish >= followUps || broadcaster.Generation() == generation || isChanClosed(s.stopCh) {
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
	s.mu.RLock()
	stopCh := s.stopCh
	s.mu.RUnlock()
	if isChanClosed(stopCh) {
		return nil, "", 0, context.Canceled
	}

	ctx, cancel := context.WithTimeout(context.Background(), gallerySyncTimeout)
	defer cancel()
	if stopCh != nil {
		stopDone := make(chan struct{})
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
	alive := 0
	for _, w := range s.snapshotWatchers() {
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
	done := s.galleryReconcileDone
	s.mu.RUnlock()
	if !started || done == nil {
		return
	}

	select {
	case <-done:
	case <-time.After(stopAlgorithmTimeout):
		// The loop is mid-push, and one push is bounded by gallerySyncTimeout
		// rather than by the shutdown budget. Say so instead of stalling the
		// caller for it; the snapshot in flight targets a runner that is being
		// torn down anyway.
		s.logger.Debug("gallery reconcile loop still finishing a snapshot push at shutdown")
	}
}
