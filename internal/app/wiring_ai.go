package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/algo/catalog"
	"github.com/nikonikowuw/Zhulong/internal/algo/faceextract"
	"github.com/nikonikowuw/Zhulong/internal/algo/runner"
	"github.com/nikonikowuw/Zhulong/internal/engine"
	"github.com/nikonikowuw/Zhulong/internal/modules/asyncjob"
	"github.com/nikonikowuw/Zhulong/internal/modules/camera"
	"github.com/nikonikowuw/Zhulong/internal/modules/person"
	"github.com/nikonikowuw/Zhulong/internal/modules/record"
	"github.com/nikonikowuw/Zhulong/internal/modules/task"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/platform/filestore"
)

// --- Algorithm ---

type algorithmOut struct {
	Store              *algorithm.Store
	Supervisor         *algorunner.Supervisor
	Service            *algorithm.Service
	Lifecycle          algorithmLifecycle
	GalleryBroadcaster *algorunner.GalleryBroadcaster
	ProtectedRoutes    RouteRegistrar
	UploadRoutes       RouteRegistrar
}

// newAlgorithmRuntime resolves the algorithm subsystem's on-disk layout. This is
// the one place that derives it; every algorithm component then shares the
// resulting value.
//
// There is no runner binary to point at any more: each package is executed
// through its own entry (algorunner.ResolveEntry), so the only host-side input
// left is where packages live. The root is made absolute on purpose — package
// processes inherit it as argv[0] and the orphan sweep matches on the absolute
// install layout, so a relative data directory would make both depend on the
// host's CWD.
func newAlgorithmRuntime(dataDir string) algorunner.Runtime {
	root := dataDir
	if abs, err := filepath.Abs(dataDir); err == nil {
		root = abs
	}
	return algorunner.Runtime{AlgorithmsDir: filepath.Join(root, "algorithms")}
}

type algorithmParams struct {
	DBProvider database.SQLProvider
	StreamHub  *camera.StreamHub
	Engine     *engine.Engine
	Config     Config
	TaskStore  *task.Store
	Logger     *zap.Logger
}

func provideAlgorithm(p algorithmParams) (algorithmOut, error) {
	comp := algorithm.NewAlgorithmComponents(
		p.DBProvider,
		newAlgorithmRuntime(p.Config.DataDir),
		algorithm.DetectHostPlatform(p.Config.AlgorithmTarget),
		p.Logger,
	)
	var streamHub task.AIStreamHub
	if p.StreamHub != nil {
		streamHub = p.StreamHub
	}
	taskBrokerResolver := task.NewBrokerSubscriptionResolver(p.TaskStore, streamHub, p.Logger)
	if err := comp.Supervisor.AttachBrokerSubscriptionResolver(taskBrokerResolver); err != nil {
		return algorithmOut{}, fmt.Errorf("attach broker subscription resolver: %w", err)
	}
	// 任务级配置（逐路流的 task_algorithms.config_json）走 Broker 广播 + 握手重放，
	// 进程级配置走 argv `--config`：argv 无法表达 per-stream 值。
	if err := comp.Supervisor.AttachTaskConfig(
		taskBrokerResolver,
		algorunner.NewTaskConfigBroadcaster(p.Engine, p.Logger),
	); err != nil {
		return algorithmOut{}, fmt.Errorf("attach task config: %w", err)
	}
	galleryBroadcaster := algorunner.NewGalleryBroadcaster(p.Engine, p.Logger)
	return algorithmOut{
		Store:              comp.Store,
		Supervisor:         comp.Supervisor,
		Service:            comp.Service,
		Lifecycle:          comp.Lifecycle,
		GalleryBroadcaster: galleryBroadcaster,
		ProtectedRoutes:    comp.ProtectedRoutes,
		UploadRoutes:       comp.UploadRoutes,
	}, nil
}

// --- Task ---

type taskOut struct {
	ConfigCache     *task.RegionConfigCache
	ClipPolicyCache *task.ClipPolicyCache
	ScheduleWorker  scheduleWorkerLifecycle
	ProtectedRoutes RouteRegistrar
}

func provideTaskStore(dbProvider database.SQLProvider) *task.Store {
	return task.NewStore(dbProvider)
}

type taskParams struct {
	Store       *task.Store
	AlgoService *algorithm.Service
	StreamHub   *camera.StreamHub
	Logger      *zap.Logger
}

