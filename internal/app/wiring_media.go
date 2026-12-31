package app

import (
	"fmt"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/engine"
	"github.com/nikonikowuw/Zhulong/internal/modules/asyncjob"
	"github.com/nikonikowuw/Zhulong/internal/modules/audit"
	"github.com/nikonikowuw/Zhulong/internal/modules/auth"
	"github.com/nikonikowuw/Zhulong/internal/modules/camera"
	"github.com/nikonikowuw/Zhulong/internal/modules/eventclip"
	"github.com/nikonikowuw/Zhulong/internal/modules/gb28181"
	"github.com/nikonikowuw/Zhulong/internal/modules/mediafile"
	"github.com/nikonikowuw/Zhulong/internal/modules/person"
	"github.com/nikonikowuw/Zhulong/internal/modules/record"
	"github.com/nikonikowuw/Zhulong/internal/modules/spatial"
	"github.com/nikonikowuw/Zhulong/internal/modules/storage"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// --- Camera ---

type cameraOut struct {
	Store     camera.CameraStore
	Service   *camera.CameraService
	StreamHub *camera.StreamHub
	Handler   *camera.Handler
	Lifecycle cameraLifecycle
	// Cipher and Manager are exported as concrete types so other domains can
	// (a) encrypt their own credentials with the same key and (b) register the fact
	// that camera.key must not be regenerated. Keeping them typed as interfaces
	// would hide the coupling the assembly depends on.
	Cipher       *camera.LazyCipher
	Manager      *camera.LifecycleManager
	CameraRoutes RouteRegistrar
}

type cameraParams struct {
	Config       Config
	DBProvider   database.DBProvider
	Engine       *engine.Engine
	AuthService  auth.AuthService
	AuditService *audit.Service
	Logger       *zap.Logger
}

func provideCamera(p cameraParams) (cameraOut, error) {
	camStore := camera.NewCameraStore(p.DBProvider)
	keyMgr := camera.NewKeyManager(p.Config.DataDir)
	lazyC := camera.NewLazyCipher()
	reg := camera.NewStateRegistry()
	hub := camera.NewEventHub(reg)

	engAdapter := camera.NewEngineMediaAdapter(p.Engine)
	streamHub := camera.NewStreamHub(engAdapter, camStore, lazyC, reg, hub, p.Logger)
	prober := camera.NewProbeService(p.Engine)
	describeClient := camera.NewDescribeClient()
	scheduler := camera.NewHealthScheduler(camStore, lazyC, reg, hub, describeClient, p.Logger)
	// 活跃流 4 秒超时判定只对 Go 侧逐包可见的预览流成立
	// （见 PacketActivitySource）。
	if err := scheduler.AttachPacketActivitySource(streamHub); err != nil {
		return cameraOut{}, fmt.Errorf("attach camera packet activity source: %w", err)
	}
	camSvc := camera.NewCameraService(camStore, lazyC, prober, reg, hub, scheduler, p.Logger)
	// authSvc is a required dependency of this provider (provideAuth always
	// supplies it), so the handler gets a real predicate rather than a nil one.
	validateSession := func(token string) bool {
		_, ok := p.AuthService.ValidateSession(token)
		return ok
	}
	camHandler := camera.NewHandler(camSvc, hub, streamHub, p.Logger, validateSession)
	if err := camHandler.AttachSessionTokenExtractor(auth.GetSessionToken); err != nil {
		return cameraOut{}, fmt.Errorf("attach camera session token extractor: %w", err)
	}

	camMgr := camera.NewLifecycleManager(camStore, keyMgr, lazyC, scheduler, hub, streamHub)

	return cameraOut{
		Store:        camStore,
		Service:      camSvc,
		StreamHub:    streamHub,
		Handler:      camHandler,
		Lifecycle:    camMgr,
		Cipher:       lazyC,
		Manager:      camMgr,
		CameraRoutes: camHandler,
	}, nil
}

// --- GB28181 ---

type gb28181Out struct {
	Store     *gb28181.Store
	Runtime   *gb28181.Runtime
	Service   *gb28181.Service
	Handler   *gb28181.Handler
	Lifecycle gb28181Lifecycle
	GBRoutes  RouteRegistrar
}

type gb28181Params struct {
	DBProvider    database.DBProvider
	CameraCipher  *camera.LazyCipher
	CameraManager *camera.LifecycleManager
	CameraService *camera.CameraService
	Logger        *zap.Logger
}

func provideGB28181(p gb28181Params) gb28181Out {
	// The domain builds its own SIP ingress (S1); passing no override keeps the
	// production wiring out of this provider.
	comp := gb28181.NewComponents(gb28181.ComponentsOptions{
		DBProvider:    p.DBProvider,
		Cipher:        p.CameraCipher,
		CameraCreator: gb28181CameraCreatorAdapter{svc: p.CameraService},
		CameraDeleter: p.CameraService,
		Logger:        p.Logger,
	})
	// The probe is registered on the camera lifecycle manager directly: that is the
	// only consumer, so it must not be exposed as a second assembly value that
	// nothing reads (a reader could then believe the wiring happens elsewhere).
	if p.CameraManager != nil {
		p.CameraManager.AddEncryptedDataProbe(comp.Store)
	}
	return gb28181Out{
		Store:     comp.Store,
		Runtime:   comp.Runtime,
		Service:   comp.Service,
		Handler:   comp.Handler,
		Lifecycle: comp.Lifecycle,
		GBRoutes:  comp.ProtectedRoutes,
	}
}

// --- Storage ---

type storageOut struct {
	Repository         storage.Repository
	Inspector          storage.PathInspector
	Gate               *storage.EmergencyGate
	Cleaner            *storage.CleanerEngine
	Service            *storage.Service
	Handler            *storage.Handler
	Lifecycle          storageLifecycle
	FileStore          *filestore.Manager
	FileStoreLifecycle fileStoreLifecycle
	ProtectedRoutes    RouteRegistrar
	namespaceRoots     map[string]string
	mountInspector     *filestoreMountInspectorAdapter
	asyncJobs          *asyncjob.Service
}

type storageParams struct {
	DBProvider   database.DBProvider
	AuditService *audit.Service
	Config       Config
	CamCipher    *camera.LazyCipher
	CamManager   *camera.LifecycleManager
	AsyncJobs    *asyncjob.Service
	Logger       *zap.Logger
}

func provideStorage(p storageParams) (storageOut, error) {
	var secretCipher storage.SecretCipher
	if p.CamCipher != nil {
		secretCipher = p.CamCipher
	}
	comp := storage.NewStorageComponentsWithCipher(
		p.DBProvider,
		secretCipher,
		storageAuditorAdapter{svc: p.AuditService},
		p.Logger,
	)
	if err := comp.Handler.AttachActorExtractor(auditActorExtractor); err != nil {
		return storageOut{}, fmt.Errorf("attach storage actor extractor: %w", err)
	}
	if p.CamManager != nil {
		p.CamManager.AddEncryptedDataProbe(comp.Service)
	}

	namespaceRoots := resolveLocalNamespaceRoots(p.Config)
	mountInspector := &filestoreMountInspectorAdapter{inspector: comp.Inspector}
	fsMgr := filestore.NewManager(filestore.ManagerConfig{
		Local: filestore.LocalConfig{
			RootDir:        storage.DefaultStorageConfig().MediaDirectory,
			NamespaceRoots: namespaceRoots,
			Inspector:      mountInspector,
			Logger:         p.Logger,
		},
		LocalFallback: true,
		Logger:        p.Logger,
	})

	if p.AsyncJobs != nil {
		p.AsyncJobs.RegisterHandler(comp.MigrationHandler)
	}

	return storageOut{
		Repository:         comp.Repository,
		Inspector:          comp.Inspector,
		Gate:               comp.Gate,
		Service:            comp.Service,
		Handler:            comp.Handler,
		Lifecycle:          comp.Lifecycle,
		FileStore:          fsMgr,
		FileStoreLifecycle: fsMgr,
		ProtectedRoutes:    comp.ProtectedRoutes,
		namespaceRoots:     namespaceRoots,
		mountInspector:     mountInspector,
		asyncJobs:          p.AsyncJobs,
	}, nil
}

type storageRemoteWiring struct {
	storageOut     storageOut
	recordStore    *record.Store
	recordingStore *eventclip.Store
	personStore    *person.Store
	spatialStore   *spatial.Store
	logger         *zap.Logger
}

func attachStorageRemoteDependencies(p storageRemoteWiring) error {
	if err := p.storageOut.Service.AttachRemoteDependencies(storage.RemoteDependencies{
		Store: p.storageOut.FileStore,
		PruneProvider: &appRemotePruneProvider{
			recordStore:    p.recordStore,
			recordingStore: p.recordingStore,
		},
		ClipReconciler: reconcileRemoteDeletedClips(p.recordingStore, p.logger),
		MigrationSource: newSQLiteStorageMigrationSource(storageMigrationSourceStores{
			recordStore:    p.recordStore,
			recordingStore: p.recordingStore,
			personStore:    p.personStore,
			spatialStore:   p.spatialStore,
		}, p.storageOut.namespaceRoots),
		AsyncJobs: p.storageOut.asyncJobs,
		ConfigChanged: makeFileStoreConfigSync(fileStoreConfigSyncDeps{
			mgr:            p.storageOut.FileStore,
			svc:            p.storageOut.Service,
			namespaceRoots: p.storageOut.namespaceRoots,
			inspector:      p.storageOut.mountInspector,
			logger:         p.logger,
		}),
	}); err != nil {
		return fmt.Errorf("attach storage remote dependencies: %w", err)
	}
	return nil
}

// --- Media file ---

type mediaFileParams struct {
	StorageSvc *storage.Service
	FileStore  *filestore.Manager
	Logger     *zap.Logger
}

type mediaFileOut struct {
	Service         *mediafile.Service
	Handler         *mediafile.Handler
	ProtectedRoutes RouteRegistrar
}

// provideMediaFile wires the read-only media file service onto the shared
// filestore.Manager and storage delivery policy.
func provideMediaFile(p mediaFileParams) mediaFileOut {
	comp := mediafile.NewMediaFileComponentsWithStore(mediafile.StoreOptions{
		Store:        p.FileStore,
		DeliveryMode: newStorageDeliveryModeProvider(p.StorageSvc),
		Logger:       p.Logger,
	})
	return mediaFileOut{
		Service:         comp.Service,
		Handler:         comp.Handler,
		ProtectedRoutes: comp.ProtectedRoutes,
	}
}
