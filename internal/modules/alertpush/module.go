package alertpush

import (
	"context"
	"fmt"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/modules/mediafile"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
)

// Options holds parameters required to instantiate AlertPush components.
type Options struct {
	DBProvider   database.SQLProvider
	Cipher       Cipher
	MediaService *mediafile.Service
	MediaHandler *mediafile.Handler
	GalleryMedia MediaReader
	DataDir      string
	Config       Config
	Logger       *zap.Logger
}

// Components bundles the initialized singletons of the alertpush domain.
type Components struct {
	Store              *Store
	Service            *Service
	Dispatcher         *Dispatcher
	Handler            *Handler
	SignedMediaHandler *SignedMediaHandler
	Lifecycle          Lifecycle
	ProtectedRoutes    RouteRegistrar
	SignedMediaRoutes  RouteRegistrar
}

// Lifecycle controls startup and shutdown of the alert push dispatcher.
type Lifecycle interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
}

// RouteRegistrar allows route registration onto a router group.
type RouteRegistrar interface {
	RegisterRoutes(rg *gin.RouterGroup)
}

type alertPushLifecycleImpl struct {
	signer     *URLSigner
	dataDir    string
	dispatcher *Dispatcher
	logger     *zap.Logger
}

// NewComponents constructs all AlertPush components.
func NewComponents(opts Options) Components {
	logger := opts.Logger
	if logger == nil {
		logger = zap.NewNop()
	}

	signer := NewEmptyURLSigner()
	store := NewStore(opts.DBProvider, opts.Cipher)
	dispatcher := NewDispatcher(DispatcherOptions{
		Store:        store,
		Signer:       signer,
		Media:        opts.MediaService,
		GalleryMedia: opts.GalleryMedia,
		Config:       opts.Config,
		Logger:       logger,
	})
	service := NewService(ServiceOptions{
		Store:        store,
		Dispatcher:   dispatcher,
		Signer:       signer,
		Media:        opts.MediaService,
		GalleryMedia: opts.GalleryMedia,
		Config:       opts.Config,
		Logger:       logger,
	})
	handler := NewHandler(service, store, logger)
	signedMediaHandler := NewSignedMediaHandlerWithOptions(SignedMediaHandlerOptions{
		Signer:       signer,
		MediaHandler: opts.MediaHandler,
		GalleryMedia: opts.GalleryMedia,
		RatePerMin:   opts.Config.SignedMediaRateLimitPerMin,
		RateBurst:    opts.Config.SignedMediaRateLimitBurst,
		Logger:       logger,
	})

	lifecycle := &alertPushLifecycleImpl{
		signer:     signer,
		dataDir:    opts.DataDir,
		dispatcher: dispatcher,
		logger:     logger.Named("alertpush.lifecycle"),
	}

	return Components{
		Store:              store,
		Service:            service,
		Dispatcher:         dispatcher,
		Handler:            handler,
		SignedMediaHandler: signedMediaHandler,
		Lifecycle:          lifecycle,
		ProtectedRoutes:    handler,
		SignedMediaRoutes:  signedMediaHandler,
	}
}

func (l *alertPushLifecycleImpl) Start(ctx context.Context) error {
	var signerErr error
	if l.signer != nil && l.dataDir != "" {
		if err := initSignerFromDataDir(l.signer, l.dataDir); err != nil {
			signerErr = err
			l.logger.Warn(
				"failed to load or create media signing key, signed URL feature degraded",
				zap.Error(err),
			)
		}
	}
	if l.dispatcher != nil {
		if err := l.dispatcher.Start(ctx); err != nil {
			return err
		}
	}
	if signerErr != nil {
		return fmt.Errorf("init media signing key: %w", signerErr)
	}
	l.logger.Info("alertpush dispatcher started")
	return nil
}

func (l *alertPushLifecycleImpl) Stop(ctx context.Context) error {
	if l.dispatcher != nil {
		if err := l.dispatcher.Stop(ctx); err != nil {
			return err
		}
	}
	l.logger.Info("alertpush dispatcher stopped")
	return nil
}
