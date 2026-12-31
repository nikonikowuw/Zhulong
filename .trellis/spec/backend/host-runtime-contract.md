# 宿主启动、显式装配与运行合同

> 构建、配置、启停顺序、降级语义、四路路由切片与验证边界。**代码权威源**：
>
> - `internal/app/{app,compose,config,router,runtime,adapters}.go`、`internal/app/wiring_*.go`、`internal/app/{compose_test,runtime_test,upload_router_test}.go`
> - `internal/database/`、`internal/engine/`、`native/include/Zhulong/engine.h`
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

- **不引入 Fx/Wire**：`New(config) (*App, error)` 用一条依赖排序的直线调用构造全部领域；provider 纯函数与 `*Out`/`*Params` 结构保留。长期目标是把副作用收敛到构造后的 Attach 与 Start（现状见下条）。
- **装配目标是 Construct → Attach → Start 三段**：当前 `New` 负责 Construct，跨域 `Set*` 仍随 provider 执行；**Attach 收敛是后续子任务**。业务构造函数必须保持纯粹（不开文件/不起 goroutine/不绑 socket）。
- **装配顺序以真实依赖拓扑为准**，不得照抄历史模块顺序。三条必查边：
  - `asyncjob` 先于 `storage`（否则 storage 的迁移 handler 静默丢失）；
  - `task.Store` 先于 `algorithm`（supervisor 读取任务配置）；
  - `record` 先于 `person`（person 的 record store 是必填项）。
- **数据库接口**：领域 store 依赖 `database.DBProvider`（非裸闭包或 `*gorm.DB`）。
- **长驻协程上下文**：必须基于应用根 Context，**严禁使用启动 ctx**（启动后即取消）。任务调度 worker 由 `lifecycleRuntime` 在 database/algorithm 就绪后启动、在 camera/algorithm 之前停止（其 clip-policy 监听会刷新 StreamHub）。
- **路由切片**（`RouteRegistrar`）：`public` / `protected`（1 MiB `MaxBodyLimit`）/ `upload`（独立放宽限额，**勿**混入 protected）/ `openapi`（Bearer 鉴权，根 11 MiB、JSON 子组 1 MiB）。装配根固定四组顺序并记录 4/15/3/1 的组长度（`App.routes`），由 `TestNewRegistersAllRouteGroups` 守护。同一 Handler 可同时注册多组。

---

## 3. 启停顺序与回滚硬约束

`lifecycleRuntime.Start` 与 `Stop` 的**唯一真源**是 `internal/app/runtime.go` 的 `stopSequence()`，且由 `TestStartupRollbackSharesShutdownOrder` 与 `TestAIShutdownOrderPrecedesNativeClose` 守护。

- **关键阻断项**（失败回滚，不启 HTTP）：日志配置校验、数据库打开/迁移、`Audit`、Native 日志回调/Engine、`Camera`、HTTP listener。
- **降级启动两件事缺一不可**：可选域（Network/SystemTime/Storage/Person/Record/Algorithm/GB28181/AlertPush/Spatial 等）`Start` 失败时，① 调 `degradedStart(name, err)` 汇总告警（唯一对外信号），② **仍置位 `xxxReady`**（语义是「`Stop` 必须运行」以释放半启动资源）。已启用但未真实运行的可选域必须在自身运行态报 `error` + 稳定码，禁误报 `running`。
- **必须保持的相对停机顺序**：
  - `gb28181` → `camera`（先关信令并释租约）
  - `camera` → `algorithm` → `native`（先停 AI 消费者让 runner 经 `broker_disconnected` 优雅退出，再销毁 broker 宿主，防 UAF）
  - `asyncJobs` → `person` / `native`
  - `task` schedule worker 最先停止（在 `gb28181`/`camera`/`algorithm` 之前；其 clip-policy 监听会刷新 StreamHub），启动则在 `algorithm` 就绪之后
  - `alertPush` → `record` → `snapshot` → `storage` / `fileStore`
  - HTTP 优雅排空 → `stopSequence()` → `logger.Sync()`
- `App.Run` 的启动/停止预算显式设为 `60s`（覆盖迁移、冷启动与 worker 排空）；启动失败与停机失败返回 error，由 `main` 以退出码 1 结束。
- 装配校验：`TestNewRegistersAllRouteGroups`（构造 + 四组路由基线）、`TestScheduleWorkerRunsAfterDatabaseAndStopsBeforeAlgorithm` 与 `make smoke`（健康检查/SPA/404/SIGTERM）。
