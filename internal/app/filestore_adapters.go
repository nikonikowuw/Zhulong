package app

import (
	"context"
	"path/filepath"
	"strings"
	"time"

	"github.com/nikonikowuw/Zhulong/internal/modules/eventclip"
	"github.com/nikonikowuw/Zhulong/internal/modules/person"
	"github.com/nikonikowuw/Zhulong/internal/modules/record"
	"github.com/nikonikowuw/Zhulong/internal/modules/spatial"
	"github.com/nikonikowuw/Zhulong/internal/modules/storage"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
	"go.uber.org/zap"
)

type filestoreMountInspectorAdapter struct {
	inspector storage.PathInspector
}

func (a *filestoreMountInspectorAdapter) InspectMount(dir string) (filestore.MountTelemetry, error) {
	stats, err := a.inspector.InspectFS(dir)
	if err != nil {
		return filestore.MountTelemetry{}, err
	}
	return filestore.MountTelemetry{
		DeviceID:   stats.DeviceID,
		MountPoint: stats.MountPoint,
		FSType:     stats.FSType,
		IsReadOnly: stats.IsReadOnly,
	}, nil
}

func (a *filestoreMountInspectorAdapter) RootDeviceID() (uint64, error) {
	return a.inspector.GetRootDeviceID()
}

func resolveLocalNamespaceRoots(cfg Config) map[string]string {
	facesDir := strings.TrimSpace(cfg.FacesDir)
	if facesDir == "" {
		facesDir = filepath.Join(cfg.DataDir, "faces")
	}
	mapsDir := filepath.Join(cfg.DataDir, "maps")
	return map[string]string{
		filestore.NamespaceFaces: facesDir,
		filestore.NamespaceMaps:  mapsDir,
	}
}

type fileStoreConfigSyncDeps struct {
	mgr            *filestore.Manager
	svc            *storage.Service
	namespaceRoots map[string]string
	inspector      filestore.MountInspector
	logger         *zap.Logger
}

func makeFileStoreConfigSync(deps fileStoreConfigSyncDeps) func(context.Context, *storage.StorageConfig) {
	return func(ctx context.Context, cfg *storage.StorageConfig) {
		if deps.mgr == nil || cfg == nil {
			return
		}
		localCfg := filestore.LocalConfig{
			RootDir:        cfg.MediaDirectory,
			NamespaceRoots: deps.namespaceRoots,
			Inspector:      deps.inspector,
			Logger:         deps.logger,
		}
		if cfg.Backend != storage.BackendS3 {
			if err := deps.mgr.ConfigureLocal(localCfg); err != nil {
				deps.logger.Warn("configure local filestore driver failed", zap.Error(err))
			}
			return
		}

		s3Cfg, err := deps.svc.GetDecryptedS3Config(ctx)
		if err != nil {
			deps.logger.Debug("deferring S3 filestore switch until cipher initializes", zap.Error(err))
			return
		}
		s3Cfg.Logger = deps.logger
		err = deps.mgr.ConfigureS3WithSpool(
			*s3Cfg,
			localCfg,
			cfg.LocalFallback,
			cfg.SpoolDirectory,
		)
		if err != nil {
			deps.logger.Warn("configure S3 filestore driver failed; retaining previous driver", zap.Error(err))
		}
	}
}

type recordingTargetAdapter struct {
	storage *storage.Service
}

func (a recordingTargetAdapter) RecordingTarget(ctx context.Context) (eventclip.StorageTarget, error) {
	if a.storage == nil {
		return eventclip.StorageTarget{Backend: storage.BackendLocal}, nil
	}
	cfg, err := a.storage.GetConfig(ctx)
	if err != nil {
		return eventclip.StorageTarget{}, err
	}
	if cfg == nil {
		return eventclip.StorageTarget{Backend: storage.BackendLocal}, nil
	}
	return eventclip.StorageTarget{
		Backend:  cfg.Backend,
		MediaDir: cfg.MediaDirectory,
		SpoolDir: cfg.SpoolDirectory,
	}, nil
}

// --- Thin adapters feeding storage.NewRemotePruneProvider ---

type recordRemoteSnapshotSource struct {
	store *record.Store
}

