package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"

	"go.uber.org/zap"
)

// lifecycleStopOrder is the single authoritative teardown order. It is not the
// reverse of the startup list: task-worker and GB28181 must quiesce before the
// camera StreamHub, record must drain before the snapshot worker and storage,
// and native logging must survive until after the engine is closed.
//
// Every name with a non-nil stop in buildStages must appear exactly once here;
// TestStopOrderCoversEveryStoppableStage enforces that.
var lifecycleStopOrder = []string{
	"http",
	"task_worker",
	"gb28181",
	"camera",
	"async_jobs",
	"algorithm",
	"person",
	"spatial",
	"alertpush",
	"record",
	"snapshot",
	"recording",
	"storage",
	"file_store",
	"system_info",
	"system_time",
	"network",
	"audit",
	"api_token",
	"native",
	"database",
}

// buildStages returns the startup list in the exact order the host has always
// used. Conditional entries mirror the old `if r.xxx != nil` branches; the
// relative order of the remaining stages must not change without updating
// backend/host-runtime-contract.md §3 and the lifecycle tests.
func (r *lifecycleRuntime) buildStages() []*stage {
	stages := make([]*stage, 0, 28)

	if r.logSink != nil {
		stages = append(stages, &stage{
			name:     "logging",
			required: true,
			start:    r.startLogSink,
		})
	}

	stages = append(stages, &stage{
		name:             "database",
		required:         true,
		stopOnStartError: true,
		start:            r.startDatabase,
		stop:             r.stopDatabase,
	})

	if r.configCache != nil {
		cache := r.configCache
		stages = append(stages, &stage{
			name:  "region_config_cache",
			start: func(ctx context.Context) error { return cache.Reload(ctx) },
		})
	}
	if r.clipPolicy != nil {
		cache := r.clipPolicy
		stages = append(stages, &stage{
			name:  "clip_policy_cache",
			start: func(ctx context.Context) error { return cache.Reload(ctx) },
		})
	}

	if r.audit != nil {
		stages = append(stages, &stage{
			name:     "audit",
			required: true,
			start: func(ctx context.Context) error {
				if err := r.audit.Start(ctx); err != nil {
					return fmt.Errorf("start audit service: %w", err)
				}
				return nil
			},
			stop: func(ctx context.Context) error {
				if err := r.audit.Stop(ctx); err != nil {
					return fmt.Errorf("stop audit service: %w", err)
				}
				return nil
			},
		})
	}

	if r.network != nil {
		stages = append(stages, &stage{
			name:  "network",
			start: r.network.Start,
			stop:  wrappedStop(r.network.Stop, "stop network service"),
		})
	}
	if r.systemTime != nil {
		stages = append(stages, &stage{
			name:  "system_time",
			start: r.systemTime.Start,
			stop:  wrappedStop(r.systemTime.Stop, "stop system time service"),
		})
	}
	if r.systemInfo != nil {
		stages = append(stages, &stage{
			name:  "system_info",
			start: r.systemInfo.Start,
			stop:  wrappedStop(r.systemInfo.Stop, "stop system info service"),
		})
	}

	if r.fileStore != nil {
		// No start work: reaching this point means a later failure must close it.
		stages = append(stages, &stage{
			name:     "file_store",
			required: true,
			stop: func(context.Context) error {
				if err := r.fileStore.Close(); err != nil {
					return fmt.Errorf("close filestore manager: %w", err)
				}
				return nil
			},
		})
	}

	if r.storage != nil {
		stages = append(stages, &stage{
			name: "storage",
			start: func(ctx context.Context) error {
				// Registered before Start so a first probe that already finds the
				// disk full still reaches the logger.
				if observer, ok := r.storage.(writeStateObserver); ok {
					observer.RegisterWriteObserver(r.applyStorageWriteState)
				}
				return r.storage.Start(ctx)
			},
			stop: func(ctx context.Context) error {
				if err := r.storage.Stop(ctx); err != nil {
					return fmt.Errorf("stop storage service: %w", err)
				}
				return nil
			},
		})
	}

	if r.person != nil {
		stages = append(stages, &stage{
			name:  "person",
			start: r.person.Start,
			stop:  wrappedStop(r.person.Stop, "stop person service"),
		})
	}
	if r.asyncJobs != nil {
		// The job queue starts after person: its handlers are registered at graph
		// construction, and person's Start sweeps stale staging directories that a
		// running worker would otherwise race.
		stages = append(stages, &stage{
			name:  "async_jobs",
			start: r.asyncJobs.Start,
			stop:  wrappedStop(r.asyncJobs.Stop, "stop async job service"),
		})
	}
	if r.spatial != nil {
		stages = append(stages, &stage{
			name:  "spatial",
			start: r.spatial.Start,
			stop:  wrappedStop(r.spatial.Stop, "stop spatial service"),
		})
	}

	if r.recording != nil {
		stages = append(stages, &stage{
			name:  "recording",
			start: r.recording.Start,
			stop:  wrappedStop(r.recording.Stop, "stop recording service"),
		})
	}

	if r.snapshot != nil {
		// 抓拍 worker 必须先于 record 启动：record 在 Start 之后就可能登记抓拍任务。
		stages = append(stages, &stage{
			name:  "snapshot",
			start: func(context.Context) error { r.snapshot.Start(); return nil },
			stop:  func(context.Context) error { r.snapshot.Stop(); return nil },
		})
	}

	if r.record != nil {
		stages = append(stages, &stage{
			name: "record",
			start: func(ctx context.Context) error {
				recordCtx, cancel := context.WithCancel(context.Background())
				r.recordCancel = cancel
				return r.record.Start(recordCtx)
			},
			stop: func(ctx context.Context) error {
				if r.recordCancel != nil {
					r.recordCancel()
					r.recordCancel = nil
				}
				return wrappedStop(r.record.Stop, "stop record service")(ctx)
			},
		})
	}

	if r.apiToken != nil {
		// No start work; it sits before the native stages so a startup failure
		// that reaches native still closes it, matching the old rollback boundary.
		stages = append(stages, &stage{
			name:     "api_token",
			required: true,
			stop: func(context.Context) error {
				r.logger.Info("draining API token in-flight updates")
				if err := r.apiToken.Close(); err != nil {
					r.logger.Warn("failed to close API token service gracefully", zap.Error(err))
					return err
				}
				return nil
			},
		})
	}

	// One stage, three ordered pieces. stopOnStartError makes a half-started
	// native reachable by rollback; stopNative's internal state then decides how
	// much of the chain is safe to unwind, exactly like the old closeNative.
	r.nativeState = &nativeLifecycleState{}
	stages = append(stages, &stage{
		name:             "native",
		required:         true,
		stopOnStartError: true,
		start:            r.startNative,
		stop:             r.stopNative,
	})

	if r.camera != nil {
		stages = append(stages, &stage{
			name:     "camera_cipher",
			required: true,
			start: func(ctx context.Context) error {
				if err := r.camera.InitCipher(ctx); err != nil {
					return fmt.Errorf("initialize camera cipher: %w", err)
				}
				return nil
			},
		})
		if _, ok := r.storage.(remoteStoreSyncer); ok {
			stages = append(stages, &stage{
				name: "storage_remote",
				start: func(ctx context.Context) error {
					syncer := r.storage.(remoteStoreSyncer)
					if err := syncer.SyncStore(ctx); err != nil {
						r.degradedStart("storage_remote", err)
						return nil
					}
					if rec, ok := r.recording.(pendingUploadRecoverer); ok {
						if err := rec.RecoverPendingUploads(ctx); err != nil {
							r.degradedStart("recording_recovery", err)
						}
					}
					return nil
				},
			})
		}
		stages = append(stages, &stage{
			name:     "camera",
			required: true,
			start: func(ctx context.Context) error {
				if err := r.camera.Start(ctx); err != nil {
					return fmt.Errorf("start camera scheduler: %w", err)
				}
				return nil
			},
			stop: func(context.Context) error {
				r.camera.Stop()
				return nil
			},
		})
	}

	if r.gb28181 != nil {
		// GB28181 接入属于可降级子系统：配置无效或 listener bind 失败时
		// 只记录降级，不能连带整个 Web 管理面起不来。
		stages = append(stages, &stage{
			name:  "gb28181",
			start: r.gb28181.Start,
			stop:  r.gb28181.Stop,
		})
	}
	if r.alertPush != nil {
		stages = append(stages, &stage{
			name:  "alertpush",
			start: r.alertPush.Start,
			stop:  wrappedStop(r.alertPush.Stop, "stop alert push dispatcher"),
		})
	}
	if r.algorithm != nil {
		// 算法管理必须在 native 引擎启动与 camera 初始化之后启动：
		// 开机自动拉起 active 算法时才能解密 URI 并建立 AI 物理流。
		stages = append(stages, &stage{
			name:  "algorithm",
			start: r.algorithm.Start,
			stop:  wrappedStop(r.algorithm.Stop, "stop algorithm service"),
		})
	}
	if r.taskWorker != nil {
		stages = append(stages, &stage{
			name:  "task_worker",
			start: func(context.Context) error { r.taskWorker.Start(); return nil },
			stop:  func(context.Context) error { r.taskWorker.Stop(); return nil },
		})
	}

	stages = append(stages, &stage{
		name:     "http",
		required: true,
		start:    func(context.Context) error { return r.startHTTP() },
		stop:     r.stopHTTP,
	})

	return stages
}