func provideTaskComponents(p taskParams) (taskOut, error) {
	configCache := task.NewRegionConfigCache(p.Store, p.Logger)
	if err := p.StreamHub.AttachRegionConfigProvider(configCache); err != nil {
		return taskOut{}, fmt.Errorf("attach region config provider: %w", err)
	}

	clipPolicyCache := task.NewClipPolicyCache(p.Store, p.Logger, func(ctx context.Context) {
		p.StreamHub.RefreshRecorders(ctx)
	})
	if err := p.StreamHub.AttachClipPolicyProvider(clipPolicyCache); err != nil {
		return taskOut{}, fmt.Errorf("attach clip policy provider: %w", err)
	}

	// Both the algorithm supervisor and the caches must react to task changes.
	// The caches own their own error handling, so no adapter is needed here.
	listeners := []task.TaskChangeListener{
		p.AlgoService,
		configCache,
		clipPolicyCache,
	}
	// 任务级裁剪：Store 直接满足 camera.TaskCropProvider；
	// 保存后由监听器刷新媒体层。
	// 必须在 Service 构造后注册（保存事件在 UpdateTask/SaveTask 内同步广播）。
	if err := p.StreamHub.AttachTaskCropProvider(p.Store); err != nil {
		return taskOut{}, fmt.Errorf("attach task crop provider: %w", err)
	}
	service := task.NewService(p.Store, algorithmSpecAdapter{svc: p.AlgoService}, listeners, p.Logger)
	var cropRefresher task.CropRefresher
	if p.StreamHub != nil {
		cropRefresher = p.StreamHub
	}
	if err := service.AttachTaskSavedListener(task.NewCropRefreshListener(cropRefresher, p.Logger)); err != nil {
		return taskOut{}, fmt.Errorf("attach task saved listener: %w", err)
	}
	// The worker is started and stopped by lifecycleRuntime: it must observe an
	// open database and a started algorithm service, and stop before both are
	// torn down. An Fx hook start raced the migration; the ordered runtime owns it now.
	scheduleWorker := task.NewScheduleWorker(p.Store, listeners, p.Logger, 30*time.Second)

	handler := task.NewHandler(service)
	return taskOut{
		ConfigCache:     configCache,
		ClipPolicyCache: clipPolicyCache,
		ScheduleWorker:  scheduleWorker,
		ProtectedRoutes: handler,
	}, nil
}

// --- Person ---

type personOut struct {
	Store           *person.Store
	Service         *person.Service
	Lifecycle       personLifecycle
	ExtractorCloser io.Closer
	ProtectedRoutes RouteRegistrar
	UploadRoutes    RouteRegistrar
}

type personLifecycleWithExtractor struct {
	inner     personLifecycle
	extractor io.Closer
}

func (l personLifecycleWithExtractor) Start(ctx context.Context) error {
	return l.inner.Start(ctx)
}

func (l personLifecycleWithExtractor) Stop(ctx context.Context) error {
	var err error
	if l.inner != nil {
		err = l.inner.Stop(ctx)
	}
	if l.extractor != nil {
		err = errors.Join(err, l.extractor.Close())
	}
	return err
}

type personParams struct {
	DBProvider  database.SQLProvider
	Config      Config
	AlgStore    *algorithm.Store
	Broadcaster *algorunner.GalleryBroadcaster
	Supervisor  *algorunner.Supervisor
	RecordStore *record.Store
	AsyncJobs   *asyncjob.Service
	FileStore   *filestore.Manager
	Logger      *zap.Logger
}

func providePerson(p personParams) (personOut, error) {
	facesDir := p.Config.FacesDir
	if facesDir == "" {
		facesDir = filepath.Join(p.Config.DataDir, "faces")
	}
	// Collaborators are resolved before construction: the person components capture
	// their dependencies once and never swap them afterwards. All three are
	// required dependencies of this provider, so none of them can arrive nil.
	//
	// The face provider is resolved *per request* through the algorithm store: the
	// package can be upgraded, rolled back or reinstalled while the host runs, and a
	// client pinned to one path would keep enrolling with the old model.
	rt := newAlgorithmRuntime(p.Config.DataDir)
	providerID := p.Config.ExtractorAlgorithm
	extractor := newFaceFeatureExtractorAdapter(faceextract.New(faceextract.Options{
		Logger: p.Logger,
		Entry: func(ctx context.Context) (string, error) {
			installed, err := p.AlgStore.GetAlgorithm(ctx, providerID)
			if err != nil {
				return "", fmt.Errorf("face provider %q: %w", providerID, err)
			}
			return algorunner.ResolveEntry(rt.PackageDir(installed.ID, installed.Version), installed.ID)
		},
	}))
	notifier := &personGalleryAdapter{broadcaster: p.Broadcaster}
	keyBackfiller := &personKeyBackfillerAdapter{store: p.RecordStore}

	opts := person.Options{
		Extractor:                    extractor,
		GalleryNotifier:              notifier,
		RequirePersonIDForEnrollment: p.Config.RequirePersonIDForEnrollment,
		RecognitionKeyBackfiller:     keyBackfiller,
		AsyncJobs:                    p.AsyncJobs,
		FileStore:                    p.FileStore,
	}
	comp := person.NewPersonComponents(p.DBProvider, facesDir, p.Logger, opts)
	if p.AsyncJobs != nil {
		if comp.JobHandler != nil {
			p.AsyncJobs.RegisterHandler(comp.JobHandler)
		}
		if comp.ReextractJobHandler != nil {
			p.AsyncJobs.RegisterHandler(comp.ReextractJobHandler)
		}
	}
	if err := p.Supervisor.AttachGallerySync(
		&supervisorGallerySyncAdapter{service: comp.Service},
		p.Broadcaster,
	); err != nil {
		return personOut{}, errors.Join(fmt.Errorf("attach gallery sync: %w", err), extractor.Close())
	}
	return personOut{
		Store:           comp.Store,
		Service:         comp.Service,
		Lifecycle:       personLifecycleWithExtractor{inner: comp.Lifecycle, extractor: extractor},
		ExtractorCloser: extractor,
		ProtectedRoutes: comp.ProtectedRoutes,
		UploadRoutes:    comp.UploadRoutes,
	}, nil
}
