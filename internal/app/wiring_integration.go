package app

import (
	"fmt"
	"path/filepath"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/algo/catalog"
	"github.com/nikonikowuw/Zhulong/internal/algo/runner"
	"github.com/nikonikowuw/Zhulong/internal/engine"
	hoststatus "github.com/nikonikowuw/Zhulong/internal/host/status"
	"github.com/nikonikowuw/Zhulong/internal/host/systeminfo"
	"github.com/nikonikowuw/Zhulong/internal/modules/alertpush"
	"github.com/nikonikowuw/Zhulong/internal/modules/camera"
	"github.com/nikonikowuw/Zhulong/internal/modules/mediafile"
	"github.com/nikonikowuw/Zhulong/internal/modules/openapi"
	"github.com/nikonikowuw/Zhulong/internal/modules/person"
	"github.com/nikonikowuw/Zhulong/internal/modules/record"
	"github.com/nikonikowuw/Zhulong/internal/modules/spatial"
	"github.com/nikonikowuw/Zhulong/internal/modules/storage"
	"github.com/nikonikowuw/Zhulong/internal/modules/task"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// --- Spatial ---

// spatialOut exposes only what the runtime and router actually consume: the
// domain has no server-side consumers of its store/service/handler beyond this
// wiring root.
type spatialOut struct {
	Store           *spatial.Store
	Lifecycle       spatialLifecycle
	ProtectedRoutes RouteRegistrar
	UploadRoutes    RouteRegistrar
}

func provideSpatial(
	dbProvider database.SQLProvider,
	config Config,
	fileStore *filestore.Manager,
	camStore camera.CameraStore,
	recordStore *record.Store,
	logger *zap.Logger,
) (spatialOut, error) {
	mapsDir := filepath.Join(config.DataDir, "maps")
	comps := spatial.NewSpatialComponentsWithOptions(
		dbProvider,
		mapsDir,
		logger,
		spatial.Options{FileStore: fileStore},
	)
	if camStore != nil {
		if err := comps.Service.AttachCameraExistenceChecker(camStore); err != nil {
			return spatialOut{}, fmt.Errorf("attach spatial camera checker: %w", err)
		}
	}
	if recordStore != nil {
		if err := comps.Service.AttachTrajectoryReader(spatialTrajectoryReaderAdapter{store: recordStore}); err != nil {
			return spatialOut{}, fmt.Errorf("attach spatial trajectory reader: %w", err)
		}
	}
	return spatialOut{
		Store:           comps.Store,
		Lifecycle:       comps.Lifecycle,
		ProtectedRoutes: comps.ProtectedRoutes,
		UploadRoutes:    comps.UploadRoutes,
	}, nil
}

// --- Shared status snapshot ---

type statusSnapshotParams struct {
	Identity       *systeminfo.IdentityService
	Hardware       *systeminfo.Service
	Storage        *storage.Service
	CameraService  *camera.CameraService
	Supervisor     *algorunner.Supervisor
	AlgorithmStore *algorithm.Store
	TaskStore      *task.Store
	Engine         *engine.Engine
	LogSink        loggerOutput
	Config         Config
}

func provideStatusSnapshotAdapter(p statusSnapshotParams) *statusSnapshotAdapter {
	cfg := hoststatus.Config{
		DecodeBackend:         p.Config.Decode.Backend,
		AllowSoftwareFallback: p.Config.Decode.AllowSoftwareFallback,
		PublicBaseURL:         p.Config.AlertPushPublicBaseURL,
	}
	if p.Identity != nil {
		cfg.Identity = p.Identity
	}
	if p.Hardware != nil {
		cfg.Hardware = statusHardwareAdapter{src: p.Hardware}
	}
	if p.Storage != nil {
		cfg.Storage = statusStorageAdapter{src: p.Storage}
	}
	if p.CameraService != nil {
		cfg.Cameras = statusCameraAdapter{src: p.CameraService}
	}
	if p.Supervisor != nil {
		cfg.Runners = statusRunnerAdapter{src: p.Supervisor}
	}
	if p.AlgorithmStore != nil {
		cfg.Algorithms = statusAlgorithmAdapter{src: p.AlgorithmStore}
	}
	if p.TaskStore != nil {
		cfg.Tasks = p.TaskStore
	}
	if p.Engine != nil {
		cfg.Decode = statusDecodeAdapter{src: p.Engine}
	}
	if p.LogSink != nil {
		cfg.LogSink = p.LogSink
	}
	return &statusSnapshotAdapter{collector: hoststatus.NewCollector(cfg)}
}

// --- OpenAPI ---

type openAPIOut struct {
	Handler       *openapi.Handler
	OpenAPIRoutes RouteRegistrar
}

type openAPIParams struct {
	PersonService  *person.Service
	StatusSnapshot *statusSnapshotAdapter
}

func provideOpenAPI(p openAPIParams) openAPIOut {
	opts := []openapi.HandlerOption{}
	if p.StatusSnapshot != nil {
		opts = append(opts, openapi.WithStatusProvider(p.StatusSnapshot))
	}
	handler := openapi.NewHandler(p.PersonService, openapi.NewUploadLimiter(), opts...)
	return openAPIOut{
		Handler:       handler,
		OpenAPIRoutes: handler,
	}
}

// --- Alert push ---

type alertPushOut struct {
	Store             *alertpush.Store
	Service           *alertpush.Service
	Dispatcher        *alertpush.Dispatcher
	Handler           *alertpush.Handler
	SignedMedia       *alertpush.SignedMediaHandler
	Lifecycle         alertPushLifecycle
	ProtectedRoutes   RouteRegistrar
	SignedMediaRoutes RouteRegistrar
}

type alertPushParams struct {
	DBProvider     database.SQLProvider
	CameraCipher   *camera.LazyCipher
	CameraManager  *camera.LifecycleManager
	MediaService   *mediafile.Service
	MediaHandler   *mediafile.Handler
	FileStore      *filestore.Manager
	StorageSvc     *storage.Service
	RecordService  *record.Service
	SystemInfo     *systeminfo.IdentityService
	StatusSnapshot *statusSnapshotAdapter
	// CameraService / AlgorithmService only feed display names into pushed payloads;
	// alerts still flow (with null names) when either is absent.
	CameraService    *camera.CameraService
	AlgorithmService *algorithm.Service
	Config           Config
	Logger           *zap.Logger
}

func provideAlertPush(p alertPushParams) (alertPushOut, error) {
	var hbProvider alertpush.HeartbeatSnapshotProvider
	if p.StatusSnapshot != nil {
		hbProvider = p.StatusSnapshot
	}
	var galleryMedia alertpush.MediaReader
	if p.FileStore != nil {
		var deliveryMode mediafile.DeliveryModeProvider
		if p.StorageSvc != nil {
			deliveryMode = newStorageDeliveryModeProvider(p.StorageSvc)
		}
		galleryMedia = newAlertGalleryMediaAdapter(
			p.FileStore,
			deliveryMode,
			p.Config.AlertPushSignedURLTTL,
		)
	}
	comp := alertpush.NewComponents(alertpush.Options{
		DBProvider:   p.DBProvider,
		Cipher:       p.CameraCipher,
		MediaService: p.MediaService,
		MediaHandler: p.MediaHandler,
		GalleryMedia: galleryMedia,
		DataDir:      p.Config.DataDir,
		Config: alertpush.Config{
			PublicBaseURL:              p.Config.AlertPushPublicBaseURL,
			SignedURLTTL:               p.Config.AlertPushSignedURLTTL,
			SignedMediaRateLimitPerMin: p.Config.AlertPushSignedMediaRateLimitPerMin,
			SignedMediaRateLimitBurst:  p.Config.AlertPushSignedMediaRateLimitBurst,
			DeviceID:                   p.SystemInfo,
			HeartbeatSnapshot:          hbProvider,
			Source:                     newAlertSourceResolver(p.CameraService, p.AlgorithmService, p.Logger),
		},
		Logger: p.Logger,
	})

	p.CameraManager.AddEncryptedDataProbe(comp.Store)
	if err := p.RecordService.AttachAlarmListener(comp.Dispatcher); err != nil {
		return alertPushOut{}, fmt.Errorf("attach alertpush alarm listener: %w", err)
	}
	if p.SystemInfo != nil {
		p.SystemInfo.AddChangeListener(func(string) {
			comp.Dispatcher.RequestReload()
		})
	}

	return alertPushOut{
		Store:             comp.Store,
		Service:           comp.Service,
		Dispatcher:        comp.Dispatcher,
		Handler:           comp.Handler,
		SignedMedia:       comp.SignedMediaHandler,
		Lifecycle:         comp.Lifecycle,
		ProtectedRoutes:   comp.ProtectedRoutes,
		SignedMediaRoutes: comp.SignedMediaRoutes,
	}, nil
}