func wrappedStop(stop func(context.Context) error, label string) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := stop(ctx); err != nil {
			return fmt.Errorf("%s: %w", label, err)
		}
		return nil
	}
}

func (r *lifecycleRuntime) startLogSink(context.Context) error {
	if err := r.logSink.Prepare(); err != nil {
		return fmt.Errorf("prepare application log sink: %w", err)
	}
	// A file destination that could not be opened degrades to stderr instead of
	// aborting the boot (see resilientSink), so the failure has to be reported
	// here or it disappears. Health is cheap by contract: it must not touch the
	// file, or /health would inherit the disk's latency.
	if sinkErr, dropped := r.logSink.Health(); sinkErr != nil || dropped > 0 {
		r.degradedStart("logging", sinkErr)
	}
	return nil
}

func (r *lifecycleRuntime) startDatabase(ctx context.Context) error {
	if err := r.database.OpenAndMigrate(ctx); err != nil {
		return fmt.Errorf("open database and apply migrations: %w", err)
	}
	return nil
}

func (r *lifecycleRuntime) stopDatabase(context.Context) error {
	if err := r.database.Close(); err != nil {
		return fmt.Errorf("close database: %w", err)
	}
	return nil
}

// startNative starts the optional log queue and sink before the engine, and
// records how far it got so a failure can unwind only the pieces that exist.
func (r *lifecycleRuntime) startNative(context.Context) error {
	state := r.nativeState
	if r.nativeLog != nil {
		if err := r.nativeLog.Start(); err != nil {
			return fmt.Errorf("start native log queue: %w", err)
		}
		state.queueStarted = true
		logEngine, ok := r.native.(nativeLogEngineLifecycle)
		if !ok {
			return errors.New("native engine does not support log callback lifecycle")
		}
		if err := logEngine.SetNativeLogSink(r.nativeLog); err != nil {
			return fmt.Errorf("register native log callback: %w", err)
		}
		state.sinkRegistered = true
	}
	if err := r.native.Start(); err != nil {
		return fmt.Errorf("start native engine: %w", err)
	}
	state.engineStarted = true
	return nil
}

