# Research: 当前装配清单与真实拓扑

> 基线：`dev` @ `6f416bd`。本文件是子任务 1/2/3 的事实来源；改代码前如发现不符，先更新本文件。

## 1. Fx 表面

仅 `internal/app/{app,router,runtime,logger}.go` 与 3 个测试引用 `go.uber.org/fx`。

| 能力 | 次数 | 备注 |
| :--- | ---: | :--- |
| `fx.Provide` | 29 | 26 个模块级 provider |
| `fx.Module` | 26 | 仅命名空间，无 `Private` |
| `fx.Out` | 23 | provider 多返回值 |
| `fx.In` | 14 | params 结构体 |
| `fx.Supply` | 5 | `Config`、测试 |
| `fx.Options` | 3 | `Module` 组合 |
| `fx.Invoke` | 2 | `registerLifecycle` + 测试 |
| 路由值组 | 4 | public/protected/upload/openapi |
| 生命周期 hook | 2 | task schedule worker、runtime |
| `optional:"true"` | 51 | app 22 / router 10 / runtime 19 |
| 未使用 | — | `Decorate`/`Replace`/`Annotate`/`As`/`Private`/dot graph |

## 2. 真实构造拓扑（不是 Module 声明顺序）

下列顺序由依赖推导；标注 ⚠ 的是与 `app.go:1290-1320` 声明顺序不同、naive 直译会踩的边。

1. `provideLogger` → Logger / AtomicLevel / loggerOutput / logPressure
2. `provideDatabase` → `*database.Store` / `database.DBProvider`
3. `provideEngine` → `*engine.Engine`（失败即启动失败）
4. `provideNativeLogQueue` → `*nativelog.Queue`
5. `provideAudit` → Store / Service / Handler / lifecycle / protected routes
6. `provideAuth` → stores / service / handler / public routes
7. `provideAsyncJob` → Service / lifecycle / protected routes
8. `provideCamera` → Store / Service / StreamHub / Handler / lifecycle / Cipher / Manager / protected routes
9. `provideGB28181` → Store / Runtime / Service / Handler / lifecycle / protected routes
10. `provideNetwork` → Provider / Watchdog / Service / Handler / lifecycle / protected+public routes
11. `provideSystemTime` → Driver / Repository / Service / Handler / lifecycle / protected routes
12. `provideSystemInfo` → Service / Identity / Handler / lifecycle / protected routes
13. ⚠ `provideStorage` → Repository / Inspector / Gate / Cleaner / Service / Handler / lifecycle / FileStore / FileStoreLifecycle / protected routes
    - 依赖 `CamCipher`、`CamManager`（optional，但 camera 已提供）与 `AsyncJobs`（optional，但 asyncjob 已提供）。
    - 若照 Module 顺序把 storage 写在 asyncjob 前并传 nil，编译通过、job handler 静默丢失。
14. `provideMediaFile` → Service / Handler / protected routes（依赖 storage + filestore）
15. `provideTaskStore` → `*task.Store`（必须先于 algorithm）
16. `provideAlgorithm` → Store / Verifier / Supervisor / Service / Handler / lifecycle / GalleryBroadcaster / protected+upload routes
    - 依赖 `TaskStore`（必填），所以 task store 必须先行；早于 `provideTaskComponents`。
17. `provideTaskComponents` → Service / Handler / ConfigCache / ClipPolicyCache / protected routes
    - 依赖 `AlgoService`；同时给 StreamHub 挂载 region/clip/crop provider。
    - 当前额外 append 一个 `fx.Hook` 启动 `ScheduleWorker`（子任务 1 移入 runtime）。
18. `provideRecording` → Service / lifecycle（依赖 storage、filestore、engine、StreamHub、optional mediafile）
19. ⚠ `provideRecord` → Store / Service / Handler / Snapshots / snapshot+record lifecycle / protected routes
    - 依赖 `Recording`（optional）、`ClipPolicy`（optional）、mediafile、storage、filestore。
    - 必须在 recording 与 task 之后、person 之前。
20. ⚠ `providePerson` → Store / Service / Handler / lifecycle / protected+upload routes
    - 依赖 `RecordStore *record.Store`（必填），所以 record 必须先于 person；Module 列表里 person 在 record 之前。
21. `provideSpatial` → lifecycle / protected+upload routes（依赖 filestore）
22. `provideAPIToken` → Store / Service / lifecycle / Handler / protected routes
23. `provideStatusSnapshotAdapter` → `*statusSnapshotAdapter`（依赖 identity/hardware/storage/camera/supervisor/algorithm store/task store/engine/log sink/config）
24. `provideOpenAPI` → Handler / openapi routes（依赖 person + status snapshot）
25. `provideAlertPush` → Store / Service / Dispatcher / Handler / SignedMedia / lifecycle / protected+public routes
    - 依赖 record、mediafile、storage、camera、algorithm、systeminfo、status snapshot、camera manager。
