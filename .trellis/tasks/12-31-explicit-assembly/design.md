# Design: 子任务 1 — 显式装配

## 1. 文件布局

| 文件 | 职责 |
| :--- | :--- |
| `internal/app/app.go` | `New` 装配主流程与路由切片（按真实拓扑直线调用） |
| `internal/app/compose.go` | `App`、`Run`、`routeCounts`、60s 预算 |
| `internal/app/wiring_platform.go` | logger/database/engine/native-log/audit/auth/network/systemtime/systeminfo/apitoken/clientlog 的 provider |
| `internal/app/wiring_media.go` | camera/gb28181/storage/mediafile/recording/record 的 provider |
| `internal/app/wiring_ai.go` | algorithm/task/person/spatial/status-snapshot/openapi/alertpush 的 provider |
| `app.go/router.go/runtime.go/logger.go/adapters.go` | 保留，按需去 Fx |

不要求一域一文件；按子系统分组，**最大单文件 <500 行**，`app.go` 只保留装配主流程（<400 行）。
provider 函数体不改（schedule worker 除外）。

## 2. App API

```go
type App struct {
    runtime *lifecycleRuntime
    logger  *zap.Logger
    routes  routeCounts // public/protected/upload/openapi
}

func New(config Config) (*App, error)
func (a *App) Run(ctx context.Context) error
```

`New`：

1. `provideLogger(config)`；失败直接返回（此时无 logger，由 `main` 打印）。
2. 按 `assembly-inventory.md` §2 顺序构造全部领域；任一 provider 返回 error 时，关闭已构建的 log sink
   （`sink.Close()`；`Prepare` 尚未调用，sink 实现须容忍）并返回包装错误。
3. 组装四组路由切片、`newRouter`、`newHTTPServer`。
4. 构造 `lifecycleRuntime`，返回 `App`。

`Run`：

```go
startCtx, cancel := context.WithTimeout(ctx, startupTimeout)
err := a.runtime.Start(startCtx)
cancel()
if err != nil { a.logger.Error("application failed to start", zap.Error(err)); return err }

<-ctx.Done()

stopCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
defer cancel()
return a.runtime.Stop(stopCtx)
```

- Start 用调用方 ctx（信号在启动中到达时中止启动，runtime 自行回滚）。
- Stop 用 `context.Background()` + 60s：信号已取消原 ctx，停机必须独立预算（对齐 Fx 行为）。
- 不在 `App` 上暴露 Start/Stop；测试在包内直接访问 `a.runtime`。

## 3. 装配顺序（伪代码）

```go
logRes, err := provideLogger(config)
db := provideDatabase(config, logRes.Logger)
eng, err := provideEngine(config)
nativeLog, err := provideNativeLogQueue(logRes.Logger)
audit := provideAudit(db.Provider, logRes.Logger)
auth := provideAuth(config, db.Provider, logRes.Logger)
asyncJobs := provideAsyncJob(db.Provider, logRes.Logger)          // 先于 storage
camera := provideCamera(cameraParams{Config, db.Provider, eng.Engine, auth.AuthService, audit.Service, logRes.Logger})
gb := provideGB28181(gb28181Params{db.Provider, camera.Cipher, camera.Manager, camera.Service, logRes.Logger})
network := provideNetwork(config, logRes.Logger)
sysTime := provideSystemTime(db.Provider, audit.Service, logRes.Logger)
sysInfo := provideSystemInfo(db.Provider, logRes.Logger)
storage := provideStorage(storageParams{db.Provider, audit.Service, config, camera.Cipher, camera.Manager, asyncJobs.Service, logRes.Logger})
media := provideMediaFile(mediaFileParams{storage.Service, storage.FileStore, logRes.Logger})
taskStore := provideTaskStore(db.Provider)                        // 先于 algorithm
algorithm := provideAlgorithm(algorithmParams{db.Provider, camera.StreamHub, eng.Engine, config, taskStore, logRes.Logger})
taskComps := provideTaskComponents(taskParams{taskStore, algorithm.Service, camera.StreamHub, logRes.Logger})
recording := provideRecording(recordingParams{db.Provider, camera.StreamHub, eng.Engine, storage.Service, storage.FileStore, media.Service, logRes.Logger})
record := provideRecord(recordParams{db.Provider, camera.StreamHub, storage.Service, storage.FileStore, media.Service, recording.Service, taskComps.ClipPolicyCache, logRes.Logger})
person := providePerson(personParams{db.Provider, config, algorithm.Store, algorithm.GalleryBroadcaster, algorithm.Supervisor, record.Store, asyncJobs.Service, storage.FileStore, logRes.Logger})
spatial := provideSpatial(db.Provider, config, storage.FileStore, logRes.Logger)
apiToken := provideAPIToken(db.Provider, logRes.Logger)
status := provideStatusSnapshotAdapter(statusSnapshotParams{...})
openAPI := provideOpenAPI(openAPIParams{person.Service, status})
alertPush := provideAlertPush(alertPushParams{...})               // 需要 record/storage/media/camera/algorithm/systeminfo/status
clientLog := provideClientLog(logRes.Logger)
assets := webui.FileSystem()
router := newRouter(RouterParams{...})
server, err := newHTTPServer(config, router)
runtime := newLifecycleRuntime(runtimeParams{... TaskWorker: taskComps.ScheduleWorker ...})
```

