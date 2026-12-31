# Implement: 子任务 1 — 显式装配

## 0. 基线

- [ ] `git status` 干净；`dev` 最新。
- [ ] 跑一次 `python3 native/scripts/build.py go test -race ./internal/app`，记录当前绿。
- [ ] 记录路由基线：启动前用测试或临时日志统计四组注册数（预期 4/15/3/1）。
- [ ] 阅读 `../12-31-host-architecture-optimization/research/assembly-inventory.md`。

**回滚点 0**：本任务开始前的提交。

## 1. 去 Fx 的机械改动

- [ ] `logger.go`：删除 `fx.Out` embed 与 `fx` import。
- [ ] `router.go`：删除 `RouterParams` 的 `fx.In` 与 import；字段/类型不变。
- [ ] `runtime.go`：删除 `runtimeParams` 的 `fx.In` 与 import；字段不变。
- [ ] `app.go`：逐个 provider 删除 `fx.Out`/`fx.In` embed、`fx.Module` 变量、`fx.Provide`/`fx.Invoke`。
- [ ] 暂不重排 provider，先保证编译通过。

**验证**：`go build ./internal/app`（无 engine 测试）。

**回滚点 1**：只改 struct tag/import，可单独 revert。

## 2. 新增装配入口

- [ ] `app.go` 承载 `New` 主流程与路由切片；新建 `compose.go`：`App`、`routeCounts`、`Run`、超时常量。
- [ ] 按 `design.md` §3 顺序调用 provider；使用局部变量，不使用反射或容器。
- [ ] 四组路由切片按 `design.md` §4 组装，传入 `RouterParams`。
- [ ] `run` 的 Start/Stop 超时与错误合并按 `design.md` §2。
- [ ] 删除旧 `Module`/`New(config) *fx.App`。

**验证**：`go build ./internal/app ./cmd/Zhulong`。

**回滚点 2**：装配入口与旧 Fx 入口互斥；此步后旧 `Module` 删除，回滚需回到提交。

## 3. ScheduleWorker 入 runtime

- [ ] `taskOut` 增加 `ScheduleWorker scheduleWorkerLifecycle`；`taskParams` 删除 `fx.Lifecycle` 与 hook。
- [ ] `runtime.go` 定义 `scheduleWorkerLifecycle`、字段 `taskWorker`/`taskWorkerReady`。
- [ ] `Start` 在 `algorithm.Start` 之后启动 worker；`stopSequence` 把 `closeTaskWorker` 放在首位（`camera`/`algorithm` 之前）。
- [ ] 新增 `TestScheduleWorkerRunsAfterDatabaseAndStopsBeforeAlgorithm`（复用 `eventLog` 与 stub 风格）。

**验证**：`python3 native/scripts/build.py go test -race ./internal/app -run 'TestScheduleWorker|TestAIShutdown|TestStartupRollback'`。

**回滚点 3**：worker 仍可临时放回 main（不推荐），或 revert 本步。

## 4. main 接管信号与退出码

- [ ] `cmd/Zhulong/main.go` 用 `app.New` + `signal.NotifyContext` + `App.Run`。
- [ ] 构造/启动/停止失败 `exit 1`；正常信号退出 0。
- [ ] `--reset-network` 路径保持原样。

**验证**：`make build`；`make smoke`（含 SIGTERM）。

**回滚点 4**：main 与 compose 同步回滚。

## 5. 测试调整

- [ ] 删除 `app_test.go` 的 Fx 校验测试；删除 `router_test.go` 的 `TestAppDependencyGraph` 与 fx import。
- [ ] 新增 `TestNewRegistersAllRouteGroups`（TempDir + DefaultConfig）。
- [ ] 保留并运行 `gb28181_wiring_test.go`、`openapi_wiring_test.go`、`filestore_wiring_test.go`。
- [ ] 若 `New` 在测试中产生资源，调整测试配置；不要为了测试改领域构造函数。

**验证**：

```bash
python3 native/scripts/build.py go test -race ./internal/app
go test -race ./internal/app -run 'TestRouter|TestUpload|TestOpenAPI|TestMediaRoutes'
```

**回滚点 5**：测试变更随代码提交，不单独回滚。

## 6. 装配根拆分

- [ ] 把 provider 按 `design.md` §1 拆到 `wiring_*.go`；`app.go` 只留主流程。
- [ ] 确认无循环 import、无未使用变量；最大文件 <500 行、`app.go` <400 行。
- [ ] 不改变 provider 函数体（schedule worker 除外）。

**验证**：`wc -l internal/app/*.go`；`go build ./internal/app`。

## 7. 依赖与文档

- [ ] `go mod tidy`；确认 `go.mod` 无 fx/dig（`multierr` 保留为 zap 的间接依赖）。
- [ ] 更新 `AGENTS.md`、`.trellis/spec/architecture.md`、
      `.trellis/spec/backend/host-runtime-contract.md`、`.trellis/spec/backend/index.md`。
- [ ] 在规格中写入 Construct → Attach → Start 目标（Attach 为子任务 3；本任务只落 Construct/Start）。

**验证**：

```bash
grep -rn "go.uber.org/fx" internal cmd || true
grep -n "uber" go.mod
grep -rn "Uber Fx\|Fx 装配\|Fx 纯粹性" AGENTS.md .trellis/spec || true
```

## 8. 收尾门禁

- [ ] `python3 native/scripts/build.py go test -race ./internal/app`
- [ ] `make go-check`
- [ ] `make check`（只跑一次；不要在此之前额外跑 `make frontend-check`）
- [ ] `make smoke`
- [ ] `git diff --stat` 复核：无前端、native、迁移、路由路径变更。
- [ ] 提交（Trellis Phase 3.4），写清回滚方式。

## 审查门

- 装配顺序与 `assembly-inventory.md` §2 一致，尤其 storage/asyncjob、record/person、algorithm/task.Store。
- 四组路由数量 4/15/3/1，未新增/删除路径。
- `runtime_test.go` 断言语义未改。
- 只有 ScheduleWorker 时序这一处行为变化，且有测试。
- 无 `panic`、无吞错、无 context 入结构体。
