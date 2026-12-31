package app

import (
	"context"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/camera"
	"github.com/nikonikowuw/Zhulong/internal/database"
	"github.com/nikonikowuw/Zhulong/internal/engine"
	"github.com/nikonikowuw/Zhulong/internal/filestore"
	"github.com/nikonikowuw/Zhulong/internal/mediafile"
	"github.com/nikonikowuw/Zhulong/internal/record"
	"github.com/nikonikowuw/Zhulong/internal/recording"
	"github.com/nikonikowuw/Zhulong/internal/storage"
	"github.com/nikonikowuw/Zhulong/internal/task"
)

// --- Recording ---

type recordingOut struct {
	Service   *recording.Service
	Lifecycle recordingLifecycle
}

type recordingParams struct {
	DBProvider database.DBProvider
	StreamHub  *camera.StreamHub
	Engine     *engine.Engine
	Storage    *storage.Service
	FileStore  *filestore.Manager
	MediaFiles *mediafile.Service
	Logger     *zap.Logger
}

func provideRecording(p recordingParams) recordingOut {
	store := recording.NewStore(p.DBProvider)
	hub := &recordingClipHubAdapter{hub: p.StreamHub, engine: p.Engine}
	svc := recording.NewService(
		store,
		hub,
		mediafile.NewMediaRootProvider(p.Storage),
		p.Storage,
		p.Logger,
		recording.Options{},
	)
	svc.SetRetentionDaysProvider(recordingRetentionDaysProvider{storage: p.Storage})
	svc.SetFileStore(p.FileStore)
	svc.SetTargetProvider(recordingTargetAdapter{storage: p.Storage})
	if p.MediaFiles != nil {
		svc.SetFileChecker(recordSnapshotFileChecker{media: p.MediaFiles})
	}
	return recordingOut{
		Service:   svc,
		Lifecycle: svc,
	}
}

// --- Record ---

type recordOut struct {
	Store             *record.Store
	Service           *record.Service
	Handler           *record.Handler
	Snapshots         *record.SnapshotStore
	SnapshotLifecycle snapshotLifecycle
	Lifecycle         recordLifecycle
	ProtectedRoutes   RouteRegistrar
}

type recordParams struct {
	DBProvider database.DBProvider
	StreamHub  *camera.StreamHub
	Storage    *storage.Service
	FileStore  *filestore.Manager
	MediaFiles *mediafile.Service
	Recording  *recording.Service
	ClipPolicy *task.ClipPolicyCache
	Logger     *zap.Logger
}