要点：

- `storage` 在 `asyncJob` 之后、`camera` 之后；`person` 在 `record` 之后；`algorithm` 在 `taskStore` 之后。
- `record` 在 `taskComps`（ClipPolicy）与 `recording` 之后；`alertPush` 在 `record`/`status` 之后。
- `clientLog` 无强依赖，位置可调；保持确定性即可。
- 所有 `Out` 结构去掉 `fx.Out`，`Params` 去掉 `fx.In`；字段与类型不变。
- 不引入「大结构体传递」；局部变量直接传给下一个 provider，编译期保证先定义后使用。

## 4. 路由切片

```go
public := []RouteRegistrar{auth.Routes, network.PublicRoutes, clientLog.Routes, alertPush.SignedMediaRoutes}
protected := []RouteRegistrar{audit.Routes, camera.Routes, gb.Routes, network.ProtectedRoutes,
    sysTime.Routes, sysInfo.Routes, storage.Routes, media.Routes, algorithm.Routes, task.Routes,
    person.Routes, record.Routes, spatial.Routes, apiToken.Routes, alertPush.Routes}
upload := []RouteRegistrar{algorithm.UploadRoutes, person.UploadRoutes, spatial.UploadRoutes}
openapi := []RouteRegistrar{openAPI.Routes}
```

`App.routes` 记录四组长度（4/15/3/1），用于启动日志与测试基线。

## 5. runtime 变更

- `runtimeParams` 去 `fx.In`；新增 `TaskWorker scheduleWorkerLifecycle`。
- 定义窄接口：

```go
type scheduleWorkerLifecycle interface {
    Start()
    Stop()
}
```

- `taskOut` 新增 `ScheduleWorker scheduleWorkerLifecycle`，由 `provideTaskComponents` 返回。
- `taskParams` 删除 `fx.Lifecycle`，删除 `OnStart/OnStop` hook。
- `lifecycleRuntime` 新增 `taskWorker`/`taskWorkerReady`。
- 启动放在 `algorithm.Start` 之后（此时 DB、缓存、算法服务均可用）；失败策略：worker.Start 无 error，
  若未来返回 error 按 degradable 处理。
- `stopSequence()` 将 `closeTaskWorker` 置于首位（在 `gb28181`/`camera`/`algorithm` 之前）：
  其 clip-policy 监听会调用 `StreamHub.RefreshRecorders`，必须在 StreamHub 关闭前静默。
- 新增 stub 测试：database.open → taskWorker.start → algorithm.start；
  taskWorker.stop → camera.stop → algorithm.stop → database.close（用事件日志断言相对顺序）。

## 6. main 变更

```go
application, err := app.New(config)
if err != nil { fmt.Fprintf(os.Stderr, "application initialization failed: %v\n", err); os.Exit(1) }

ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
defer stop()

if err := application.Run(ctx); err != nil {
    fmt.Fprintf(os.Stderr, "application error: %v\n", err)
    os.Exit(1)
}
```

- `--reset-network` 分支保持原样（不经过 `App`）。
- 退出码：构造/启动/停止失败 = 1；正常运行后收到 SIGINT/SIGTERM = 0。
- Fx 的 `StartTimeout/StopTimeout` 常量迁到 `compose.go` 或保留在 `app.go`。

## 7. 测试策略

| 测试 | 断言 |
| :--- | :--- |
| `TestNewRegistersAllRouteGroups` | `New(DefaultConfig with TempDir)` 无 error；路由组长度 4/15/3/1 |
| `TestAssembledWiringKeepsCrossDomainHooks` | GB28181 probe、alarm listener、snapshot store、AI consumer 等关键挂接仍发生（复用现有 wiring 测试或新增钩子计数） |
| `TestScheduleWorkerRunsAfterDatabaseAndStopsBeforeAlgorithm` | 事件顺序 |
| `TestRunStopsOnContextCancel` | 用 stub runtime？`App` 依赖具体 `*lifecycleRuntime`；可直接构造 `&App{runtime: ...stub?}` 不可行。改为在 runtime 层测试 `Run` 的超时/信号语义，或把 `Run` 的等待逻辑抽成可测函数。**决定：`App.Run` 只做 Start/等待/Stop，测试聚焦 runtime；`main` 的信号由 `make smoke` 覆盖。** |
| 既有 `TestRouter*`/`TestUpload*` | 不变，验证 `RouterParams` 去 tag 后行为一致 |
| 既有 `runtime_test.go` 17 处 | 只新增 worker stub 字段，断言不变 |

## 8. 风险与回滚

| 风险 | 缓解 |
| :--- | :--- |
| 拓扑顺序错误 | 按 inventory §2；`TestNewRegistersAllRouteGroups` 与路由测试兜底 |
| optional 依赖传 nil 导致静默缺失 | inventory §6 列出的三类必查边；wiring 测试 |
| schedule worker 时机变化 | 新增顺序测试；只允许这一处行为变化 |
| 信号/退出码偏差 | `make smoke`；手动 SIGTERM 验证 |
| 构造函数在测试里产生真实资源 | 用 `TempDir`；若发现非纯净构造，记录并调整测试，不在本任务修领域 |

回滚：本子任务单个提交；`git revert` 恢复 Fx 装配与 `go.mod`。