func (s recordRemoteSnapshotSource) ListExpiredSnapshotUnits(
	ctx context.Context,
	backend string,
	before time.Time,
	limit int,
) ([]storage.RemotePruneUnit, error) {
	if s.store == nil || limit <= 0 {
		return nil, nil
	}
	units := make([]storage.RemotePruneUnit, 0, limit)
	recs, err := s.store.ListRemoteRecognitions(ctx, backend, &before, limit)
	if err != nil {
		return nil, err
	}
	for _, r := range recs {
		keys := filestore.NormalizeObjectKeys(filestore.NamespaceSnapshots, r.ImagePath, r.FaceImagePath)
		if len(keys) == 0 {
			continue
		}
		units = append(units, storage.RemotePruneUnit{
			ID:         "rec:" + r.ID,
			SnapshotID: r.ID,
			Keys:       keys,
			CreatedAt:  r.CapturedAt,
		})
	}
	remaining := limit - len(units)
	if remaining <= 0 {
		return units, nil
	}
	caps, err := s.store.ListRemoteCaptures(ctx, backend, &before, remaining)
	if err != nil {
		return nil, err
	}
	for _, r := range caps {
		keys := filestore.NormalizeObjectKeys(filestore.NamespaceSnapshots, r.ImagePath, r.CropPath)
		if len(keys) == 0 {
			continue
		}
		units = append(units, storage.RemotePruneUnit{
			ID:         "cap:" + r.ID,
			SnapshotID: r.ID,
			Keys:       keys,
			CreatedAt:  r.CapturedAt,
		})
	}
	return units, nil
}

type recordClipRefChecker struct {
	store *record.Store
}

func (c recordClipRefChecker) ReferencedClipIDs(ctx context.Context, ids []string) (map[string]bool, error) {
	if c.store == nil {
		return nil, nil
	}
	return c.store.ReferencedClipIDs(ctx, ids, nil)
}

type eventClipRemoteSource struct {
	store *eventclip.Store
}

func (s eventClipRemoteSource) ListUploadedClipsAfter(
	ctx context.Context,
	backend string,
	before *time.Time,
	afterStartedAt *time.Time,
	afterID string,
	limit int,
) ([]storage.RemoteClipRow, error) {
	if s.store == nil {
		return nil, nil
	}
	rows, err := s.store.ListUploadedClipsAfter(ctx, backend, before, afterStartedAt, afterID, limit)
	if err != nil {
		return nil, err
	}
	out := make([]storage.RemoteClipRow, len(rows))
	for i, r := range rows {
		out[i] = storage.RemoteClipRow{
			ID:        r.ID,
			Path:      r.Path,
			SizeBytes: r.SizeBytes,
			StartedAt: r.StartedAt,
		}
	}
	return out, nil
}

func (s eventClipRemoteSource) SumUploadedClipBytes(ctx context.Context, backend string) (int64, error) {
	if s.store == nil {
		return 0, nil
	}
	return s.store.SumUploadedClipBytes(ctx, backend)
}

func reconcileRemoteDeletedClips(
	recordingStore *eventclip.Store,
	logger *zap.Logger,
) storage.RemoteClipReconciler {
	return reconcileDeletedClips(recordingStore, logger, "reconciled pruned remote event clips")
}

func reconcileEmergencyDeletedClips(
	recordingStore *eventclip.Store,
	logger *zap.Logger,
) storage.RemoteClipReconciler {
	return reconcileDeletedClips(recordingStore, logger, "reconciled emergency-evicted event clips")
}

func reconcileDeletedClips(
	recordingStore *eventclip.Store,
	logger *zap.Logger,
	logMessage string,
) storage.RemoteClipReconciler {
	return func(ctx context.Context, clipIDs []string) error {
		if recordingStore == nil {
			return nil
		}
		total, err := recordingStore.ReconcileDeletedClips(ctx, clipIDs)
		if total > 0 && logger != nil {
			logger.Info(logMessage, zap.Int64("deleted_rows", total))
		}
		return err
	}
}

// --- Thin per-domain adapters feeding storage.NewCompositeMigrationSource ---

type recordMigrationAdapter struct{ store *record.Store }

func (a recordMigrationAdapter) Tables() []string {
	return []string{"recognitions", "captures", "alarms"}
}

func (a recordMigrationAdapter) CountLocalAssets(ctx context.Context) (int, error) {
	return a.store.CountLocalSnapshots(ctx)
}

