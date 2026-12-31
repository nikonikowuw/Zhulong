package storage

// Disk cleanup engine orchestration, Phase 1/2 pruning, and evidence guard batching.

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// ErrCleanupInProgress is returned when a cleanup cycle is already running.
var ErrCleanupInProgress = errors.New("cleanup is already in progress")

// PruneTrigger names why a cleanup cycle started. It decides whether the high
// watermark gate applies: a manual or emergency run proceeds unconditionally,
// an automatic watermark run only when usage has reached the high watermark.
type PruneTrigger string

// Prune triggers recorded in CleanupSummary.TriggerReason.
const (
	PruneTriggerManual    PruneTrigger = "manual"
	PruneTriggerWatermark PruneTrigger = "watermark"
	PruneTriggerEmergency PruneTrigger = "emergency"
)

// PruneStatus is the outcome code reported in CleanupSummary.TargetStatus.
type PruneStatus string

// Prune outcomes reported in CleanupSummary.TargetStatus.
const (
	PruneStatusCompleted  PruneStatus = "completed"
	PruneStatusSkippedLow PruneStatus = "skipped_below_high_watermark"
)

// PruneStopReason explains why a cycle returned, especially when it deleted 0 files.
type PruneStopReason string

// Stop reasons reported in CleanupSummary.StopReason.
const (
	PruneStopTargetReached       PruneStopReason = "target_reached"
	PruneStopCandidatesExhausted PruneStopReason = "candidates_exhausted"
	PruneStopContextCanceled     PruneStopReason = "context_canceled"
	PruneStopSkippedBelowHigh    PruneStopReason = "skipped_below_high_watermark"
)

// EvidenceGuard reports whether a snapshot ID belongs to a high-value alarm
// record that must never be deleted by normal TTL or watermark eviction.
//
// It is deliberately a function type rather than a dependency on the record
// domain: storage only knows "this ID is protected", not why.
type EvidenceGuard func(ctx context.Context, ids []string) (map[string]bool, error)

// EmergencyAlarmHelper supplies read-only alarm/clip relationships for Phase 3
// emergency eviction when normal media is already exhausted. Errors fail closed
// so shared clips are never deleted by mistake.
type EmergencyAlarmHelper interface {
	// AlarmClipIDs maps alarm IDs to their optional event_clips.id.
	AlarmClipIDs(ctx context.Context, alarmIDs []string) (map[string]string, error)
	// ReferencedClipIDs reports which clip IDs are still referenced by any
	// alarm outside excludedAlarmIDs.
	ReferencedClipIDs(ctx context.Context, clipIDs []string, excludedAlarmIDs map[string]bool) (map[string]bool, error)
}

const (
	defaultPruneBatchSize  = 25
	defaultPruneBatchSleep = 50 * time.Millisecond
	defaultActiveFileGrace = 2 * time.Minute
	// lockMarkerSuffix names the sidecar file that protects a media file.
	lockMarkerSuffix = ".lock"
	// lockedNameInfix additionally protects files whose name carries the marker.
	lockedNameInfix = "_locked"
)

type candidateFile struct {
	path    string
	size    int64
	modTime time.Time
}

type pruneKind uint8

const (
	unitExport pruneKind = iota
	unitRecording
	unitSnapshot
)

// pruneUnit is an atomic deletion unit. A snapshot has one ID shared by its
// main/crop/face files; recordings and exports are only grouped for deletion.
type pruneUnit struct {
	kind      pruneKind
	id        string
	files     []candidateFile
	size      int64
	oldest    time.Time
	newest    time.Time
	protected bool
}

// pruneScope is the shared context of a single prune cycle. Phase 1 does not
// consult stopWhen; Phase 2 and Phase 3 do.
type pruneScope struct {
	mediaDir      string
	cfg           *StorageConfig
	totalBytes    uint64
	trigger       PruneTrigger
	stopWhen      func(*FSStats) bool
	evidenceGuard EvidenceGuard
	alarmHelper   EmergencyAlarmHelper
}

