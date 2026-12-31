package app

import (
	"fmt"

	"go.uber.org/zap"

	"github.com/nikonikowuw/Zhulong/internal/engine"
	"github.com/nikonikowuw/Zhulong/internal/engine/nativelog"
	"github.com/nikonikowuw/Zhulong/internal/host/network"
	"github.com/nikonikowuw/Zhulong/internal/host/systeminfo"
	"github.com/nikonikowuw/Zhulong/internal/host/systemtime"
	"github.com/nikonikowuw/Zhulong/internal/modules/apitoken"
	"github.com/nikonikowuw/Zhulong/internal/modules/asyncjob"
	"github.com/nikonikowuw/Zhulong/internal/modules/audit"
	audithttp "github.com/nikonikowuw/Zhulong/internal/modules/audit/http"
	"github.com/nikonikowuw/Zhulong/internal/modules/auth"
	"github.com/nikonikowuw/Zhulong/internal/modules/clientlog"
	"github.com/nikonikowuw/Zhulong/internal/platform/database"
	"github.com/nikonikowuw/Zhulong/internal/platform/httpmiddleware"
)

// --- Database ---

type databaseOut struct {
	Store       *database.Store
	Provider    database.DBProvider
	SQLProvider database.SQLProvider
	Lifecycle   databaseLifecycle
}

func provideDatabase(config Config, logger *zap.Logger) databaseOut {
	store := database.New(config.DataDir, logger)
	return databaseOut{
		Store:       store,
		Provider:    store,
		SQLProvider: store,
		Lifecycle:   store,
	}
}

// --- Engine ---

type engineOut struct {
	Engine    *engine.Engine
	Lifecycle engineLifecycle
}

func provideEngine(cfg Config) (engineOut, error) {
	eng := engine.New()
	var backend engine.DecodeBackend
	switch cfg.Decode.Backend {
	case "mpp":
		backend = engine.DecodeBackendMPP
	case "ascend":
		backend = engine.DecodeBackendAscend
	case "ffmpeg":
		backend = engine.DecodeBackendFFmpeg
	default:
		backend = engine.DecodeBackendAuto
	}
	policy := engine.DecodePolicy{
		Backend:               backend,
		AllowSoftwareFallback: cfg.Decode.AllowSoftwareFallback,
		MaxSessions:           cfg.Decode.MaxSessions,
	}
	if err := eng.ConfigureDecode(policy); err != nil {
		return engineOut{}, fmt.Errorf("configure decode policy: %w", err)
	}
	return engineOut{
		Engine:    eng,
		Lifecycle: eng,
	}, nil
}

// --- Native log queue ---

func provideNativeLogQueue(logger *zap.Logger) (*nativelog.Queue, error) {
	return nativelog.NewQueue(256, logger)
}

// --- Audit ---

type auditOut struct {
	Store       *audit.Store
	Service     *audit.Service
	Handler     *audithttp.Handler
	Lifecycle   auditLifecycle
	AuditRoutes RouteRegistrar
}

func provideAudit(dbProvider database.SQLProvider, logger *zap.Logger) auditOut {
	store := audit.NewStore(dbProvider)
	svc := audit.NewService(store, logger, audit.DefaultConfig())
	handler := audithttp.NewHandler(svc, logger)
	return auditOut{
		Store:       store,
		Service:     svc,
		Handler:     handler,
		Lifecycle:   svc,
		AuditRoutes: handler,
	}
}

// --- Auth ---

type authOut struct {
	UserStore    auth.UserStore
	SessionStore auth.SessionStore
	AuthService  auth.AuthService
	Handler      *auth.Handler
	PublicRoutes RouteRegistrar
}

func provideAuth(config Config, dbProvider database.SQLProvider, logger *zap.Logger) authOut {
	userStore := auth.NewUserStore(dbProvider)
	sessionStore := auth.NewMemorySessionStore(config.SessionTTL)
	authSvc := auth.NewAuthService(userStore, sessionStore, nil, logger)
	handler := auth.NewHandler(authSvc)
	return authOut{
		UserStore:    userStore,
		SessionStore: sessionStore,
		AuthService:  authSvc,
		Handler:      handler,
		PublicRoutes: handler,
	}
}

// --- Network ---

type networkOut struct {
	Provider        network.NetworkProvider
	Watchdog        *network.WatchdogManager
	Service         *network.NetworkService
	Handler         *network.Handler
	Lifecycle       networkLifecycle
	ProtectedRoutes RouteRegistrar
	PublicRoutes    RouteRegistrar
}

