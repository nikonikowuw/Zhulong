package storage

// Emergency Phase 3 alarm snapshot eviction and unreferenced clip release.

import (
	"context"
	"strings"
	"time"

	"go.uber.org/zap"
)

// runPhase3 runs only under emergency pressure after Phase 2 exhausted normal
// candidates. It evicts the oldest alarm snapshots (and immediately releases
// any event clip that becomes exclusively owned by evicted alarms), skipping
// anything carrying the manual "_locked" marker.
func (c *CleanerEngine) runPhase3(
	ctx context.Context,
	scope pruneScope,
	skipped []pruneUnit,
) (pruneOutcome, PruneStopReason) {
	var outcome pruneOutcome
	if len(skipped) == 0 {
		return outcome, PruneStopCandidatesExhausted
	}

	reached, err := c.stopReached(scope)
	if err != nil {
		c.logger.Warn("capacity stop probe failed before emergency alarm eviction", zap.Error(err))
		return outcome, PruneStopCandidatesExhausted
	}
	if reached {
		outcome.stopped = true
		return outcome, PruneStopTargetReached
	}

	alarmSnapshots := make([]pruneUnit, 0)
	clipRecordings := make([]pruneUnit, 0)
	clipUnits := make(map[string]pruneUnit)
	for _, unit := range skipped {
		if len(unit.files) == 0 || isManuallyLocked(unit) {
			continue
		}
		switch unit.kind {
		case unitSnapshot:
			alarmSnapshots = append(alarmSnapshots, unit)
		case unitRecording:
			if strings.HasPrefix(unit.id, "evt-") && len(unit.id) > len("evt-") {
				clipRecordings = append(clipRecordings, unit)
				clipID := strings.TrimPrefix(unit.id, "evt-")
				clipUnits[clipID] = unit
			}
		}
	}
	sortUnitsOldestFirst(alarmSnapshots)
	sortUnitsOldestFirst(clipRecordings)

	deletedAlarmSet := make(map[string]bool)
	handledClips := make(map[string]bool)
	batchSize := c.batchSize
	if batchSize <= 0 {
		batchSize = defaultPruneBatchSize
	}

	if scope.evidenceGuard != nil {
		for start := 0; start < len(alarmSnapshots); start += batchSize {
			if ctx.Err() != nil {
				outcome.canceled = true
				return outcome, PruneStopContextCanceled
			}
			end := min(start+batchSize, len(alarmSnapshots))
			batch := alarmSnapshots[start:end]

			ids := make([]string, 0, len(batch))
			for _, unit := range batch {
				ids = appendUnique(ids, unit.id)
			}
			confirmedAlarms, guardErr := scope.evidenceGuard(ctx, ids)
			if guardErr != nil {
				c.logger.Error("emergency alarm eviction: evidence guard failed; stopping snapshot eviction",
					zap.Error(guardErr),
				)
				break
			}

			var batchAlarmIDs []string
			for _, id := range ids {
				if confirmedAlarms[id] {
					batchAlarmIDs = append(batchAlarmIDs, id)
				}
			}

			var alarmClips map[string]string
			if scope.alarmHelper != nil && len(batchAlarmIDs) > 0 {
				var lookupErr error
				alarmClips, lookupErr = scope.alarmHelper.AlarmClipIDs(ctx, batchAlarmIDs)
				if lookupErr != nil {
					c.logger.Warn("emergency alarm eviction: clip lookup failed; skipping inline clip delete (fallback sweep still guards references)",
						zap.Error(lookupErr),
					)
				}
			}

			for _, unit := range batch {
				if ctx.Err() != nil {
					outcome.canceled = true
					return outcome, PruneStopContextCanceled
				}
				// Only evict units confirmed to belong to alarms; non-alarm
				// snapshots locked by an operator stay untouched.
				if !confirmedAlarms[unit.id] {
					continue
				}

				deleted, freed, allGone := c.removeUnitFiles(unit, true)
				outcome.deleted += deleted
				outcome.freed += freed
				outcome.deletedAlarmFiles += deleted
				outcome.deletedAlarmBytes += freed
				if allGone {
					outcome.deletedAlarmIDs = appendUnique(outcome.deletedAlarmIDs, unit.id)
					deletedAlarmSet[unit.id] = true
					ts := unit.oldest.UTC()
					if outcome.evictedAlarmUpTo == nil || ts.After(*outcome.evictedAlarmUpTo) {
						outcome.evictedAlarmUpTo = &ts
					}
				}

				// If this alarm owned an event clip exclusively (after
				// excluding alarms already evicted this cycle), drop the clip
				// immediately so one multi-MB mp4 can recover the disk before
				// evicting hundreds more alarm snapshots.
				if allGone && scope.alarmHelper != nil && alarmClips != nil {
					if clipID := alarmClips[unit.id]; clipID != "" && !handledClips[clipID] {
						if clipUnit, ok := clipUnits[clipID]; ok {
							if c.tryEvictUnreferencedClip(ctx, scope, clipID, clipUnit, deletedAlarmSet, &outcome) {
								handledClips[clipID] = true
							}
						}
					}
				}

				reached, probeErr := c.stopReached(scope)
				if probeErr != nil {
					c.logger.Warn("capacity stop probe failed after evicting an alarm unit", zap.Error(probeErr))
					return outcome, PruneStopCandidatesExhausted
				}
				if reached {
					outcome.stopped = true
					return outcome, PruneStopTargetReached
				}
			}

			if c.batchSleep > 0 {
				timer := time.NewTimer(c.batchSleep)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
					outcome.canceled = true
					return outcome, PruneStopContextCanceled
				}
			}
		}
	}

	// Fallback sweep for locked evt-* clips that are no longer referenced by
	// any surviving alarm (for example, orphan alarm clips).
	if scope.alarmHelper != nil && len(clipRecordings) > 0 {
		for start := 0; start < len(clipRecordings); start += batchSize {
			if ctx.Err() != nil {
				outcome.canceled = true
				return outcome, PruneStopContextCanceled
			}
			end := min(start+batchSize, len(clipRecordings))
			batch := clipRecordings[start:end]

			clipIDs := make([]string, 0, len(batch))
			for _, unit := range batch {
				clipID := strings.TrimPrefix(unit.id, "evt-")
				if !handledClips[clipID] {
					clipIDs = appendUnique(clipIDs, clipID)
				}
			}
			if len(clipIDs) == 0 {
				continue
			}

			referenced, refErr := scope.alarmHelper.ReferencedClipIDs(ctx, clipIDs, deletedAlarmSet)
			if refErr != nil {
				c.logger.Error("emergency alarm eviction: clip reference guard failed; protecting remaining clips",
					zap.Error(refErr),
				)
				break
			}

			for _, unit := range batch {
				if ctx.Err() != nil {
					outcome.canceled = true
					return outcome, PruneStopContextCanceled
				}
				clipID := strings.TrimPrefix(unit.id, "evt-")
				if handledClips[clipID] || referenced[clipID] {
					continue
				}
				deleted, freed, allGone := c.removeUnitFiles(unit, true)
				outcome.deleted += deleted
				outcome.freed += freed
				outcome.deletedAlarmFiles += deleted
				outcome.deletedAlarmBytes += freed
				if allGone {
					outcome.deletedAlarmClipIDs = appendUnique(outcome.deletedAlarmClipIDs, clipID)
					handledClips[clipID] = true
				}

				reached, probeErr := c.stopReached(scope)
				if probeErr != nil {
					c.logger.Warn("capacity stop probe failed after evicting an orphan alarm clip", zap.Error(probeErr))
					return outcome, PruneStopCandidatesExhausted
				}
				if reached {
					outcome.stopped = true
					return outcome, PruneStopTargetReached
				}
			}
		}
	}

	return outcome, PruneStopCandidatesExhausted
}

func (c *CleanerEngine) tryEvictUnreferencedClip(
	ctx context.Context,
	scope pruneScope,
	clipID string,
	clipUnit pruneUnit,
	deletedAlarmSet map[string]bool,
	outcome *pruneOutcome,
) bool {
	referenced, err := scope.alarmHelper.ReferencedClipIDs(ctx, []string{clipID}, deletedAlarmSet)
	if err != nil {
		c.logger.Warn("emergency alarm eviction: clip reference check failed; keeping clip",
			zap.String("clip_id", clipID),
			zap.Error(err),
		)
		return false
	}
	if referenced[clipID] {
		return false
	}

	deleted, freed, allGone := c.removeUnitFiles(clipUnit, true)
	outcome.deleted += deleted
	outcome.freed += freed
	outcome.deletedAlarmFiles += deleted
	outcome.deletedAlarmBytes += freed
	if allGone {
		outcome.deletedAlarmClipIDs = appendUnique(outcome.deletedAlarmClipIDs, clipID)
		return true
	}
	return false
}
