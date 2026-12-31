package network

import (
	"context"

	"github.com/gin-gonic/gin"
	"github.com/nikonikowuw/Zhulong/internal/platform/httpmiddleware"
	"go.uber.org/zap"
)

// NetworkLifecycle manages host network startup checks (e.g. boot auto-rollback).
type NetworkLifecycle interface {
	Start(ctx context.Context) error
	Stop(ctx context.Context) error
}

type networkLifecycleImpl struct {
	service  *NetworkService
	provider *lazyProvider
	logger   *zap.Logger
}

func (l *networkLifecycleImpl) Start(ctx context.Context) error {
	// Detection is deferred to here so that dependency injection wiring stays side-effect free.
	l.provider.resolve()

	l.logger.Info("Checking network watchdog boot status...")
	return l.service.OnBootCheck(ctx)
}

func (l *networkLifecycleImpl) Stop(ctx context.Context) error {
	l.logger.Info("Stopping network service and disarming transient operations...")
	return l.service.Stop(ctx)
}

// RouteRegistrar defines a modular component that mounts its HTTP routes onto a Gin RouterGroup.
type RouteRegistrar interface {
	RegisterRoutes(rg *gin.RouterGroup)
}

// Options carries the host-specific inputs the network components need at construction time.
type Options struct {
	DataDir      string
	CustomScript string
	// HTTPAddress is the host listen address, e.g. "127.0.0.1:8000". Only its port is used.
	HTTPAddress string
	// TLSEnabled selects https:// when building confirmation URLs.
	TLSEnabled bool
	// SessionValidator reports whether a request on the public confirm/rollback routes
	// carries a valid authenticated session cookie.
	SessionValidator SessionValidator
	// PublicRateLimiter optionally overrides the default per-IP rate limiter on public
	// confirm/rollback routes.
	PublicRateLimiter gin.HandlerFunc
}

// NetworkComponents bundles all instantiated network services and adapters.
type NetworkComponents struct {
	Provider        NetworkProvider
	Watchdog        *WatchdogManager
	Service         *NetworkService
	Handler         *Handler
	Lifecycle       NetworkLifecycle
	ProtectedRoutes RouteRegistrar
	PublicRoutes    RouteRegistrar
}

// NewNetworkComponents creates and wires the network module components.
//
// Construction is side-effect free: host network stack detection happens in
// NetworkLifecycle.Start (see lazyProvider), not here.
func NewNetworkComponents(opts Options, logger *zap.Logger) NetworkComponents {
	if logger == nil {
		logger = zap.NewNop()
	}

	provider := newLazyProvider(opts.CustomScript, logger)
	watchdog := NewWatchdogManager(opts.DataDir, provider, logger)
	service := NewNetworkService(
		provider,
		watchdog,
		portOf(opts.HTTPAddress),
		logger,
	)
	service.SetTLSEnabled(opts.TLSEnabled)
	handler := NewHandler(service)
	handler.setSessionValidator(opts.SessionValidator)
	if opts.PublicRateLimiter != nil {
		handler.setPublicRateLimiter(opts.PublicRateLimiter)
	} else {
		limiter := httpmiddleware.NewIPRateLimiter(httpmiddleware.RateLimitConfig{
			PerMinute: 30,
			Burst:     10,
			LogScope:  "network public",
		})
		handler.setPublicRateLimiter(httpmiddleware.RateLimit(limiter, logger))
	}
	lifecycle := &networkLifecycleImpl{
		service:  service,
		provider: provider,
		logger:   logger,
	}

	return NetworkComponents{
		Provider:        provider,
		Watchdog:        watchdog,
		Service:         service,
		Handler:         handler,
		Lifecycle:       lifecycle,
		ProtectedRoutes: handler,
		PublicRoutes:    handler.PublicRouteRegistrar(),
	}
}