func provideNetwork(config Config, logger *zap.Logger) networkOut {
	comp := network.NewNetworkComponents(network.Options{
		DataDir:      config.DataDir,
		CustomScript: config.CustomScript,
		HTTPAddress:  config.HTTPAddress,
	}, logger)
	return networkOut{
		Provider:        comp.Provider,
		Watchdog:        comp.Watchdog,
		Service:         comp.Service,
		Handler:         comp.Handler,
		Lifecycle:       comp.Lifecycle,
		ProtectedRoutes: comp.ProtectedRoutes,
		PublicRoutes:    comp.PublicRoutes,
	}
}

// --- System time ---

type systemTimeOut struct {
	Driver          systemtime.ClockDriver
	Repository      systemtime.Repository
	Service         *systemtime.TimeService
	Handler         *systemtime.Handler
	Lifecycle       systemTimeLifecycle
	ProtectedRoutes RouteRegistrar
}

func provideSystemTime(
	dbProvider database.SQLProvider,
	auditSvc *audit.Service,
	logger *zap.Logger,
) systemTimeOut {
	comp := systemtime.NewTimeComponents(dbProvider, auditSvc, logger)
	return systemTimeOut{
		Driver:          comp.Driver,
		Repository:      comp.Repository,
		Service:         comp.Service,
		Handler:         comp.Handler,
		Lifecycle:       comp.Lifecycle,
		ProtectedRoutes: comp.ProtectedRoutes,
	}
}

// --- System info ---

type systemInfoOut struct {
	Service         *systeminfo.Service
	Identity        *systeminfo.IdentityService
	Handler         *systeminfo.Handler
	Lifecycle       systemInfoLifecycle
	ProtectedRoutes RouteRegistrar
}

func provideSystemInfo(dbProvider database.SQLProvider, logger *zap.Logger) systemInfoOut {
	comp := systeminfo.NewSystemInfoComponents(dbProvider, logger)
	return systemInfoOut{
		Service:         comp.Service,
		Identity:        comp.Identity,
		Handler:         comp.Handler,
		Lifecycle:       comp.Lifecycle,
		ProtectedRoutes: comp.ProtectedRoutes,
	}
}

// --- Async job ---

type asyncJobOut struct {
	Service         *asyncjob.Service
	Lifecycle       asyncJobLifecycle
	ProtectedRoutes RouteRegistrar
}

func provideAsyncJob(
	dbProvider database.SQLProvider,
	logger *zap.Logger,
) asyncJobOut {
	comp := asyncjob.NewAsyncJobComponents(dbProvider, logger)
	// The job worker is started and stopped through lifecycleRuntime, not its own
	// hook: it must be quiesced before person, the native engine and SQLite go
	// away, and only the ordered stop sequence can guarantee that.
	return asyncJobOut{
		Service:         comp.Service,
		Lifecycle:       comp,
		ProtectedRoutes: comp.ProtectedRoutes,
	}
}

// --- API token ---

type apiTokenOut struct {
	Store           *apitoken.Store
	Service         *apitoken.Service
	Lifecycle       apiTokenLifecycle
	Handler         *apitoken.Handler
	ProtectedRoutes RouteRegistrar
}

func provideAPIToken(provider database.SQLProvider, logger *zap.Logger) apiTokenOut {
	store := apitoken.NewStore(provider)
	svc := apitoken.NewService(store, logger)
	handler := apitoken.NewHandler(svc, logger)
	return apiTokenOut{
		Store:           store,
		Service:         svc,
		Lifecycle:       svc,
		Handler:         handler,
		ProtectedRoutes: handler,
	}
}

// --- Client log ---

type clientLogOut struct {
	Handler      *clientlog.Handler
	Limiter      *httpmiddleware.IPRateLimiter
	PublicRoutes RouteRegistrar
}

// provideClientLog builds the unauthenticated browser error ingestion surface.
//
// The endpoint is public on purpose: browser errors peak when a session has
// expired. That means its bounds are the only protection, so they are
// constructed here rather than defaulted at the call site. The per-IP values are
// fixed by the API contract; the process-wide values are provisional defaults
// that a deployment profile may override and that are NOT a signed budget.
func provideClientLog(logger *zap.Logger) clientLogOut {
	limiter := httpmiddleware.NewIPRateLimiter(httpmiddleware.RateLimitConfig{})
	handler := clientlog.NewHandler(logger, limiter)
	return clientLogOut{
		Handler:      handler,
		Limiter:      limiter,
		PublicRoutes: handler,
	}
}