// stopNative unwinds engine → sink → queue. A failure at any step aborts the
// rest, because unregistering the log callback while the engine is alive would
// let it call into a stopped queue.
func (r *lifecycleRuntime) stopNative(ctx context.Context) error {
	state := r.nativeState
	if state.engineStarted {
		if native, ok := r.native.(nativeLogEngineLifecycle); ok {
			if err := native.Stop(); err != nil {
				return fmt.Errorf("stop native engine: %w", err)
			}
		}
		if err := r.native.Close(); err != nil {
			return fmt.Errorf("close native engine: %w", err)
		}
		state.engineStarted = false
	}

	if state.sinkRegistered {
		native, ok := r.native.(nativeLogEngineLifecycle)
		if !ok {
			return errors.New("native engine lost native log callback lifecycle")
		}
		if err := native.CloseNativeLogSink(); err != nil {
			return fmt.Errorf("unregister native log callback: %w", err)
		}
		state.sinkRegistered = false
	}

	if state.queueStarted {
		pending, err := r.nativeLog.Stop(ctx)
		if err != nil {
			return fmt.Errorf("stop native log queue with %d pending records: %w", pending, err)
		}
		if pending != 0 {
			return fmt.Errorf("stop native log queue left %d pending records", pending)
		}
		state.queueStarted = false
	}
	return nil
}

func (r *lifecycleRuntime) startHTTP() error {
	tlsConfig, err := BuildTLSConfig(r.config)
	if err != nil {
		return fmt.Errorf("configure TLS listener: %w", err)
	}

	listener, err := r.listen("tcp", r.server.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", r.server.Addr, err)
	}
	if tlsConfig != nil {
		listener = tls.NewListener(listener, tlsConfig)
	}
	r.listener = listener
	r.serveDone = make(chan error, 1)
	go func() {
		serveErr := r.server.Serve(listener)
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			r.logger.Error("HTTP server stopped unexpectedly", zap.Error(serveErr))
		}
		r.serveDone <- serveErr
		close(r.serveDone)
	}()

	if r.config.ConfigPath != "" {
		r.levelReload = newLogLevelReloader(r.config.ConfigPath, r.config, r.logLevel, r.logger)
		r.levelReload.Start()
	}
	if tlsConfig != nil {
		r.logger.Info(
			"HTTPS (TLS) server started",
			zap.String("address", listener.Addr().String()),
			zap.String("tls_mode", r.config.TLSMode),
		)
	} else {
		r.logger.Info("HTTP server started", zap.String("address", listener.Addr().String()))
	}
	return nil
}

func (r *lifecycleRuntime) stopHTTP(ctx context.Context) error {
	var stopErrors []error
	if r.levelReload != nil {
		r.levelReload.Stop()
		r.levelReload = nil
	}

	if err := r.shutdown(ctx); err != nil {
		stopErrors = append(stopErrors, fmt.Errorf("shut down HTTP server: %w", err))
		if closeErr := r.server.Close(); closeErr != nil {
			stopErrors = append(stopErrors, fmt.Errorf("force close HTTP server: %w", closeErr))
		}
	}
	select {
	case serveErr := <-r.serveDone:
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			stopErrors = append(stopErrors, fmt.Errorf("HTTP server: %w", serveErr))
		}
	case <-ctx.Done():
		if closeErr := r.server.Close(); closeErr != nil {
			stopErrors = append(stopErrors, fmt.Errorf("force close HTTP server: %w", closeErr))
		}
	}
	r.listener = nil
	return errors.Join(stopErrors...)
}
