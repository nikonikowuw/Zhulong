# PRD: 子任务 1 — 去除 Fx，改为显式装配

## Goal

移除 `go.uber.org/fx` 及其 `dig` 间接依赖（`multierr` 是 zap 的依赖，保留），`internal/app` 改为一条显式的构造 + 运行入口：
按真实依赖拓扑构造全部领域，四组路由用显式切片，`ScheduleWorker` 纳入 `lifecycleRuntime`。
对外行为零变化，唯一例外是修复 schedule worker 首次 tick 早于 SQLite 的竞态。

## Requirements

### R1. 移除 Fx

- 生产代码不再 import `go.uber.org/fx`；`go.mod` 不再出现 `fx`、`dig`；`multierr` 作为 zap 的间接依赖保留。
- 删除 `fx.Module` 变量、`fx.Out`/`fx.In` embed、`fx.Supply`/`fx.Invoke`、`fx.StartTimeout`/`StopTimeout`。
- 3 个 `fx.ValidateApp` 测试删除或用等价装配测试替代。

### R2. 保留 provider 纯函数

- 保留所有 `provideX` 函数与它们的 `Out`/`Params` 结构体，只把 `fx.Out`/`fx.In` embed 去掉。
- 不改变 provider 内部逻辑（除 schedule worker hook 外）；不改变构造函数纯净性。

### R3. 显式装配入口

- `internal/app` 提供 `New(config Config) (*App, error)`，在一个装配文件中按依赖顺序构造全部领域。
- 路由四个值组改为显式 `[]RouteRegistrar`，顺序确定且与当前提供顺序一致：
  - public：auth、network、clientlog、alertpush(SignedMedia)
  - protected：audit、camera、gb28181、network、systemtime、systeminfo、storage、mediafile、
    algorithm、task、person、record、spatial、apitoken、alertpush
  - upload：algorithm、person、spatial
  - openapi：openapi
- 装配顺序必须按 `research/assembly-inventory.md` §2，不得照抄旧 `Module` 列表（storage/asyncjob、
  record/person、algorithm/task.Store 三处反例）。
- `App` 暴露 `Run(ctx context.Context) error`：60s 内 Start，等待 ctx，60s 内 Stop；返回合并错误。
- 构造失败返回 error；启动失败返回 error；由 `main` 统一 `exit 1`。

### R4. ScheduleWorker 归入 lifecycleRuntime

- `taskOut` 暴露 worker（窄接口 `Start()`/`Stop()`），移除 `taskParams` 里的 `fx.Lifecycle` 与 hook。
- `lifecycleRuntime.Start` 在数据库就绪（且 algorithm 已启动）后启动 worker；
  `stopSequence()` 在 `camera`（StreamHub）与 `algorithm` 之前停止 worker。
- 新增顺序测试：worker.Start 晚于 database.open，worker.Stop 早于 algorithm.stop。

### R5. main 接管信号与退出码

- `main` 使用 `signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)`。
- 保持 `--reset-network` 路径不变。
- 启动失败/停止失败返回非零退出码（对齐 Fx `Run` 的 `exit 1`）；正常信号退出为 0。
- 保留 `startupTimeout`/`shutdownTimeout = 60s` 常量。

### R6. 装配根拆分

- `app.go` 只保留装配主流程；provider 按域拆到 `app_<domain>.go`（或等价命名）。
- `adapters.go` 暂不强制拆，但不得继续增长；最大单文件 <500 行，`app.go` <400 行。
- `router.go`、`runtime.go`、`logger.go` 只做去 Fx 的最小改动。

### R7. 测试

- 删除 `TestFxProviderFailsValidationWhenRequiredLoggerIsMissing`、`TestApplicationModuleDependencyGraph`、
  `TestAppDependencyGraph`。
- 新增装配完整性测试：`New` 成功构造，四组路由注册数量与基线一致，关键 attach（如 GB28181 probe、
  alarm listener）仍发生。
- `runtime_test.go` 的 17 处直接构造与顺序断言保持不变（允许新增 worker stub）。
- 若 `New` 在测试中产生真实资源，改用 `t.TempDir()` 配置或降级为装配函数级测试，不得引入网络/文件副作用。

### R8. 文档

- 更新 `AGENTS.md`、「架构地图」`architecture.md`、`host-runtime-contract.md`、`backend/index.md`
  中的 Fx 描述与装配原则。
- 新增/更新装配顺序说明，链接 `research/assembly-inventory.md` 的事实（或把关键内容并入规格）。

## Acceptance Criteria

- [ ] `grep -rn "go.uber.org/fx" internal cmd --include='*.go'` 无结果。
- [ ] `grep -n "uber" go.mod` 只剩 `zap` 与 `multierr`（后者为 zap 的间接依赖）；`go.sum` 不再需要 fx/dig。
- [ ] `python3 native/scripts/build.py go test -race ./internal/app` 通过。
- [ ] `make go-check` 通过。
- [ ] `make check` 通过。
- [ ] `make smoke` 通过（含 SIGTERM）。
- [ ] 四组路由数量与基线一致；`/api/v1/health` 仍只反映 DB + 引擎就绪。
- [ ] schedule worker 顺序测试通过；其 Stop 早于 algorithm。
- [ ] `app.go` <400 行、装配根最大单文件 <500 行。

## Out of Scope

- 生命周期 stage 模型（子任务 2）。
- 跨域 Attach API 与 setter 收敛（子任务 3）。
- Wire/其他 DI 框架、领域包重写、行为/路由/schema 变化。

## Dependencies

- 无前置子任务；本任务阻塞子任务 2、3。
- 开始前必须阅读 `../12-31-host-architecture-optimization/research/assembly-inventory.md`
  与 `di-tooling-evaluation.md`。
