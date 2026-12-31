# Go 结构化日志、脱敏与审计规范

> 运行日志（Uber Zap / `resilientSink` / `logsafe` / `nativelog` / `clientlog`）与安全审计日志（`audit_logs`）契约。**代码权威源**：
>
> - `internal/platform/logsink/`（`Open`、`WrapIfFile`、`Pressure`、`boundedFileSink`、`resilientSink`、压缩队列）
> - `internal/app/`（`NewLogger`、`level_reload.go` SIGHUP reloader）、`internal/platform/logctx/`
> - `internal/platform/logsafe/`（`core_bench_test.go`）、`internal/engine/nativelog/`、`internal/modules/clientlog/`
> - `internal/modules/audit/`、`internal/modules/audit/http/`、`web/src/lib/logger.ts`
> - `native/tests/native_log_test.cpp`

---

## 1. 运行日志与 Zap 初始化

- **禁用 `zap.NewProductionConfig()`**：zap v1.28 默认开启 `100:100` 采样会静默丢日志；必须显式组装 core，默认关闭采样（仅正数 `initial`/`thereafter` 时启用）。`logging.development` 已移除（显式设 `format = "console"`）。
- **采样包裹顺序**：必须是 `logger → sampler → SanitizingCore → encoder`；反序会让 `SanitizingCore.Check` 短路导致采样**静默失效**（实测 1000 条写出 1000 而非 10）。
- **强制依赖**：装配根把 `*zap.Logger` 作为必需参数传给每个 provider（测试静音显式传 `zap.NewNop()`）；日志子名用 `<domain>.<layer>`；请求级 `requestId` 勿跨到长生命周期流事件（流用 `streamId`）。
- **SIGHUP 热重载**：仅重载 `logging.level`；其余字段（`format`/`output`/`rotation`/`sampling`）变更只打 Warn 提示需重启（防半生效）；容忍未知键以免阻塞运维降级排障。
- **有界轮转**：文件输出必启内置轮转与正数 `max_total_size_mb`（含活动文件、归档与单个压缩 worker 临时预留）；预算冲突拒绝当前写入且不突破上限。`Sync()` 不承诺掉电零丢失。

### `resilientSink` 阻塞与降级边界

- **永不阻塞业务**：`Write` 非阻塞投递 1024 条有界队列（满/竞争丢弃计数但对 zap 返成功）；stderr 不加队列（它是兜底落点）。
- **Prepare 失败分类**：配置错误中止启动；目的地不可用（只读/未挂载/无空间）降级投 stderr，`/health` 报 `components.logging=degraded`（HTTP 仍 200 `ready`，因为录像优先于写日志）。
- **熔断与屏障**：瞬时预留拒绝不降级；持久失败才熔断到 stderr。`Sync()` 先排空再 fsync；`Close()` 等 `5s`（`logDrainTimeout`）超时放弃（防卡死 `write(2)` 锁死停机）；`Health()` 只读原子状态，**禁触文件互斥量**。停机不因已上报日志降级而返错。
- **存储紧急停写降量**：经 `EmergencyGate.RegisterObserver` 边沿通知，`logsink.Pressure`（包装 `LevelEnabler` 而非改 `AtomicLevel`）将生效地板抬至 `warn`，只升不降、恢复撤销。

---

## 2. 脱敏与原生/前端日志接入

- **源头优先 + `SanitizingCore` 兜底**：敏感值不在调用点进自由文本；`internal/platform/logsafe` 仅依赖标准库，始终启用、无生产关闭开关。`logsafe.IP` 须保持幂等（会被 `SanitizingCore` 二次应用）；`Safe()` **不是**密钥检测器；`ObjectMarshaler`/`ArrayMarshaler` 直接省略不调用。基准开销见 `internal/platform/logsafe/core_bench_test.go`。
- **Native 日志桥（`internal/engine/nativelog`）**：`Zhulong_set_log_callback` 只传 `cgo.Handle` 整数，同步回调校验后 `C.GoStringN` 深拷贝入有界队列，禁留 C 指针。停机序：停并 join native → destroy engine → 注销 callback → Delete handle → drain 队列 → `logger.Sync()`。
  - **⚠️ C++ `ZhulongLog` 环形队列禁 `try_lock`**：与 writer 的 `wait_for` 唤醒争抢会导致 ~2.7% 启动期静默丢首条 `Error`（须阻塞加锁拷定长 `Record`，`native_log_test.cpp` 400 轮回归守护）。
  - `ZhulongAlgoRuntime` 不链接 `ZhulongLog`；FFmpeg 日志保持静默。
- **公开端点 `POST /api/v1/client-logs` 与前端 `web/src/lib/logger.ts`**：因会话过期时前端错误最多而有意无鉴权。强约束：封闭 `msg` 事件 ID 正则与白名单标量字段、64 KiB 上限、单 IP 60/min + **LRU 淘汰**（满表淘汰最旧而非拒新键防 DoS）、关掉服务端 stacktrace（防泄构建绝对路径）；前端 `fetch(credentials:"omit")`，失败即丢弃计数**禁立即重试**，禁传 `Error.message`/堆栈/query/body。

---

## 3. AccessLog 与 `WriteError` 归属

- 意外 HTTP 5xx 的**唯一 `Error`** 归 `httputil.WriteError`（删 service 层重复 `logger.Error`）；预期 4xx 即使有 cause 也不升 `Error`；`Recovery` 不重复打第二条 Error。
- AccessLog 固定 `Info`（记 route template，禁原始 URL/query/body）；SSE/WS 记 `stream.started`/`stream.closed`（成功用 `session_ms`，失败握手用 `established=false` + `latency_ms`）。

---

## 4. 操作与安全审计日志 (`audit_logs`)

- **与运行日志分离**：存 SQLite，非阻塞入队，默认容量 5,000 条滚动裁剪（**豁免 `audit.clear` 自审计**；`ClearWithAudit` 走同步事务）；停机在 HTTP 排空后、DB 关闭前 `audit.Stop(ctx)` 落盘。
- **动作命名与脱敏**：常量 `<domain>.<resource>.<verb>`（禁用 URL 路径前缀与裸动词）；成功/失败成对留痕；`error_msg` 仅取 `httputil.SafeErrorFromContext` 脱敏摘要；URL 经 `SanitizeURL` 脱敏。
- **归因字段**：`audit.FromContext(c.Request.Context())` 读 Actor（**严禁用恒空的 `c.GetString("username")` 回退 `"admin"`**）；未认证记 `anonymous`，仅 `RecordSystem` 记 `system` + 空 IP。
- **声明式 Handler Tag**：`internal/modules/audit/http`（`Tag`/`TagMiddleware` 须在绑定前，`TagAction` 用于同路由多动作，`TagError` 用于 2xx 业务失败）；handler panic 经 `Recovery` 的 `PanicObserver` 记 failed。
- **⚠️ 严禁心跳型审计**：5,000 条上限下，900 s 周期记录约 52 天滚穿整表把真实证据挤掉。周期遥测走运行日志；长时失败用边沿检测器仅记「进入失败」与「恢复」各一次；同一 `action` 禁混用 `system` 与人工归因；返回 `(outcome, err)` 且含哨兵错误时须按 `outcome` 分支（防高风险复核误记 `success`）。