func (a recordMigrationAdapter) WalkLocalAssets(
	ctx context.Context,
	batchSize int,
	fn func([]storage.MigrationAsset) error,
) error {
	if err := walkCursorBatches(
		batchSize,
		func(afterAt *time.Time, afterID string, limit int) ([]storage.MigrationAsset, *time.Time, string, int, error) {
			rows, err := a.store.ListLocalRecognitionsAfter(ctx, afterAt, afterID, limit)
			if err != nil {
				return nil, nil, "", 0, err
			}
			assets := make([]storage.MigrationAsset, 0, len(rows))
			for _, r := range rows {
				if keys := filestore.NormalizeObjectKeys(filestore.NamespaceSnapshots, r.ImagePath, r.FaceImagePath); len(keys) > 0 {
					assets = append(assets, storage.MigrationAsset{Table: "recognitions", ID: r.ID, Keys: keys})
				}
			}
			var nextAt *time.Time
			nextID := ""
			if len(rows) > 0 {
				t := rows[len(rows)-1].CapturedAt
				nextAt = &t
				nextID = rows[len(rows)-1].ID
			}
			return assets, nextAt, nextID, len(rows), nil
		},
		fn,
	); err != nil {
		return err
	}
	if err := walkCursorBatches(
		batchSize,
		func(afterAt *time.Time, afterID string, limit int) ([]storage.MigrationAsset, *time.Time, string, int, error) {
			rows, err := a.store.ListLocalCapturesAfter(ctx, afterAt, afterID, limit)
			if err != nil {
				return nil, nil, "", 0, err
			}
			assets := make([]storage.MigrationAsset, 0, len(rows))
			for _, c := range rows {
				if keys := filestore.NormalizeObjectKeys(filestore.NamespaceSnapshots, c.ImagePath, c.CropPath); len(keys) > 0 {
					assets = append(assets, storage.MigrationAsset{Table: "captures", ID: c.ID, Keys: keys})
				}
			}
			var nextAt *time.Time
			nextID := ""
			if len(rows) > 0 {
				t := rows[len(rows)-1].CapturedAt
				nextAt = &t
				nextID = rows[len(rows)-1].ID
			}
			return assets, nextAt, nextID, len(rows), nil
		},
		fn,
	); err != nil {
		return err
	}
	return walkCursorBatches(
		batchSize,
		func(afterAt *time.Time, afterID string, limit int) ([]storage.MigrationAsset, *time.Time, string, int, error) {
			rows, err := a.store.ListLocalAlarmsAfter(ctx, afterAt, afterID, limit)
			if err != nil {
				return nil, nil, "", 0, err
			}
			assets := make([]storage.MigrationAsset, 0, len(rows))
			for _, al := range rows {
				if keys := filestore.NormalizeObjectKeys(filestore.NamespaceSnapshots, al.ImagePath, al.CropPath); len(keys) > 0 {
					assets = append(assets, storage.MigrationAsset{Table: "alarms", ID: al.ID, Keys: keys})
				}
			}
			var nextAt *time.Time
			nextID := ""
			if len(rows) > 0 {
				t := rows[len(rows)-1].CapturedAt
				nextAt = &t
				nextID = rows[len(rows)-1].ID
			}
			return assets, nextAt, nextID, len(rows), nil
		},
		fn,
	)
}

func walkCursorBatches(
	batchSize int,
	fetch func(afterAt *time.Time, afterID string, limit int) ([]storage.MigrationAsset, *time.Time, string, int, error),
	fn func([]storage.MigrationAsset) error,
) error {
	if batchSize <= 0 {
		batchSize = 500
	}
	var afterAt *time.Time
	afterID := ""
	for {
		batch, nextAt, nextID, rawCount, err := fetch(afterAt, afterID, batchSize)
		if err != nil {
			return err
		}
		if len(batch) > 0 {
			if err := fn(batch); err != nil {
				return err
			}
		}
		if rawCount < batchSize {
			return nil
		}
		afterAt = nextAt
		afterID = nextID
	}
}

func (a recordMigrationAdapter) MarkAssetMigrated(ctx context.Context, asset storage.MigrationAsset, backend string) error {
	return a.store.MarkSnapshotMigrated(ctx, asset.Table, asset.ID, backend)
}

type eventClipMigrationAdapter struct{ store *eventclip.Store }

func (a eventClipMigrationAdapter) Tables() []string { return []string{"event_clips"} }

func (a eventClipMigrationAdapter) listAll(ctx context.Context) ([]storage.MigrationAsset, error) {
	clips, err := a.store.ListLocalFinishedClips(ctx)
	if err != nil {
		return nil, err
	}
	assets := make([]storage.MigrationAsset, 0, len(clips))
	for _, c := range clips {
		if keys := filestore.NormalizeObjectKeys(filestore.NamespaceRecordings, c.Path); len(keys) > 0 {
			assets = append(assets, storage.MigrationAsset{Table: "event_clips", ID: c.ID, Keys: keys, IsClip: true})
		}
	}
	return assets, nil
}

func (a eventClipMigrationAdapter) CountLocalAssets(ctx context.Context) (int, error) {
	assets, err := a.listAll(ctx)
	return len(assets), err
}

func (a eventClipMigrationAdapter) WalkLocalAssets(
	ctx context.Context,
	_ int,
	fn func([]storage.MigrationAsset) error,
) error {
	assets, err := a.listAll(ctx)
	if err != nil || len(assets) == 0 {
		return err
	}
	return fn(assets)
}

