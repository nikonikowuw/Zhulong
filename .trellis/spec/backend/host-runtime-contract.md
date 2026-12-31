# 宿主启动、显式装配与运行合同

> 构建、配置、启停顺序、降级语义、四路路由切片与验证边界。**代码权威源**：
>
> - `internal/app/{app,compose,config,logger,level_reload,tls_config,router,runtime,runtime_stages}.go`、`internal/app/adapters_*.go`、`internal/app/wiring_*.go`、`internal/app/{compose_test,runtime_test,upload_router_test}.go`
> - `internal/platform/{database,logsink,tlscert}/`、`internal/engine/`、`native/include/Zhulong/engine.h`
> - 全栈门禁与构建命令：[quality-and-gates.md](../quality-and-gates.md)

---

## 1. 启动配置与运行边界

- `config.toml`（viper 严格模式，未知键中止启动）：`http.address`（默认 `127.0.0.1:8000`，修改须同步 `internal/app/config.go` 与 `web/vite.config.ts`）、`http.tls_mode`（`off`/`auto`/`manual`）、`data.directory`、`logging` 段。
- **紧急救援 CLI**：`Zhulong --reset-network` 不起 Web，直接将 `eth0` 重置 `192.168.1.168/24`、其余网卡恢复 DHCP 后退出 0。
- **自愈自检**：`Start` 中检查未确认 `network_transaction.json` 自动回滚网络；内核时钟早于 `2026-01-01` 且 RTC 有效时自动同步时钟并启 SNTP。
- **健康检查**：`GET /api/v1/health` 仅代表数据库迁移 **与** Native 引擎均就绪（与摄像头无关）；未就绪返 `503 SERVICE_UNAVAILABLE`；日志目的地降级时 `components.logging="degraded"` 但 HTTP 仍 200 `ready`。
- `/api/*` 与 `/swagger/*` 未命中一律返 `404 ROUTE_NOT_FOUND` JSON，禁回退 SPA HTML。
- SQLite 存于 `<data-dir>/zhulong.db`（WAL、`busy_timeout=5000`、`foreign_keys=on`），详见 [database-guidelines.md](./database-guidelines.md)。

---

## 2. 显式装配原则与四路路由切片

- **不引入 Fx/Wire**：`New(config) (*App, error)` 用一条依赖排序的直线调用构造全部领域；provider 纯函数与 `*Out`/`*Params` 结构保留。副作用收敛到构造后的 Attach 与 Start。
- **装配目标是 Construct → Attach → Start 三段**：`New` 只负责 Construct；跨域协作者在构造后由 provider（或 `New` 自身）调一次 `AttachX(...) error`，随后才进入 Start。业务构造函数必须保持纯粹（不开文件/不起 goroutine/不绑 socket）。
- **Attach 合同**：每个 Attach 只允许在装配期调用一次；nil 依赖返回包内 `ErrNilDependency`、重复调用返回 `ErrAlreadyAttached`，`New` 必须逐条检查并带装配上下文包装返回。Attach 之后不得并发调用，也不得用于运行期换依赖；真正的运行期可变配置才保留 `Set*`。
- **Attach 与 Options 的取舍**：固定协作者直接进构造函数 `*Options`；跨域、环依赖或事件订阅用 Attach（A 先于 B 构造但需要 B 的协作者）。同域内部 setter 可保留；跨域可变 setter 应为 0，`internal/app` 中仅剩同域/runtime 的 `Set*`。
- **Retention 桥**：storage 保留清理后的 record 对账由 `record.NewStorageRetentionBridge` 提供，装配根只把方法值传给 `storage.AttachRetentionHooks`；record 不 import storage。
- **跨表只读依赖经 `Attach*` 窄接口注入**：`internal/app/adapters_record.go` 将所有者 Store 适配到消费者窄接口（`record.Service` 注入 `AlgorithmSnapshotReader` 与 `GalleryFaceReader`；`spatial.Service` 注入 `CameraExistenceChecker` 与 `TrajectoryReader`），使消费者不再直查他人表，同时保持 `spatial` 零 CGO 依赖。
- **通用基础设施下沉 `internal/platform/`**：日志轮转/异步压缩/非阻塞 `resilientSink`/`Pressure` 位于 `internal/platform/logsink/`，自签名证书生成位于 `internal/platform/tlscert/`；`internal/app/` 仅保留配置相关的 `tls_config.go`、`logger.go` 与 SIGHUP `level_reload.go`。
- **装配顺序以真实依赖拓扑为准**，不得照抄历史模块顺序。三条必查边：
  - `asyncjob` 先于 `storage`（否则 storage 的迁移 handler 静默丢失）；
  - `task.Store` 先于 `algorithm`（supervisor 读取任务配置）；
  - `record` 先于 `person`（person 的 record store 是必填项）。