// pruneOutcome is the aggregate result of deleting one phase.
type pruneOutcome struct {
	deleted             int
	freed               int64
	protectedFiles      int
	protectedBytes      int64
	deletedSnapshotIDs  []string
	deletedAlarmIDs     []string
	deletedAlarmClipIDs []string
	deletedAlarmFiles   int
	deletedAlarmBytes   int64
	evictedAlarmUpTo    *time.Time
	skippedUnits        []pruneUnit
	probeFailed         bool
	stopped             bool
	canceled            bool
}

// CleanerEngine coordinates watermark hysteresis pruning and throttled file deletion.
type CleanerEngine struct {
	running    atomic.Bool
	logger     *zap.Logger
	inspector  PathInspector
	batchSize  int
	batchSleep time.Duration

	activeFileGrace time.Duration
	capacityProbe   func(path string) (*FSStats, error)

	guardMu       sync.RWMutex
	evidenceGuard EvidenceGuard
	alarmHelper   EmergencyAlarmHelper

	// fileRemover is an optional hook for testing.
	fileRemover func(path string) error
}

// CleanerOptions allows customization of batching, throttling, activity grace,
// and the lightweight capacity probe.
//
// The zero value keeps every default. BatchSleep and ActiveFileGrace are
// pointers so "not set" (nil) can be told apart from an explicit zero: a caller
// that only tunes BatchSize must not silently lose the ext4 journal-friendly
// throttle or the active-file guard.
type CleanerOptions struct {
	BatchSize       int
	BatchSleep      *time.Duration
	ActiveFileGrace *time.Duration
	CapacityProbe   func(path string) (*FSStats, error)
}

// NewCleanerEngine creates a new hysteresis cleaner engine.
func NewCleanerEngine(inspector PathInspector, logger *zap.Logger, opts ...CleanerOptions) *CleanerEngine {
	if logger == nil {
		logger = zap.NewNop()
	}

	engine := &CleanerEngine{
		logger:          logger,
		inspector:       inspector,
		batchSize:       defaultPruneBatchSize,
		batchSleep:      defaultPruneBatchSleep,
		activeFileGrace: defaultActiveFileGrace,
		fileRemover:     os.Remove,
	}
	if inspector != nil {
		// Tests construct the engine with their mock inspector; production wiring
		// overrides this with the statfs-only probe via CleanerOptions.
		engine.capacityProbe = inspector.InspectFS
	}

	for _, opt := range opts {
		if opt.BatchSize > 0 {
			engine.batchSize = opt.BatchSize
		}
		if opt.BatchSleep != nil {
			engine.batchSleep = *opt.BatchSleep
		}
		if opt.ActiveFileGrace != nil {
			engine.activeFileGrace = *opt.ActiveFileGrace
		}
		if opt.CapacityProbe != nil {
			engine.capacityProbe = opt.CapacityProbe
		}
	}

	return engine
}

// IsCleaning reports whether a background or manual cleanup run is currently executing.
func (c *CleanerEngine) IsCleaning() bool {
	return c.running.Load()
}

// SetEvidenceGuard installs the optional alarm-evidence guard.
func (c *CleanerEngine) SetEvidenceGuard(guard EvidenceGuard) {
	if c == nil {
		return
	}
	c.guardMu.Lock()
	c.evidenceGuard = guard
	c.guardMu.Unlock()
}

func (c *CleanerEngine) currentEvidenceGuard() EvidenceGuard {
	if c == nil {
		return nil
	}
	c.guardMu.RLock()
	defer c.guardMu.RUnlock()

	return c.evidenceGuard
}

// SetEmergencyAlarmHelper installs the optional read-only alarm/clip lookup
// used by Phase 3 emergency eviction.
func (c *CleanerEngine) SetEmergencyAlarmHelper(helper EmergencyAlarmHelper) {
	if c == nil {
		return
	}
	c.guardMu.Lock()
	c.alarmHelper = helper
	c.guardMu.Unlock()
}

