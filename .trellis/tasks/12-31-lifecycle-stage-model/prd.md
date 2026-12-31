# PRD: 子任务 2 — 生命周期 stage 模型

## Goal

把 `lifecycleRuntime` 的 19 个 `xxxReady` 布尔与 18 个 `close*` 方法收敛为显式 stage 列表：
每个 stage 拥有名字、`start`、`stop`、`required/degradable` 属性与唯一状态位。
启停顺序、降级、回滚与现有测试语义保持不变。

## Requirements

### S1. 单一 stage 注册表

- 定义 `stage` 值：`name`、`required`、`start func(context.Context) error`、`stop func(context.Context) error`、
  `started bool`；fileStore / apiToken 这类「构造后只需释放」的约定用**无 start 的 stage**表达，
  到达该位置时自动置 `started`，从而保持「启动没有走到这一步就不 Stop」的现状。
- 启动顺序是一个显式的 stage 列表；停机顺序是一个显式的 name 列表（**不是**启动逆序）。
- 每个 stage 自己保存 `started`，删除 `xxxReady` 字段。

### S2. 策略成为数据

- `required` stage 失败：返回错误并触发 rollback（现有 `failStart` 语义）。
  `database` 与 `native` 标记 `stopOnStartError`：database 失败仍 `Close`；
  native 失败时只回退已启动的 log sink/queue，engine 由内部子状态守卫。
- `degradable` stage 失败：`degradedStart(name, err)`，仍置 `started = true`（语义：Stop 必须运行）。
- 其余 `required` stage（audit/camera/http 等）成功后才置 `started = true`，
  现有失败路径不调用自身 Stop，不能因为 stage 化而新增一次 Stop。
- 不允许在 `Start` 主体里散落 `if r.xxx != nil { if err := ...; err != nil { r.degradedStart(...) } }`。

### S3. 语义保持

- 停机顺序保持（子任务 1 修正后的真实顺序）：http → taskWorker → gb28181 → camera → asyncJobs → algorithm →
  person → spatial → alertPush → record → snapshot → recording → storage → fileStore → systemInfo → systemTime →
  network → audit → apiToken → native → database。
- HTTP 优雅排空仍是 `lifecycleStopOrder` 的第一步；logger sync/close 仍在最后。
- 日志 sink prepare、native log 注册/注销、camera InitCipher、storage remote sync、record context、
  HTTP listener/TLS 等特例保持现有行为；允许用单个 stage 的闭包承载多步。
- `startAttempted` 与重复 Start 拒绝保留。

### S4. 测试

- 现有 17 个顺序/降级/回滚断言语义不变；允许改测试构造以适配 stage（不得改断言）。
- 新增表驱动测试：required stage 失败会中止并回滚；degradable stage 失败会记录且仍执行 stop。
- 新增测试：`stopOrder` 覆盖所有带 stop 的 stage，且没有重复/遗漏。

### S5. 规模

- `runtime.go` ≤650 行；`close*` 方法数量 ≤2（仅保留确有组合语义的，如 native/HTTP）。
- 不新增包；不改领域接口签名（除非测试构造需要）。

## Acceptance Criteria

- [ ] `python3 native/scripts/build.py go test -race ./internal/app` 通过。
- [ ] 顺序测试全绿：`TestAIShutdownOrderPrecedesNativeClose`、`TestStartupRollbackSharesShutdownOrder`、
      `TestAsyncJobWorkerBracketsPerson`、`TestDegradedSubsystemStartIsRecordedAndStillStopped`、
      `TestGB28181StopsBeforeCamera`、`TestAlertPushLifecycleOrder` 等。
- [ ] `runtime.go` ≤650 行；`grep -rn "Ready bool" internal/app/runtime.go` 无结果。
- [ ] `make check` 通过。
- [ ] 无行为变化（除子任务 1 已允许的 schedule worker 时序）。

## Out of Scope

- 跨域 Attach API（子任务 3）。
- 修改降级策略本身、超时预算、领域启停实现。
- 引入通用生命周期框架或新包。

## Dependencies

- 依赖子任务 1（显式装配）完成；须在子任务 3 之前执行以减少同文件冲突。
