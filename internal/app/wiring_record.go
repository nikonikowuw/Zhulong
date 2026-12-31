package app

import (
	"fmt"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/engine"
	"github.com/nikonikowuw/Zhulong/internal/modules/camera"
	"github.com/nikonikowuw/Zhulong/internal/modules/eventclip"
	"github.com/nikonikowuw/Zhulong/internal/modules/mediafile"
	"github.com/nikonikowuw/Zhulong/internal/modules/record"
	"github.com/nikonikowuw/Zhulong/internal/modules/storage"
	"github.com/nikonikowuw/Zhulong/internal/modules/task"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// --- Recording ---

type recordingOut struct {
	Store     *eventclip.Store
	Service   *eventclip.Service
	Lifecycle recordingLifecycle
}

type recordingParams struct {
	DBProvider database.SQLProvider
	StreamHub  *camera.StreamHub
	Engine     *engine.Engine
	Storage    *storage.Service
	FileStore  *filestore.Manager
	MediaFiles *mediafile.Service
	Logger     *zap.Logger
}

func provideRecording(p recordingParams) (recordingOut, error) {
	store := eventclip.NewStore(p.DBProvider)
	hub := &recordingClipHubAdapter{hub: p.StreamHub, engine: p.Engine}
	svc := eventclip.NewService(
		store,
		hub,
		newStorageMediaRootProvider(p.Storage),
		p.Storage,
		p.Logger,
		eventclip.Options{},
	)
	if err := svc.AttachRetentionDaysProvider(recordingRetentionDaysProvider{storage: p.Storage}); err != nil {
		return recordingOut{}, fmt.Errorf("attach recording retention days provider: %w", err)
	}
	if err := svc.AttachFileStore(p.FileStore); err != nil {
		return recordingOut{}, fmt.Errorf("attach recording file store: %w", err)
	}
	if err := svc.AttachTargetProvider(recordingTargetAdapter{storage: p.Storage}); err != nil {
		return recordingOut{}, fmt.Errorf("attach recording target provider: %w", err)
	}
	if p.MediaFiles != nil {
		if err := svc.AttachFileChecker(recordSnapshotFileChecker{media: p.MediaFiles}); err != nil {
			return recordingOut{}, fmt.Errorf("attach recording file checker: %w", err)
		}
	}
	return recordingOut{
		Store:     store,
		Service:   svc,
		Lifecycle: svc,
	}, nil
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
	DBProvider     database.SQLProvider
	StreamHub      *camera.StreamHub
	Storage        *storage.Service
	FileStore      *filestore.Manager
	MediaFiles     *mediafile.Service
	Recording      *eventclip.Service
	RecordingStore *eventclip.Store
	ClipPolicy     *task.ClipPolicyCache
	Logger         *zap.Logger
}

func provideRecord(p recordParams) (recordOut, error) {
	var clipTrigger record.ClipTrigger
	var clipPolicy record.ClipPolicyProvider
	if p.Recording != nil && p.ClipPolicy != nil {
		clipTrigger = &recordClipTriggerAdapter{svc: p.Recording}
		clipPolicy = &recordClipPolicyAdapter{cache: p.ClipPolicy}
	}
	var clipMeta record.ClipMetaReader
	if p.RecordingStore != nil {
		clipMeta = recordClipMetaAdapter{store: p.RecordingStore}
	}

	comp := record.NewRecordComponents(p.DBProvider, p.Logger, record.RecordOptions{
		Service: record.ServiceOptions{
			ClipTrigger:        clipTrigger,
			ClipPolicyProvider: clipPolicy,
			ClipMetaReader:     clipMeta,
		},
		// 感知记录库表行的保留期与抓拍图 TTL 同源：
		// 图没了，行就只剩指向空文件的悬空引用。
		// 保留天数由 storage 域持有（用户在存储设置里改的就是这个值），
		// 这里只做转译。
		Retention: record.RetentionOptions{
			DaysProvider: recordRetentionDaysProvider{storage: p.Storage},
			FileChecker:  recordSnapshotFileChecker{media: p.MediaFiles},
		},
	})
	if p.Recording != nil {
		if err := p.Recording.AttachEventClipAttacher(recordingEventAttacherAdapter{store: comp.Store}); err != nil {
			return recordOut{}, fmt.Errorf("attach recording event clip attacher: %w", err)
		}
	}

	bridge := record.NewStorageRetentionBridge(
		comp.Pruner,
		comp.Store,
		p.Logger,
		reconcileEmergencyDeletedClips(p.RecordingStore, p.Logger),
	)
	// 历史 alarm 图可能没有 .lock；即使补锁尚未完成，storage 也按 alarm ID
	// 做最后一道失败关闭的保护。
	if err := p.Storage.AttachRetentionHooks(storage.RetentionHooks{
		AfterPrune:               bridge.AfterPrune,
		AfterEmergencyAlarmPrune: bridge.AfterEmergencyAlarmPrune,
		EvidenceGuard:            bridge.EvidenceGuard,
		EmergencyAlarmHelper:     comp.Store,
	}); err != nil {
		return recordOut{}, fmt.Errorf("attach storage retention hooks: %w", err)
	}

	// 抓拍落盘组件：把 StreamHub（抓拍源）与 storage（媒体根 + 写入门闸）接进
	// record 域。两者都是窄接口，record 不认识 camera / storage 的内部类型。
	snapshots := record.NewSnapshotStore(
		p.StreamHub,
		newStorageMediaRootProvider(p.Storage),
		p.Storage,
		0, // 0 = 使用 engine.DefaultSnapshotQuality
		p.Logger,
	)
	if err := snapshots.AttachFileStore(p.FileStore); err != nil {
		return recordOut{}, fmt.Errorf("attach snapshot file store: %w", err)
	}
	if err := snapshots.AttachPathCleaner(comp.Store); err != nil {
		return recordOut{}, fmt.Errorf("attach snapshot path cleaner: %w", err)
	}
	if err := comp.Service.AttachSnapshotStore(snapshots); err != nil {
		return recordOut{}, fmt.Errorf("attach record snapshot store: %w", err)
	}

	if err := p.StreamHub.AttachAIConsumer(comp.Service); err != nil {
		return recordOut{}, fmt.Errorf("attach record AI consumer: %w", err)
	}
	return recordOut{
		Store:             comp.Store,
		Service:           comp.Service,
		Handler:           comp.Handler,
		Snapshots:         snapshots,
		SnapshotLifecycle: snapshots,
		Lifecycle:         comp.Lifecycle,
		ProtectedRoutes:   comp.ProtectedRoutes,
	}, nil
}
