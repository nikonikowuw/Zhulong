package record

import (
	"context"

	"go.uber.org/zap"
)

// StorageRetentionBridge holds the record-side policy that runs after the
// storage domain prunes files. It lives in the record domain so the assembly
// root only passes method values into storage.RetentionHooks instead of owning
// the SQLite reconciliation logic itself.
//
// record does not import storage: the bridge exposes the same raw signatures
// storage expects and the assembly root adapts them at the call site.
type StorageRetentionBridge struct {
	pruner         RetentionPolicy
	store          AlarmEvidenceStore
	logger         *zap.Logger
	reconcileClips func(context.Context, []string) error
}

// RetentionPolicy is the pruner view the bridge needs. Depending on the
// interface keeps the bridge unit-testable and documents the exact surface.
type RetentionPolicy interface {
	EnqueueSnapshotDeletes(context.Context, []string) (int64, error)
	DeleteBySnapshotIDs(context.Context, []string) (int64, error)
	PruneNow(context.Context) (PruneResult, error)
	ProcessPendingSnapshotDeletes(context.Context, int) (int64, error)
}

// AlarmEvidenceStore is the record store view used by emergency reconciliation.
type AlarmEvidenceStore interface {
	EnqueueAlarmDeletes(context.Context, []string) (int64, error)
	EnqueueClipDeletes(context.Context, []string) (int64, error)
	ProcessPendingAlarmDeletes(context.Context, int) (int64, error)
	ProcessPendingClipDeletes(context.Context, int, func(context.Context, []string) error) (int64, error)
	DeleteAlarmsByIDs(context.Context, []string) (int64, error)
	ExistingAlarmIDs(context.Context, []string) (map[string]bool, error)
}

// NewStorageRetentionBridge constructs the bridge. reconcileClips deletes or
// reconciles event_clips rows after their remote objects were removed; the
// adapter is supplied by the assembly root because it reaches the DB layer.
func NewStorageRetentionBridge(
	pruner RetentionPolicy,
	store AlarmEvidenceStore,
	logger *zap.Logger,
	reconcileClips func(context.Context, []string) error,
) *StorageRetentionBridge {
	if logger == nil {
		logger = zap.NewNop()
	}
	return &StorageRetentionBridge{
		pruner:         pruner,
		store:          store,
		logger:         logger,
		reconcileClips: reconcileClips,
	}
}

// AfterPrune reconciles record rows after storage deleted snapshot files.
//
// The durable outbox goes first so a crash or cancelled context can still retry;
// a direct primary-key delete is the best-effort fallback, and the TTL sweep is
// the final safety net.
func (b *StorageRetentionBridge) AfterPrune(ctx context.Context, prunedUnitIDs []string) {
	if len(prunedUnitIDs) > 0 {
		if _, err := b.pruner.EnqueueSnapshotDeletes(ctx, prunedUnitIDs); err != nil {
			// Durable outbox first. If SQLite is transiently unavailable, try
			// the direct primary-key delete as a best-effort fallback; if that
			// also fails, the TTL sweep remains the final safety net.
			b.logger.Warn("enqueue pending snapshot deletes failed; trying direct delete",
				zap.Error(err),
				zap.Int("ids", len(prunedUnitIDs)),
			)
			deleted, directErr := b.pruner.DeleteBySnapshotIDs(ctx, prunedUnitIDs)
			if directErr != nil {
				b.logger.Warn("direct snapshot row delete after enqueue failure failed", zap.Error(directErr))
			} else if deleted > 0 {
				b.logger.Info(
					"deleted snapshot rows without durable outbox",
					zap.Int64("deleted_rows", deleted),
				)
			}
		}
	}
	// 2. 先消费 pending（含本轮与历史残留），避免随后的 TTL 对账重复 stat 已入队行。
	if deleted, err := b.pruner.ProcessPendingSnapshotDeletes(ctx, 0); err != nil {
		b.logger.Warn("process pending snapshot deletes failed", zap.Error(err))
	} else if deleted > 0 {
		b.logger.Info(
			"deleted pending snapshot records",
			zap.Int64("deleted_rows", deleted),
		)
	}
	// 2b. 顺带重试历史遗留的紧急告警/片段删除任务（告警失败时不放行片段）。
	b.drainPendingEmergencyDeletes(ctx)
	// 3. 原有超期 TTL 对账。
	if result, err := b.pruner.PruneNow(ctx); err != nil {
		b.logger.Warn("reconcile perception records after storage cleanup failed", zap.Error(err))
	} else if result.Total() > 0 {
		b.logger.Info(
			"reconciled perception records after storage cleanup",
			zap.Int64("deleted_rows", result.Total()),
		)
	}
}