func provideRecord(p recordParams) recordOut {
	comp := record.NewRecordComponents(p.DBProvider, p.Logger)

	// 感知记录库表行的保留期与抓拍图 TTL 同源：
	// 图没了，行就只剩指向空文件的悬空引用。
	// 保留天数由 storage 域持有（用户在存储设置里改的就是这个值），
	// 这里只做转译。
	comp.Pruner.SetRetentionDaysProvider(recordRetentionDaysProvider{storage: p.Storage})
	comp.Pruner.SetSnapshotFileChecker(recordSnapshotFileChecker{media: p.MediaFiles})
	p.Storage.SetAfterPrune(func(ctx context.Context, prunedUnitIDs []string) {
		// 1. 先把已删文件的 ID 落到 pending 表，保证崩溃/ctx 取消后仍可重试。
		if len(prunedUnitIDs) > 0 {
			if _, err := comp.Pruner.EnqueueSnapshotDeletes(ctx, prunedUnitIDs); err != nil {
				// Durable outbox first. If SQLite is transiently unavailable, try
				// the direct primary-key delete as a best-effort fallback; if that
				// also fails, the TTL sweep remains the final safety net.
				p.Logger.Warn("enqueue pending snapshot deletes failed; trying direct delete",
					zap.Error(err),
					zap.Int("ids", len(prunedUnitIDs)),
				)
				deleted, directErr := comp.Pruner.DeleteBySnapshotIDs(ctx, prunedUnitIDs)
				if directErr != nil {
					p.Logger.Warn("direct snapshot row delete after enqueue failure failed", zap.Error(directErr))
				} else if deleted > 0 {
					p.Logger.Info(
						"deleted snapshot rows without durable outbox",
						zap.Int64("deleted_rows", deleted),
					)
				}
			}
		}
		// 2. 原有超期 TTL 对账；失败不阻断第 3 步。
		if result, err := comp.Pruner.PruneNow(ctx); err != nil {
			p.Logger.Warn("reconcile perception records after storage cleanup failed", zap.Error(err))
		} else if result.Total() > 0 {
			p.Logger.Info(
				"reconciled perception records after storage cleanup",
				zap.Int64("deleted_rows", result.Total()),
			)
		}
		// 3. 消费 pending（含本轮与历史残留）。
		if deleted, err := comp.Pruner.ProcessPendingSnapshotDeletes(ctx, 0); err != nil {
			p.Logger.Warn("process pending snapshot deletes failed", zap.Error(err))
		} else if deleted > 0 {
			p.Logger.Info(
				"deleted pending snapshot records",
				zap.Int64("deleted_rows", deleted),
			)
		}
	})

	// 历史 alarm 图可能没有 .lock；即使补锁尚未完成，storage 也按 alarm ID
	// 做最后一道失败关闭的保护。
	p.Storage.SetEvidenceGuard(func(ctx context.Context, ids []string) (map[string]bool, error) {
		return comp.Store.ExistingAlarmIDs(ctx, ids)
	})
	p.Storage.SetEmergencyAlarmHelper(comp.Store)
	reconcileClipRows := reconcileEmergencyDeletedClips(p.DBProvider, p.Logger)
	p.Storage.SetAfterEmergencyAlarmPrune(func(ctx context.Context, alarmIDs []string, clipIDs []string) {
		alarmDeleteFailed := false
		if len(alarmIDs) > 0 {
			deleted, err := comp.Store.DeleteAlarmsByIDs(ctx, alarmIDs)
			if err != nil {
				alarmDeleteFailed = true
				p.Logger.Error("delete emergency-evicted alarms failed",
					zap.Error(err),
					zap.Strings("deleted_alarm_ids", alarmIDs),
				)
			} else if deleted > 0 {
				p.Logger.Warn("deleted emergency-evicted alarm records",
					zap.Int64("deleted_rows", deleted),
					zap.Int("requested_ids", len(alarmIDs)),
				)
			}
		}
		if alarmDeleteFailed {
			return
		}
		if len(clipIDs) > 0 {
			if err := reconcileClipRows(ctx, clipIDs); err != nil {
				p.Logger.Error("reconcile emergency-evicted event clips failed",
					zap.Error(err),
					zap.Strings("deleted_clip_ids", clipIDs),
				)
			}
		}
	})

	// 抓拍落盘组件：把 StreamHub（抓拍源）与 storage（媒体根 + 写入门闸）接进
	// record 域。两者都是窄接口，record 不认识 camera / storage 的内部类型。
	snapshots := record.NewSnapshotStore(
		p.StreamHub,
		mediafile.NewMediaRootProvider(p.Storage),
		p.Storage,
		0, // 0 = 使用 engine.DefaultSnapshotQuality
		p.Logger,
	)
	snapshots.SetFileStore(p.FileStore)
	snapshots.SetPathCleaner(comp.Store)
	comp.Service.SetSnapshotStore(snapshots)

	if p.Recording != nil && p.ClipPolicy != nil {
		comp.Service.SetClipTrigger(&recordClipTriggerAdapter{svc: p.Recording})
		comp.Service.SetClipPolicyProvider(&recordClipPolicyAdapter{cache: p.ClipPolicy})
	}

	p.StreamHub.SetAIConsumer(comp.Service)
	return recordOut{
		Store:             comp.Store,
		Service:           comp.Service,
		Handler:           comp.Handler,
		Snapshots:         snapshots,
		SnapshotLifecycle: snapshots,
		Lifecycle:         comp.Lifecycle,
		ProtectedRoutes:   comp.ProtectedRoutes,
	}
}