26. `provideClientLog` → Handler / limiter / public routes（无强依赖，可提前）
27. `webui.FileSystem` + `newRouter(RouterParams)`（依赖全部路由组、DB、engine、auth、audit、apitoken、logSink、assets、config）
28. `newHTTPServer(config, router)`（地址校验可失败）
29. `newLifecycleRuntime(runtimeParams)`（依赖全部 lifecycle 接口、server、logger/level/pressure/logSink、config cache、clip policy）

## 3. 路由值组清单

| 组 | 注册者（按当前提供顺序） |
| :--- | :--- |
| `public_routes` | auth、network、clientlog、alertpush（SignedMedia） |
| `protected_routes` | audit、camera、gb28181、network、systemtime、systeminfo、storage、mediafile、algorithm、task、person、record、spatial、apitoken、alertpush |
| `upload_routes` | algorithm、person、spatial |
| `openapi_routes` | openapi |

组内顺序当前不影响路径（无重复路由，Gin 重复注册会 panic），但手写装配应保持确定性并与上述顺序一致。

## 4. 装配期跨域副作用（32 + 7）

| 位置 | 调用 | 性质 |
| :--- | :--- | :--- |
| `app.go:217` | `scheduler.SetPacketActivitySource(streamHub)` | 接线（同域） |
| `app.go:450-466` | storage 的 7 个 `Set*`（remote store/prune/clip/migration/asyncjobs/config listener） | 接线 + 策略 |
| `app.go:580,583` | supervisor 的 broker/task config | 接线 |
| `app.go:633,636,639,651` | StreamHub + clip policy cache | 接线 |
| `app.go:653` | task saved listener | 接线 |
| `app.go:757` | supervisor gallery sync | 接线 |
| `app.go:864-868` | recording 4 个 Set | 接线 |
| `app.go:914-915` | record pruner 2 个 Set | 接线 |
| `app.go:916-956` | storage `SetAfterPrune` | **策略**（record+storage 保留期） |
| `app.go:960-993` | storage evidence guard / emergency helper / after emergency prune | **策略**（record+storage） |
| `app.go:1004-1006` | snapshot store 3 个 Set | 接线（同域） |
| `app.go:1009-1013` | record clip trigger/policy、`StreamHub.SetAIConsumer` | 接线（环） |
| `app.go:1238` | `RecordService.SetAlarmListener` | 接线 |
| `Add*` | camera manager 3 个 encrypted probe；systeminfo change listener | 接线 |

## 5. 生命周期现状

- `runtimeParams` 29 个字段，19 个 optional lifecycle 接口 + 2 个 reloader + server/logger/config/log 字段。
- `lifecycleRuntime` 19 个 `xxxReady` 布尔、18 个 `close*` 方法（record+snapshot 合并）、1 个 `stopSequence`。
- 停机顺序：gb28181 → camera → asyncJobs → algorithm → person → spatial → alertPush → record+snapshot → recording → storage → fileStore → systemInfo → systemTime → network → audit → apiToken → native → database。
- 启动关键阻断：日志 sink prepare、DB 迁移、audit、native log queue+engine、camera InitCipher/Start、HTTP listener。
- 降级域：network/systemTime/systemInfo/storage/person/asyncJobs/spatial/recording/record/algorithm/gb28181/alertPush；降级后仍置位 ready。
- 测试：`runtime_test.go` 直接 `&lifecycleRuntime{...}` 构造 17 次；`filestore_wiring_test.go` 也直接构造。

## 6. 迁移陷阱清单

1. `storage` 必须在 `asyncJob` 之后；`person` 必须在 `record` 之后；`algorithm` 必须在 `task.Store` 之后。
2. `person` 的 `RecordStore` 是必填项，照 Module 顺序会编译失败（好事）；`storage.AsyncJobs` 是 optional，照 Module 顺序会静默丢注册（坏事）。
3. `provideStorage` 内部先 `comp.Service.SetRemoteStore`，再 `SetAfterPrune` 等；顺序保持。
4. `provideRecord` 在 `SetAIConsumer` 前完成 snapshot store 与 storage 回调；保持。
5. `provideAlertPush` 依赖 `RecordService` 已构造，并调用 `SetAlarmListener`；保持。
6. `task` 的 `ScheduleWorker` 当前是 Fx hook，移入 runtime 后放在 algorithm.Start 之后；stop 时置顶（先于 camera/StreamHub 与 algorithm），因为它的 clip-policy 监听会刷新 StreamHub。
7. `RouterParams` / `runtimeParams` 的 optional 字段在测试中被直接构造；去 Fx 只删 tag，不强制改 nil 分支。
8. `fx.Run` 负责 SIGINT/SIGTERM、60s 超时与启动失败 `exit 1`；手写 `main` 必须补齐。