- **数据库接口**：领域 store 依赖 `database.SQLProvider`（非裸闭包或 `*sql.DB` 构造，GORM 已移除）。
- **长驻协程上下文**：必须基于应用根 Context，**严禁使用启动 ctx**（启动后即取消）。任务调度 worker 由 `lifecycleRuntime` 在 database/algorithm 就绪后启动、在 camera/algorithm 之前停止（其 clip-policy 监听会刷新 StreamHub）。
- **路由切片**（`RouteRegistrar`）：`public` / `protected`（1 MiB `MaxBodyLimit`）/ `upload`（独立放宽限额，**勿**混入 protected）/ `openapi`（Bearer 鉴权，根 11 MiB、JSON 子组 1 MiB）。装配根固定四组顺序并记录 4/16/3/1 的组长度（`App.routes`），由 `TestNewRegistersAllRouteGroups` 与 AST 校验 `TestWiringRouteRegistrarsAllMounted` 守护。同一 Handler 可同时注册多组。

---

## 3. 启停顺序与回滚硬约束

`lifecycleRuntime` 的**唯一真源**是 `internal/app/runtime_stages.go` 的 `buildStages()` 与 `lifecycleStopOrder`，由 `TestStopOrderCoversEveryStoppableStage`、`TestStartupRollbackSharesShutdownOrder`、`TestStartStagePolicy` 与 `TestAIShutdownOrderPrecedesNativeClose` 守护。每条 stage 只保存一个 `started`（语义「`Stop` 必须运行」）；`required` / `stopOnStartError` 决定失败策略。

- **启动列表即顺序**：`logging → database → region_config_cache → clip_policy_cache → audit → network → system_time → system_info → file_store → storage → person → async_jobs → spatial → recording → snapshot → record → api_token → native → camera_cipher → storage_remote → camera → gb28181 → alertpush → algorithm → task_worker → http`。条件 stage 与旧 `if r.xxx != nil` 一一对应。
- **关键阻断项**（`required` 失败即回滚，不启 HTTP）：日志配置校验、数据库打开/迁移、`Audit`、Native 日志回调/Engine、`Camera`、HTTP listener。`database` 与 `native` 标记 `stopOnStartError`（数据库失败仍 `Close`；native 只回退已启动的日志 sink/queue，engine 由其子状态守卫），其余 required 失败不调用自身 `Stop`。
- **降级启动（`required=false`）**：`Start` 失败时 ① `degradedStart(name, err)` 汇总告警（唯一对外信号），② **仍置 `started`**，`Stop` 必须运行以释放半启动资源。已启用但未真实运行的可选域必须在自身运行态报 `error` + 稳定码，禁误报 `running`。
- **必须保持的相对停机顺序**（`lifecycleStopOrder`，非启动逆序）：
  - `http` 最先：level reloader 停止 → 优雅排空 → 必要时 force close
  - `task_worker` 最先于业务域（在 `gb28181`/`camera`/`algorithm` 之前；其 clip-policy 监听会刷新 StreamHub），启动则在 `algorithm` 就绪之后
  - `gb28181` → `camera`（先关信令并释租约）
  - `camera` → `async_jobs` → `algorithm` → `person` / `native`（先停 AI 消费者让 runner 经 `broker_disconnected` 优雅退出，再销毁 broker 宿主，防 UAF）
  - `alertPush` → `record` → `snapshot` → `recording` → `storage` / `fileStore`
  - native 单条 stage 内部按 engine → sink → queue 执行，任一失败短路；native 仍活跃则保留 logger
  - `lifecycleStopOrder` → `logger.Sync()`
- `App.Run` 的启动/停止预算显式设为 `60s`（覆盖迁移、冷启动与 worker 排空）；启动失败与停机失败返回 error，由 `main` 以退出码 1 结束。
- 装配校验：`TestNewRegistersAllRouteGroups`（构造 + 四组路由基线）、`TestScheduleWorkerRunsAfterDatabaseAndStopsBeforeAlgorithm` 与 `make smoke`（健康检查/SPA/404/SIGTERM）。
