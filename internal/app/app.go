package app

import (
	"errors"
	"fmt"

	"github.com/nikonikowuw/Zhulong/internal/platform/webui"
)

// New assembles the host from a single explicit, dependency-ordered list of
// constructors. It does not open the database, start goroutines, or bind sockets:
// those are the lifecycleRuntime's Start responsibilities, so a construction
// failure can be reported before any runtime state exists.
//
// The order below is the real construction topology, not the old module listing.
// Three edges in particular are easy to break:
//   - async jobs must exist before storage, or storage silently loses the
//     migration job handler (the dependency used to be optional).
//   - the task store must exist before the algorithm components, because the
//     supervisor reads task configuration.
//   - record must exist before person, because person's record store is required.
func New(config Config) (application *App, err error) {
	logRes, err := provideLogger(config)
	if err != nil {
		return nil, fmt.Errorf("configure logging: %w", err)
	}
	// On a construction failure the sink was built but never prepared. Closing it
	// here releases whatever the destination acquired; the error is joined so the
	// original failure stays visible.
	defer func() {
		if err != nil {
			err = errors.Join(err, logRes.Sink.Close())
		}
	}()

	dbComp := provideDatabase(config, logRes.Logger)

	engineComp, err := provideEngine(config)
	if err != nil {
		return nil, err
	}

	nativeLogQueue, err := provideNativeLogQueue(logRes.Logger)
	if err != nil {
		return nil, err
	}

	auditComp := provideAudit(dbComp.SQLProvider, logRes.Logger)
	authComp := provideAuth(config, dbComp.SQLProvider, logRes.Logger)
	asyncJobsComp := provideAsyncJob(dbComp.SQLProvider, logRes.Logger)

	cameraComp, err := provideCamera(cameraParams{
		Config:       config,
		DBProvider:   dbComp.SQLProvider,
		Engine:       engineComp.Engine,
		AuthService:  authComp.AuthService,
		AuditService: auditComp.Service,
		Logger:       logRes.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("wire camera components: %w", err)
	}

	gbComp := provideGB28181(gb28181Params{
		DBProvider:    dbComp.SQLProvider,
		CameraCipher:  cameraComp.Cipher,
		CameraManager: cameraComp.Manager,
		CameraService: cameraComp.Service,
		Logger:        logRes.Logger,
	})

	networkComp := provideNetwork(config, authComp.AuthService, logRes.Logger)
	sysTimeComp := provideSystemTime(dbComp.SQLProvider, auditComp.Service, logRes.Logger)
	sysInfoComp := provideSystemInfo(dbComp.SQLProvider, logRes.Logger)

	storageComp, err := provideStorage(storageParams{
		DBProvider:   dbComp.SQLProvider,
		AuditService: auditComp.Service,
		Config:       config,
		CamCipher:    cameraComp.Cipher,
		CamManager:   cameraComp.Manager,
		AsyncJobs:    asyncJobsComp.Service,
		Logger:       logRes.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("wire storage components: %w", err)
	}

	mediaComp := provideMediaFile(mediaFileParams{
		StorageSvc: storageComp.Service,
		FileStore:  storageComp.FileStore,
		Logger:     logRes.Logger,
	})

	taskStore := provideTaskStore(dbComp.SQLProvider)

	algorithmComp, err := provideAlgorithm(algorithmParams{
		DBProvider: dbComp.SQLProvider,
		StreamHub:  cameraComp.StreamHub,
		Engine:     engineComp.Engine,
		Config:     config,
		TaskStore:  taskStore,
		Logger:     logRes.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("wire algorithm components: %w", err)
	}

	taskComp, err := provideTaskComponents(taskParams{
		Store:       taskStore,
		AlgoService: algorithmComp.Service,
		StreamHub:   cameraComp.StreamHub,
		Logger:      logRes.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("wire task components: %w", err)
	}

	recordingComp, err := provideRecording(recordingParams{
		DBProvider: dbComp.SQLProvider,
		StreamHub:  cameraComp.StreamHub,
		Engine:     engineComp.Engine,
		Storage:    storageComp.Service,
		FileStore:  storageComp.FileStore,
		MediaFiles: mediaComp.Service,
		Logger:     logRes.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("wire recording components: %w", err)
	}

	recordComp, err := provideRecord(recordParams{
		DBProvider:     dbComp.SQLProvider,
		StreamHub:      cameraComp.StreamHub,
		Storage:        storageComp.Service,
		FileStore:      storageComp.FileStore,
		MediaFiles:     mediaComp.Service,
		Recording:      recordingComp.Service,
		RecordingStore: recordingComp.Store,
		ClipPolicy:     taskComp.ClipPolicyCache,
		Logger:         logRes.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("wire record components: %w", err)
	}

	personComp, err := providePerson(personParams{
		DBProvider:  dbComp.SQLProvider,
		Config:      config,
		AlgStore:    algorithmComp.Store,
		Broadcaster: algorithmComp.GalleryBroadcaster,
		Supervisor:  algorithmComp.Supervisor,
		RecordStore: recordComp.Store,
		AsyncJobs:   asyncJobsComp.Service,
		FileStore:   storageComp.FileStore,
		Logger:      logRes.Logger,
	})
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil && personComp.ExtractorCloser != nil {
			err = errors.Join(err, personComp.ExtractorCloser.Close())
		}
	}()

	if err := recordComp.Service.AttachAlgorithmSnapshotReader(
		algorithmSnapshotReaderAdapter{store: algorithmComp.Store},
	); err != nil {
		return nil, fmt.Errorf("attach record algorithm snapshot reader: %w", err)
	}
	if err := recordComp.Service.AttachGalleryFaceReader(
		galleryFaceReaderAdapter{store: personComp.Store},
	); err != nil {
		return nil, fmt.Errorf("attach record gallery face reader: %w", err)
	}

	spatialComp, err := provideSpatial(
		dbComp.SQLProvider,
		config,
		storageComp.FileStore,
		cameraComp.Store,
		recordComp.Store,
		logRes.Logger,
	)
	if err != nil {
		return nil, err
	}
	if err := attachStorageRemoteDependencies(storageRemoteWiring{
		storageOut:     storageComp,
		recordStore:    recordComp.Store,
		recordingStore: recordingComp.Store,
		personStore:    personComp.Store,
		spatialStore:   spatialComp.Store,
		logger:         logRes.Logger,
	}); err != nil {
		return nil, err
	}
	apiTokenComp := provideAPIToken(dbComp.SQLProvider, logRes.Logger)

	statusComp := provideStatusSnapshotAdapter(statusSnapshotParams{
		Identity:       sysInfoComp.Identity,
		Hardware:       sysInfoComp.Service,
		Storage:        storageComp.Service,
		CameraService:  cameraComp.Service,
		Supervisor:     algorithmComp.Supervisor,
		AlgorithmStore: algorithmComp.Store,
		TaskStore:      taskStore,
		Engine:         engineComp.Engine,
		LogSink:        logRes.Sink,
		Config:         config,
	})

	openAPIComp := provideOpenAPI(openAPIParams{
		PersonService:  personComp.Service,
		StatusSnapshot: statusComp,
	})

	alertPushComp, err := provideAlertPush(alertPushParams{
		DBProvider:       dbComp.SQLProvider,
		CameraCipher:     cameraComp.Cipher,
		CameraManager:    cameraComp.Manager,
		MediaService:     mediaComp.Service,
		MediaHandler:     mediaComp.Handler,
		FileStore:        storageComp.FileStore,
		StorageSvc:       storageComp.Service,
		RecordService:    recordComp.Service,
		SystemInfo:       sysInfoComp.Identity,
		StatusSnapshot:   statusComp,
		CameraService:    cameraComp.Service,
		AlgorithmService: algorithmComp.Service,
		Config:           config,
		Logger:           logRes.Logger,
	})
	if err != nil {
		return nil, fmt.Errorf("wire alert push components: %w", err)
	}

	clientLogComp := provideClientLog(logRes.Logger)

	// Route groups are plain slices in a fixed order. Ordering is deterministic so
	// the assembled surface is reproducible; Gin would panic on a duplicate route
	// registration regardless of order.
	publicRoutes := []RouteRegistrar{
		authComp.PublicRoutes,
		networkComp.PublicRoutes,
		clientLogComp.PublicRoutes,
		alertPushComp.SignedMediaRoutes,
	}
	protectedRoutes := []RouteRegistrar{
		auditComp.AuditRoutes,
		cameraComp.CameraRoutes,
		gbComp.GBRoutes,
		networkComp.ProtectedRoutes,
		sysTimeComp.ProtectedRoutes,
		sysInfoComp.ProtectedRoutes,
		storageComp.ProtectedRoutes,
		mediaComp.ProtectedRoutes,
		algorithmComp.ProtectedRoutes,
		taskComp.ProtectedRoutes,
		asyncJobsComp.ProtectedRoutes,
		personComp.ProtectedRoutes,
		recordComp.ProtectedRoutes,
		spatialComp.ProtectedRoutes,
		apiTokenComp.ProtectedRoutes,
		alertPushComp.ProtectedRoutes,
	}
	uploadRoutes := []RouteRegistrar{
		algorithmComp.UploadRoutes,
		personComp.UploadRoutes,
		spatialComp.UploadRoutes,
	}
	openAPIRoutes := []RouteRegistrar{openAPIComp.OpenAPIRoutes}

	router := newRouter(RouterParams{
		Logger:          logRes.Logger,
		Config:          config,
		Database:        dbComp.Store,
		Native:          engineComp.Engine,
		AuthService:     authComp.AuthService,
		AuditService:    auditComp.Service,
		Assets:          webui.FileSystem(),
		LogSink:         logRes.Sink,
		PublicRoutes:    publicRoutes,
		ProtectedRoutes: protectedRoutes,
		UploadRoutes:    uploadRoutes,
		APITokenService: apiTokenComp.Service,
		OpenAPIRoutes:   openAPIRoutes,
	})

	server, err := newHTTPServer(config, router)
	if err != nil {
		return nil, err
	}

	runtime := newLifecycleRuntime(runtimeParams{
		Database:    dbComp.Lifecycle,
		Native:      engineComp.Lifecycle,
		NativeLog:   nativeLogQueue,
		Camera:      cameraComp.Lifecycle,
		GB28181:     gbComp.Lifecycle,
		Audit:       auditComp.Lifecycle,
		Network:     networkComp.Lifecycle,
		SystemTime:  sysTimeComp.Lifecycle,
		SystemInfo:  sysInfoComp.Lifecycle,
		Storage:     storageComp.Lifecycle,
		FileStore:   storageComp.FileStoreLifecycle,
		Algorithm:   algorithmComp.Lifecycle,
		Person:      personComp.Lifecycle,
		AsyncJobs:   asyncJobsComp.Lifecycle,
		Record:      recordComp.Lifecycle,
		Snapshot:    recordComp.SnapshotLifecycle,
		Recording:   recordingComp.Lifecycle,
		Spatial:     spatialComp.Lifecycle,
		AlertPush:   alertPushComp.Lifecycle,
		APIToken:    apiTokenComp.Lifecycle,
		TaskWorker:  taskComp.ScheduleWorker,
		ConfigCache: taskComp.ConfigCache,
		ClipPolicy:  taskComp.ClipPolicyCache,
		Server:      server,
		Logger:      logRes.Logger,
		Config:      config,
		LogLevel:    logRes.Level,
		LogPressure: logRes.Pressure,
		LogSink:     logRes.Sink,
	})

	counts := routeCounts{
		public:    len(publicRoutes),
		protected: len(protectedRoutes),
		upload:    len(uploadRoutes),
		openAPI:   len(openAPIRoutes),
	}

	return &App{
		runtime: runtime,
		logger:  logRes.Logger,
		routes:  counts,
	}, nil
}