func (c *CleanerEngine) currentEmergencyAlarmHelper() EmergencyAlarmHelper {
	if c == nil {
		return nil
	}
	c.guardMu.RLock()
	defer c.guardMu.RUnlock()

	return c.alarmHelper
}

// RunPrune executes a prune cycle based on the configured watermarks and
// retention policies.
//
// Phase 1 (TTL-expired exports/recordings/snapshots) always runs to completion;
// Phase 2 (unexpired recordings/snapshots) runs while its stop predicate is not
// satisfied; Phase 3 only runs during emergency pressure after Phase 2 exhausts
// all normal candidates, evicting the oldest non-_locked alarms and their
// exclusive event clips until space recovers.
func (c *CleanerEngine) RunPrune(
	ctx context.Context,
	mediaDir string,
	cfg *StorageConfig,
	trigger PruneTrigger,
) (*CleanupSummary, error) {
	if c == nil || c.inspector == nil {
		return nil, errors.New("storage cleaner is not configured")
	}
	if cfg == nil {
		return nil, errors.New("storage config is nil")
	}
	if !c.running.CompareAndSwap(false, true) {
		return nil, ErrCleanupInProgress
	}
	defer c.running.Store(false)

	startTime := time.Now()
	now := startTime.UTC()
	summary := &CleanupSummary{
		TriggerReason:      trigger,
		DeletedSnapshotIDs: []string{},
	}

	stats, err := c.inspector.InspectFS(mediaDir)
	if err != nil {
		return nil, fmt.Errorf("inspect filesystem before prune: %w", err)
	}

	usage := usagePercent(stats)
	if trigger == PruneTriggerWatermark && usage < cfg.HighWatermarkPercent {
		summary.StopReason = PruneStopSkippedBelowHigh
		summary.finish(startTime, PruneStatusSkippedLow)
		return summary, nil
	}

	c.logger.Info("starting storage cleanup cycle",
		zap.String("reason", string(trigger)),
		zap.Int("current_usage", usage),
		zap.Int("target_low", cfg.LowWatermarkPercent),
		zap.Uint64("free_bytes", stats.FreeBytes),
	)

	exportUnits := c.collectExportUnits(mediaDir, time.Duration(cfg.ExportsRetentionHours)*time.Hour, now)
	snapshotExpired, snapshotUnexpired := c.collectGroupedUnits(
		filepath.Join(mediaDir, "snapshots"),
		unitSnapshot,
		time.Duration(cfg.SnapshotsRetentionDays)*24*time.Hour,
		now,
	)
	recordingExpired, recordingUnexpired := c.collectGroupedUnits(
		filepath.Join(mediaDir, "recordings"),
		unitRecording,
		time.Duration(cfg.RecordingsRetentionDays)*24*time.Hour,
		now,
	)

	scope := pruneScope{
		mediaDir:      mediaDir,
		cfg:           cfg,
		totalBytes:    stats.TotalBytes,
		trigger:       trigger,
		stopWhen:      c.stopPredicate(cfg, stats.TotalBytes, trigger),
		evidenceGuard: c.currentEvidenceGuard(),
		alarmHelper:   c.currentEmergencyAlarmHelper(),
	}

	// Phase 1: all expired media, regardless of capacity stop.
	phase1 := make([]pruneUnit, 0, len(exportUnits)+len(recordingExpired)+len(snapshotExpired))
	phase1 = append(phase1, exportUnits...)
	phase1 = append(phase1, recordingExpired...)
	phase1 = append(phase1, snapshotExpired...)
	phase1Outcome := c.deleteUnits(
		ctx,
		phase1,
		scope,
		false,
	)
	summary.mergeOutcome(phase1Outcome)

	if phase1Outcome.canceled || ctx.Err() != nil {
		summary.StopReason = PruneStopContextCanceled
	}

	var skippedUnits []pruneUnit
	skippedUnits = append(skippedUnits, phase1Outcome.skippedUnits...)
	phase2ProbeFailed := false

	if summary.StopReason == "" {
		phase2 := make([]pruneUnit, 0, len(recordingUnexpired)+len(snapshotUnexpired))
		phase2 = append(phase2, recordingUnexpired...)
		phase2 = append(phase2, snapshotUnexpired...)
		outcome, stopReason := c.runPhase2(ctx, scope, phase2)
		summary.mergeOutcome(outcome)
		skippedUnits = append(skippedUnits, outcome.skippedUnits...)
		phase2ProbeFailed = outcome.probeFailed
		summary.StopReason = stopReason
	}

	if trigger == PruneTriggerEmergency &&
		summary.StopReason == PruneStopCandidatesExhausted &&
		!phase2ProbeFailed &&
		ctx.Err() == nil &&
		!emergencyReserveInfeasible(scope.cfg, scope.totalBytes) {
		phase3Outcome, phase3Stop := c.runPhase3(ctx, scope, skippedUnits)
		summary.mergeOutcome(phase3Outcome)
		summary.StopReason = phase3Stop
	}

	summary.finish(startTime, PruneStatusCompleted)

	if summary.DeletedAlarmFiles > 0 || len(summary.DeletedAlarmIDs) > 0 {
		fields := []zap.Field{
			zap.Int("deleted_alarms", len(summary.DeletedAlarmIDs)),
			zap.Int("deleted_alarm_clips", len(summary.DeletedAlarmClipIDs)),
			zap.Int("deleted_alarm_files", summary.DeletedAlarmFiles),
			zap.Int64("freed_alarm_bytes", summary.DeletedAlarmBytes),
			zap.String("stop_reason", string(summary.StopReason)),
		}
		if summary.EvictedAlarmUpTo != nil {
			fields = append(fields, zap.Time("evicted_up_to", *summary.EvictedAlarmUpTo))
		}
		c.logger.Warn("emergency alarm eviction completed", fields...)
	}

	c.logger.Info("finished storage cleanup cycle",
		zap.String("reason", string(trigger)),
		zap.Int("deleted_files", summary.DeletedFiles),
		zap.Int64("freed_bytes", summary.FreedBytes),
		zap.Int("protected_files", summary.ProtectedFiles),
		zap.Int64("protected_bytes", summary.ProtectedBytes),
		zap.String("stop_reason", string(summary.StopReason)),
		zap.Int64("duration_ms", summary.DurationMs),
	)

	return summary, nil
}

