package person

import (
	"context"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/platform/database"
)

// PersonComponents groups instantiated person domain services.
type PersonComponents struct {
	Store               *Store
	Service             *Service
	Handler             *Handler
	JobHandler          *FaceImportJobHandler
	ReextractJobHandler *FaceReextractJobHandler
	Lifecycle           PersonLifecycle
	ProtectedRoutes     RouteRegistrar
	UploadRoutes        RouteRegistrar
}

// PersonLifecycle defines lifecycle hooks for person domain.
type PersonLifecycle interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
}

// personLifecycleImpl satisfies the host lifecycle contract for the person domain.
// Ephemeral directory creation and stale artifact cleanup are executed during Start.
type personLifecycleImpl struct {
	service *Service
	logger  *zap.Logger
}

func (l *personLifecycleImpl) Start(ctx context.Context) error {
	l.logger.Info("person service started")
	if l.service == nil {
		return nil
	}
	return l.service.Start(ctx)
}

func (l *personLifecycleImpl) Stop(_ context.Context) error {
	l.logger.Info("person service stopped")
	return nil
}

// RouteRegistrar allows route registration.
type RouteRegistrar interface {
	RegisterRoutes(rg *gin.RouterGroup)
}

// NewPersonComponents constructs all person domain singletons.
//
// Every collaborator — including the optional gallery notifier and the record-domain
// key backfiller — arrives in Options and is captured here. Nothing in this package
// supports swapping a dependency after construction.
func NewPersonComponents(
	dbProvider database.SQLProvider,
	facesDir string,
	logger *zap.Logger,
	opts Options,
) *PersonComponents {
	store := NewStore(dbProvider)
	service := NewService(
		store,
		facesDir,
		logger,
		opts,
	)
	handler := NewHandler(service, logger)
	jobHandler := NewFaceImportJobHandler(service)
	reextractJobHandler := NewFaceReextractJobHandler(service)

	return &PersonComponents{
		Store:               store,
		Service:             service,
		Handler:             handler,
		JobHandler:          jobHandler,
		ReextractJobHandler: reextractJobHandler,
		Lifecycle:           &personLifecycleImpl{service: service, logger: logger},
		ProtectedRoutes:     handler,
		UploadRoutes:        handler.UploadRouteRegistrar(),
	}
}