func (a eventClipMigrationAdapter) MarkAssetMigrated(ctx context.Context, asset storage.MigrationAsset, backend string) error {
	return a.store.MarkClipMigrated(ctx, asset.ID, backend)
}

type personFaceMigrationAdapter struct{ store *person.Store }

func (a personFaceMigrationAdapter) Tables() []string { return []string{"person_faces"} }

func (a personFaceMigrationAdapter) listAll(ctx context.Context) ([]storage.MigrationAsset, error) {
	faces, err := a.store.ListLocalFaces(ctx)
	if err != nil {
		return nil, err
	}
	assets := make([]storage.MigrationAsset, 0, len(faces))
	for _, f := range faces {
		if key := filestore.NormalizeNamespacedKey(f.ImagePath, filestore.NamespaceFaces); key != "" {
			assets = append(assets, storage.MigrationAsset{Table: "person_faces", ID: f.ID, Keys: []string{key}})
		}
	}
	return assets, nil
}

func (a personFaceMigrationAdapter) CountLocalAssets(ctx context.Context) (int, error) {
	assets, err := a.listAll(ctx)
	return len(assets), err
}

func (a personFaceMigrationAdapter) WalkLocalAssets(
	ctx context.Context,
	_ int,
	fn func([]storage.MigrationAsset) error,
) error {
	assets, err := a.listAll(ctx)
	if err != nil || len(assets) == 0 {
		return err
	}
	return fn(assets)
}

func (a personFaceMigrationAdapter) MarkAssetMigrated(ctx context.Context, asset storage.MigrationAsset, backend string) error {
	return a.store.MarkFaceMigrated(ctx, asset.ID, backend)
}

type spatialMapMigrationAdapter struct{ store *spatial.Store }

func (a spatialMapMigrationAdapter) Tables() []string { return []string{"canvas_maps"} }

func (a spatialMapMigrationAdapter) listAll(ctx context.Context) ([]storage.MigrationAsset, error) {
	maps, err := a.store.ListLocalMaps(ctx)
	if err != nil {
		return nil, err
	}
	assets := make([]storage.MigrationAsset, 0, len(maps))
	for _, m := range maps {
		if key := filestore.NormalizeNamespacedKey(m.ImagePath, filestore.NamespaceMaps); key != "" {
			assets = append(assets, storage.MigrationAsset{Table: "canvas_maps", ID: m.ID, Keys: []string{key}})
		}
	}
	return assets, nil
}

func (a spatialMapMigrationAdapter) CountLocalAssets(ctx context.Context) (int, error) {
	assets, err := a.listAll(ctx)
	return len(assets), err
}

func (a spatialMapMigrationAdapter) WalkLocalAssets(
	ctx context.Context,
	_ int,
	fn func([]storage.MigrationAsset) error,
) error {
	assets, err := a.listAll(ctx)
	if err != nil || len(assets) == 0 {
		return err
	}
	return fn(assets)
}

func (a spatialMapMigrationAdapter) MarkAssetMigrated(ctx context.Context, asset storage.MigrationAsset, backend string) error {
	return a.store.MarkMapMigrated(ctx, asset.ID, backend)
}

func newRemotePruneProvider(
	recordStore *record.Store,
	recordingStore *eventclip.Store,
) storage.RemotePruneProvider {
	deps := storage.RemotePrunePlanDeps{}
	if recordStore != nil {
		deps.Snapshots = recordRemoteSnapshotSource{store: recordStore}
		deps.ClipRefs = recordClipRefChecker{store: recordStore}
	}
	if recordingStore != nil {
		deps.Clips = eventClipRemoteSource{store: recordingStore}
	}
	return storage.NewRemotePruneProvider(deps)
}

func newSQLiteStorageMigrationSource(
	recordStore *record.Store,
	recordingStore *eventclip.Store,
	personStore *person.Store,
	spatialStore *spatial.Store,
	namespaceRoots map[string]string,
) storage.MigrationSource {
	stores := make([]storage.MigrationAssetStore, 0, 4)
	if recordStore != nil {
		stores = append(stores, recordMigrationAdapter{store: recordStore})
	}
	if recordingStore != nil {
		stores = append(stores, eventClipMigrationAdapter{store: recordingStore})
	}
	if personStore != nil {
		stores = append(stores, personFaceMigrationAdapter{store: personStore})
	}
	if spatialStore != nil {
		stores = append(stores, spatialMapMigrationAdapter{store: spatialStore})
	}
	return storage.NewCompositeMigrationSource(namespaceRoots, stores...)
}
