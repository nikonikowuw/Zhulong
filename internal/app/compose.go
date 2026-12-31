package app

import (
	"context"
	"time"

	"go.uber.org/zap"
)

// Lifecycle budgets. Fx used to default both to 15s, which is shorter than this
// host can legitimately need: startup runs SQLite migrations and initialises the
// native engine on eMMC, and shutdown drains the snapshot writer and the native
// log queue before destroying the engine. These values only have to be honest;
// exceeding a budget is reported and the process exits non-zero, so they stay
// well inside the 90s a default systemd TimeoutStopSec allows.
const (
	startupTimeout  = 60 * time.Second
	shutdownTimeout = 60 * time.Second
)

// routeCounts records how many registrars each route group received during
// assembly. It is the test baseline for the assembled surface and is logged once
// at startup.
type routeCounts struct {
	public    int
	protected int
	upload    int
	openAPI   int
}

// App is a fully constructed host. Construction happens in New; nothing runs
// until Run is called.
type App struct {
	runtime *lifecycleRuntime
	logger  *zap.Logger
	routes  routeCounts
}

// Run starts the host within startupTimeout, waits for ctx cancellation, then
// stops within shutdownTimeout. The start budget derives from the caller's
// context so a signal during startup aborts the boot (the lifecycle runtime rolls
// back whatever it had acquired); the stop budget is independent because the
// original context is already cancelled by then.
func (a *App) Run(ctx context.Context) error {
	startCtx, cancel := context.WithTimeout(ctx, startupTimeout)
	startErr := a.runtime.Start(startCtx)
	cancel()
	if startErr != nil {
		a.logger.Error("application failed to start", zap.Error(startErr))
		return startErr
	}
	a.logger.Info("HTTP route groups assembled",
		zap.Int("public", a.routes.public),
		zap.Int("protected", a.routes.protected),
		zap.Int("upload", a.routes.upload),
		zap.Int("openapi", a.routes.openAPI),
	)

	<-ctx.Done()

	stopCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if stopErr := a.runtime.Stop(stopCtx); stopErr != nil {
		a.logger.Error("application failed to stop", zap.Error(stopErr))
		return stopErr
	}
	return nil
}