// AfterEmergencyAlarmPrune reconciles rows after Phase 3 emergency eviction.
// Both alarm and clip IDs are enqueued into the durable pending_media_deletes
// outbox before deleting rows. If alarm deletion fails, clip reconciliation is
// deferred in the outbox so clip rows are not released prematurely.
func (b *StorageRetentionBridge) AfterEmergencyAlarmPrune(
	ctx context.Context,
	alarmIDs []string,
	clipIDs []string,
) {
	alarmEnqueueFailed := false
	if len(alarmIDs) > 0 {
		if _, err := b.store.EnqueueAlarmDeletes(ctx, alarmIDs); err != nil {
			alarmEnqueueFailed = true
			b.logger.Warn("enqueue pending alarm deletes failed; falling back to direct delete",
				zap.Error(err),
				zap.Strings("deleted_alarm_ids", alarmIDs),
			)
		}
	}

	clipEnqueueFailed := false
	if len(clipIDs) > 0 {
		if _, err := b.store.EnqueueClipDeletes(ctx, clipIDs); err != nil {
			clipEnqueueFailed = true
			b.logger.Warn("enqueue pending clip deletes failed; will try direct reconcile after alarms",
				zap.Error(err),
				zap.Strings("deleted_clip_ids", clipIDs),
			)
		}
	}

	alarmDeleteFailed := false
	if alarmEnqueueFailed {
		if deleted, err := b.store.DeleteAlarmsByIDs(ctx, alarmIDs); err != nil {
			alarmDeleteFailed = true
			b.logger.Error("delete emergency-evicted alarms failed",
				zap.Error(err),
				zap.Strings("deleted_alarm_ids", alarmIDs),
			)
		} else if deleted > 0 {
			b.logger.Warn("deleted emergency-evicted alarm records without durable outbox",
				zap.Int64("deleted_rows", deleted),
				zap.Int("requested_ids", len(alarmIDs)),
			)
		}
	}

	if !b.drainPendingEmergencyAlarms(ctx) {
		alarmDeleteFailed = true
	}
	if alarmDeleteFailed {
		return
	}

	if clipEnqueueFailed && len(clipIDs) > 0 && b.reconcileClips != nil {
		if err := b.reconcileClips(ctx, clipIDs); err != nil {
			b.logger.Error("reconcile emergency-evicted event clips without durable outbox failed",
				zap.Error(err),
				zap.Strings("deleted_clip_ids", clipIDs),
			)
		}
	}
	b.drainPendingEmergencyClips(ctx)
}

func (b *StorageRetentionBridge) drainPendingEmergencyDeletes(ctx context.Context) {
	if !b.drainPendingEmergencyAlarms(ctx) {
		return
	}
	b.drainPendingEmergencyClips(ctx)
}

func (b *StorageRetentionBridge) drainPendingEmergencyAlarms(ctx context.Context) bool {
	if b.store == nil {
		return true
	}
	deleted, err := b.store.ProcessPendingAlarmDeletes(ctx, 0)
	if err != nil {
		b.logger.Error("process pending emergency alarm deletes failed", zap.Error(err))
		return false
	}
	if deleted > 0 {
		b.logger.Warn("deleted pending emergency-evicted alarm records",
			zap.Int64("deleted_rows", deleted),
		)
	}
	return true
}

func (b *StorageRetentionBridge) drainPendingEmergencyClips(ctx context.Context) {
	if b.store == nil || b.reconcileClips == nil {
		return
	}
	reconciled, err := b.store.ProcessPendingClipDeletes(ctx, 0, b.reconcileClips)
	if err != nil {
		b.logger.Error("process pending emergency clip deletes failed", zap.Error(err))
		return
	}
	if reconciled > 0 {
		b.logger.Info("reconciled pending emergency-evicted event clips",
			zap.Int64("clip_ids", reconciled),
		)
	}
}

// EvidenceGuard reports which IDs are still referenced by alarm evidence.
// It is fail-closed at the storage layer: an error protects the batch.
func (b *StorageRetentionBridge) EvidenceGuard(ctx context.Context, ids []string) (map[string]bool, error) {
	return b.store.ExistingAlarmIDs(ctx, ids)
}
