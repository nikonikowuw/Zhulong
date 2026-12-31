package app

import (
	"context"
	"fmt"
	"path"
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

const remotePruneQueryLimit = 500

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

type appRemotePruneProvider struct {
	recordStore    *record.Store
	recordingStore *eventclip.Store
}

// BuildRemotePrunePlan delegates to owning stores on storage_backend='s3'
// records to build expired and over-quota plans without scanning the bucket.
func (p *appRemotePruneProvider) BuildRemotePrunePlan(
	ctx context.Context,
	cfg *storage.StorageConfig,
	now time.Time,
) (storage.RemotePrunePlan, error) {
	var plan storage.RemotePrunePlan
	if p == nil || cfg == nil {
		return plan, nil
	}

	snapCutoff := now.AddDate(0, 0, -max(cfg.SnapshotsRetentionDays, 1))
	recCutoff := now.AddDate(0, 0, -max(cfg.RecordingsRetentionDays, 1))

	expiredRecs, err := p.queryRecognitions(ctx, &snapCutoff)
	if err != nil {
		return plan, err
	}
	plan.Expired = append(plan.Expired, expiredRecs...)

	expiredCaps, err := p.queryCaptures(ctx, &snapCutoff)
	if err != nil {
		return plan, err
	}
	plan.Expired = append(plan.Expired, expiredCaps...)

	expiredClips, err := p.queryUploadedClips(ctx, &recCutoff)
	if err != nil {
		return plan, err
	}
	plan.Expired = append(plan.Expired, expiredClips...)

	if p.recordingStore != nil && cfg.S3 != nil && cfg.S3.QuotaGB > 0 {
		quotaBytes := cfg.S3.QuotaGB * 1024 * 1024 * 1024
		totalBytes, sumErr := p.recordingStore.SumUploadedClipBytes(ctx, storage.BackendS3)
		if sumErr != nil {
			return plan, sumErr
		}
		if totalBytes > quotaBytes {
			plan.ExcessBytes = totalBytes - quotaBytes
			quotaClips, err := p.queryUploadedClips(ctx, nil)
			if err != nil {
				return plan, err
			}
			plan.QuotaExcess = append(plan.QuotaExcess, quotaClips...)
		}
	}

	return plan, nil
}

func (p *appRemotePruneProvider) queryRecognitions(
	ctx context.Context,
	before *time.Time,
) ([]storage.RemotePruneUnit, error) {
	if p.recordStore == nil {
		return nil, nil
	}
	rows, err := p.recordStore.ListRemoteRecognitions(ctx, storage.BackendS3, before, remotePruneQueryLimit)
	if err != nil {
		return nil, err
	}
	units := make([]storage.RemotePruneUnit, 0, len(rows))
	for _, r := range rows {
		keys := normalizeObjectKeys(filestore.NamespaceSnapshots, r.ImagePath, r.FaceImagePath)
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
	return units, nil
}

func (p *appRemotePruneProvider) queryCaptures(
	ctx context.Context,
	before *time.Time,
) ([]storage.RemotePruneUnit, error) {
	if p.recordStore == nil {
		return nil, nil
	}
	rows, err := p.recordStore.ListRemoteCaptures(ctx, storage.BackendS3, before, remotePruneQueryLimit)
	if err != nil {
		return nil, err
	}
	units := make([]storage.RemotePruneUnit, 0, len(rows))
	for _, r := range rows {
		keys := normalizeObjectKeys(filestore.NamespaceSnapshots, r.ImagePath, r.CropPath)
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

func (p *appRemotePruneProvider) queryUploadedClips(
	ctx context.Context,
	before *time.Time,
) ([]storage.RemotePruneUnit, error) {
	if p.recordingStore == nil {
		return nil, nil
	}
	units := make([]storage.RemotePruneUnit, 0)
	var afterStartedAt *time.Time
	afterID := ""
	for len(units) < remotePruneQueryLimit {
		rows, err := p.recordingStore.ListUploadedClipsAfter(
			ctx,
			storage.BackendS3,
			before,
			afterStartedAt,
			afterID,
			remotePruneQueryLimit,
		)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			break
		}
		ids := make([]string, 0, len(rows))
		for _, r := range rows {
			ids = append(ids, r.ID)
		}
		var protected map[string]bool
		if p.recordStore != nil {
			protected, err = p.recordStore.ReferencedClipIDs(ctx, ids, nil)
			if err != nil {
				return nil, err
			}
		}
		for _, r := range rows {
			if protected[r.ID] {
				continue
			}
			keys := normalizeObjectKeys(filestore.NamespaceRecordings, r.Path)
			if len(keys) == 0 {
				continue
			}
			units = append(units, storage.RemotePruneUnit{
				ID:        "clip:" + r.ID,
				ClipID:    r.ID,
				Keys:      keys,
				SizeBytes: max(r.SizeBytes, int64(0)),
				CreatedAt: r.StartedAt,
			})
			if len(units) >= remotePruneQueryLimit {
				break
			}
		}
		if len(rows) < remotePruneQueryLimit {
			break
		}
		last := rows[len(rows)-1].StartedAt
		afterStartedAt = &last
		afterID = rows[len(rows)-1].ID
	}
	return units, nil
}

func normalizeObjectKeys(defaultNamespace string, rawPaths ...string) []string {
	keys := make([]string, 0, len(rawPaths))
	seen := make(map[string]struct{}, len(rawPaths))
	for _, raw := range rawPaths {
		cleaned := strings.TrimPrefix(path.Clean("/"+strings.TrimSpace(raw)), "/")
		if cleaned == "" || cleaned == "." {
			continue
		}
		ns, _ := filestore.SplitKey(cleaned)
		if !strings.Contains(cleaned, "/") || !filestore.IsKnownNamespace(ns) {
			cleaned = path.Join(defaultNamespace, cleaned)
		}
		if _, dup := seen[cleaned]; dup {
			continue
		}
		seen[cleaned] = struct{}{}
		keys = append(keys, cleaned)
	}
	return keys
}

const clipReconcileBatchSize = 200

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
		if len(clipIDs) == 0 || recordingStore == nil {
			return nil
		}
		unique := make([]string, 0, len(clipIDs))
		seen := make(map[string]struct{}, len(clipIDs))
		for _, id := range clipIDs {
			if id == "" {
				continue
			}
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			unique = append(unique, id)
		}
		if len(unique) == 0 {
			return nil
		}
		var total int64
		for start := 0; start < len(unique); start += clipReconcileBatchSize {
			end := min(start+clipReconcileBatchSize, len(unique))
			// eventclip.Store.DeleteClips enforces status <> 'recording'.
			n, err := recordingStore.DeleteClips(ctx, unique[start:end])
			if err != nil {
				return err
			}
			total += n
		}
		if total > 0 && logger != nil {
			logger.Info(logMessage, zap.Int64("deleted_rows", total))
		}
		return nil
	}
}

type storageMigrationSourceStores struct {
	recordStore    *record.Store
	recordingStore *eventclip.Store
	personStore    *person.Store
	spatialStore   *spatial.Store
}

type sqliteStorageMigrationSource struct {
	stores         storageMigrationSourceStores
	namespaceRoots map[string]string
}

func newSQLiteStorageMigrationSource(
	stores storageMigrationSourceStores,
	namespaceRoots map[string]string,
) storage.MigrationSource {
	copied := make(map[string]string, len(namespaceRoots))
	for k, v := range namespaceRoots {
		copied[k] = v
	}
	return &sqliteStorageMigrationSource{
		stores:         stores,
		namespaceRoots: copied,
	}
}

func (s *sqliteStorageMigrationSource) NamespaceRoots() map[string]string {
	out := make(map[string]string, len(s.namespaceRoots))
	for k, v := range s.namespaceRoots {
		out[k] = v
	}
	return out
}

func (s *sqliteStorageMigrationSource) ListLocalAssets(ctx context.Context) ([]storage.MigrationAsset, error) {
	assets := make([]storage.MigrationAsset, 0)
	if s.stores.recordStore != nil {
		recs, err := s.stores.recordStore.ListLocalRecognitions(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range recs {
			keys := normalizeObjectKeys(filestore.NamespaceSnapshots, r.ImagePath, r.FaceImagePath)
			if len(keys) > 0 {
				assets = append(assets, storage.MigrationAsset{Table: "recognitions", ID: r.ID, Keys: keys})
			}
		}
		caps, err := s.stores.recordStore.ListLocalCaptures(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range caps {
			keys := normalizeObjectKeys(filestore.NamespaceSnapshots, c.ImagePath, c.CropPath)
			if len(keys) > 0 {
				assets = append(assets, storage.MigrationAsset{Table: "captures", ID: c.ID, Keys: keys})
			}
		}
		alarms, err := s.stores.recordStore.ListLocalAlarms(ctx)
		if err != nil {
			return nil, err
		}
		for _, a := range alarms {
			keys := normalizeObjectKeys(filestore.NamespaceSnapshots, a.ImagePath, a.CropPath)
			if len(keys) > 0 {
				assets = append(assets, storage.MigrationAsset{Table: "alarms", ID: a.ID, Keys: keys})
			}
		}
	}
	if s.stores.recordingStore != nil {
		clips, err := s.stores.recordingStore.ListLocalFinishedClips(ctx)
		if err != nil {
			return nil, err
		}
		for _, c := range clips {
			keys := normalizeObjectKeys(filestore.NamespaceRecordings, c.Path)
			if len(keys) > 0 {
				assets = append(assets, storage.MigrationAsset{Table: "event_clips", ID: c.ID, Keys: keys, IsClip: true})
			}
		}
	}
	if s.stores.personStore != nil {
		faces, err := s.stores.personStore.ListLocalFaces(ctx)
		if err != nil {
			return nil, err
		}
		for _, f := range faces {
			if key := normalizeNamespacedKey(f.ImagePath, filestore.NamespaceFaces); key != "" {
				assets = append(assets, storage.MigrationAsset{Table: "person_faces", ID: f.ID, Keys: []string{key}})
			}
		}
	}
	if s.stores.spatialStore != nil {
		maps, err := s.stores.spatialStore.ListLocalMaps(ctx)
		if err != nil {
			return nil, err
		}
		for _, m := range maps {
			if key := normalizeNamespacedKey(m.ImagePath, filestore.NamespaceMaps); key != "" {
				assets = append(assets, storage.MigrationAsset{Table: "canvas_maps", ID: m.ID, Keys: []string{key}})
			}
		}
	}
	return assets, nil
}

func normalizeNamespacedKey(raw, namespace string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	slash := filepath.ToSlash(trimmed)
	prefix := namespace + "/"
	if strings.HasPrefix(strings.TrimPrefix(slash, "/"), prefix) {
		return strings.TrimPrefix(slash, "/")
	}
	return path.Join(namespace, filepath.Base(trimmed))
}

func (s *sqliteStorageMigrationSource) MarkAssetMigrated(ctx context.Context, asset storage.MigrationAsset) error {
	switch asset.Table {
	case "recognitions", "captures", "alarms":
		if s.stores.recordStore == nil {
			return fmt.Errorf("record store unavailable for migration table %q", asset.Table)
		}
		return s.stores.recordStore.MarkSnapshotMigrated(ctx, asset.Table, asset.ID, storage.BackendS3)
	case "person_faces":
		if s.stores.personStore == nil {
			return fmt.Errorf("person store unavailable for migration table %q", asset.Table)
		}
		return s.stores.personStore.MarkFaceMigrated(ctx, asset.ID, storage.BackendS3)
	case "canvas_maps":
		if s.stores.spatialStore == nil {
			return fmt.Errorf("spatial store unavailable for migration table %q", asset.Table)
		}
		return s.stores.spatialStore.MarkMapMigrated(ctx, asset.ID, storage.BackendS3)
	case "event_clips":
		if s.stores.recordingStore == nil {
			return fmt.Errorf("recording store unavailable for migration table %q", asset.Table)
		}
		return s.stores.recordingStore.MarkClipMigrated(ctx, asset.ID, storage.BackendS3)
	default:
		return fmt.Errorf("unsupported migration table %q", asset.Table)
	}
}