func (c *CleanerEngine) runPhase2(
	ctx context.Context,
	scope pruneScope,
	units []pruneUnit,
) (pruneOutcome, PruneStopReason) {
	if scope.trigger == PruneTriggerEmergency && emergencyReserveInfeasible(scope.cfg, scope.totalBytes) {
		// Deleting unexpired media cannot make free >= minFree on this
		// volume. Do not wipe the disk in a futile attempt; the gate stays
		// latched and the startup warning points at the bad configuration.
		c.logger.Warn("emergency reserve is not feasible for this volume; skipping capacity eviction",
			zap.Int64("emergency_stop_min_mb", scope.cfg.EmergencyStopMinMB),
			zap.Uint64("volume_total_bytes", scope.totalBytes),
		)
		return pruneOutcome{}, PruneStopCandidatesExhausted
	}

	// Phase 2: capacity pressure, with a pre-check before the first unit.
	outcome := c.deleteUnits(
		ctx,
		units,
		scope,
		true,
	)
	switch {
	case outcome.canceled:
		return outcome, PruneStopContextCanceled
	case outcome.stopped:
		return outcome, PruneStopTargetReached
	default:
		return outcome, PruneStopCandidatesExhausted
	}
}

func (c *CleanerEngine) stopPredicate(cfg *StorageConfig, totalBytes uint64, trigger PruneTrigger) func(*FSStats) bool {
	if trigger == PruneTriggerEmergency {
		return emergencyTarget(cfg, totalBytes)
	}

	return lowWatermarkTarget(cfg.LowWatermarkPercent)
}

func (c *CleanerEngine) stopReached(scope pruneScope) (bool, error) {
	if scope.stopWhen == nil {
		return false, nil
	}
	if c.capacityProbe == nil {
		return false, errors.New("capacity probe is not configured")
	}

	stats, err := c.capacityProbe(scope.mediaDir)
	if err != nil {
		return false, err
	}
	if stats == nil {
		return false, errors.New("capacity probe returned nil stats")
	}

	return scope.stopWhen(stats), nil
}

