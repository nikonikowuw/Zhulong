package algorunner

// Task configuration seeding pushed to broker caches before spawning runners.

import (
	"context"

	"go.uber.org/zap"
)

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