// deleteUnits removes one phase of units in batches. phase 1 passes
// checkStop=false; phase 2 passes true.
func (c *CleanerEngine) deleteUnits(
	ctx context.Context,
	units []pruneUnit,
	scope pruneScope,
	checkStop bool,
) pruneOutcome {
	var outcome pruneOutcome

	if checkStop {
		reached, err := c.stopReached(scope)
		if err != nil {
			c.logger.Warn("capacity stop probe failed; refusing to delete more media",
				zap.Error(err),
			)
			// A failed probe is not "target reached": keep the stop reason at
			// candidates_exhausted so the service backs off instead of resetting,
			// and record probeFailed so Phase 3 does not evict alarms early.
			outcome.probeFailed = true
			return outcome
		}
		if reached {
			outcome.stopped = true
			return outcome
		}
	}

	batchSize := c.batchSize
	if batchSize <= 0 {
		batchSize = defaultPruneBatchSize
	}

	for start := 0; start < len(units); start += batchSize {
		end := start + batchSize
		if end > len(units) {
			end = len(units)
		}
		batch := units[start:end]
		guardProtected := c.guardBatch(ctx, batch, scope.evidenceGuard)

		for _, unit := range batch {
			if ctx.Err() != nil {
				outcome.canceled = true
				return outcome
			}

			isMarkedProtected := unit.protected || guardProtected[unit.id]
			if unit.kind != unitExport && (isMarkedProtected || c.unitProtected(unit)) {
				outcome.protectedFiles += len(unit.files)
				outcome.protectedBytes += unit.size
				outcome.skippedUnits = append(outcome.skippedUnits, unit)
				continue
			}
			if len(unit.files) == 0 {
				continue
			}

			deleted, freed, allGone := c.removeUnitFiles(unit, false)
			outcome.deleted += deleted
			outcome.freed += freed

			if allGone && unit.kind == unitSnapshot {
				outcome.deletedSnapshotIDs = appendUnique(outcome.deletedSnapshotIDs, unit.id)
			}

			if !checkStop {
				continue
			}
			reached, err := c.stopReached(scope)
			if err != nil {
				c.logger.Warn("capacity stop probe failed after deleting a unit",
					zap.Error(err),
				)
				outcome.probeFailed = true
				return outcome
			}
			if reached {
				outcome.stopped = true
				return outcome
			}
		}

		if c.batchSleep > 0 {
			timer := time.NewTimer(c.batchSleep)
			select {
			case <-timer.C:
			case <-ctx.Done():
				timer.Stop()
				outcome.canceled = true
				return outcome
			}
		}
	}

	return outcome
}

func (c *CleanerEngine) guardBatch(ctx context.Context, batch []pruneUnit, guard EvidenceGuard) map[string]bool {
	protected := map[string]bool{}
	if guard == nil {
		return protected
	}

	ids := make([]string, 0, len(batch))
	for _, unit := range batch {
		if unit.kind == unitSnapshot && !unit.protected && len(unit.files) > 0 {
			ids = append(ids, unit.id)
		}
	}
	if len(ids) == 0 {
		return protected
	}

	matched, err := guard(ctx, ids)
	if err != nil {
		// Fail closed: an unavailable alarm database must not turn into deleting
		// historical evidence.
		c.logger.Error("snapshot evidence guard failed; protecting the batch",
			zap.Int("ids", len(ids)),
			zap.Error(err),
		)
		for _, id := range ids {
			protected[id] = true
		}
		return protected
	}
	for id, isProtected := range matched {
		if isProtected {
			protected[id] = true
		}
	}

	return protected
}

func (c *CleanerEngine) unitProtected(unit pruneUnit) bool {
	for _, file := range unit.files {
		if isCleanupProtected(filepath.Base(file.path), file.path) {
			return true
		}
	}

	return false
}
