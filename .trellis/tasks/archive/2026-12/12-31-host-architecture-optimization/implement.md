# Implement: 宿主架构优化（父任务）

本任务不直接改代码：它拥有任务映射、跨子任务验收与最终集成复核。实际实现按子任务执行。

## 执行顺序

### 1. `12-31-explicit-assembly`（阻塞后续）

- [x] 读完 `research/assembly-inventory.md`、`research/di-tooling-evaluation.md` 与 `implement.jsonl` 列出的规格。
- [x] 按子任务 `implement.md` 完成去 Fx、显式装配、schedule worker 入 runtime、装配根拆分。
- [x] 门禁：`python3 native/scripts/build.py go test -race ./internal/app`；`make check`；`make smoke`。
- [x] 记录路由基线：四组注册数量与关键路径（写入子任务 `verify.md`）。
- [x] 文档同步后提交，`task.py archive`。

### 2. `12-31-lifecycle-stage-model`（依赖 1）

- [x] 确认子任务 1 已合入；读取当前 `runtime.go` 与 `runtime_test.go`。
- [x] 先写 stage 模型与新增测试，再迁移 19 个 close 路径；每次迁移保持顺序断言绿。
- [x] 门禁：`python3 native/scripts/build.py go test -race ./internal/app -run 'TestAIShutdown|TestStartupRollback|TestLifecycle|TestShutdown|TestDegraded|TestAlertPush|TestGB28181|TestCamera|TestAudit|TestNativeLog|TestLogSink|TestStorageWrite|TestMigration|TestListener|TestAsyncJob'`；
      最终 `make check`。
- [x] 提交并归档。

### 3. `12-31-attach-phase`（依赖 1，建议在 2 之后）

- [x] 先盘点并分组 32 个 `Set*`：保留运行时 setter，其余改 Attach 或构造 Options。
- [x] 按域拆分提交：camera/StreamHub → storage → record（含保留期下沉）→ algorunner/person → task/recording。
- [x] 每域补 nil/重复挂接测试；最后补装配完整性测试。
- [x] 门禁：相关域 `go test -race`（engine 相关走 wrapper）；`make check`。
- [x] 提交并归档。

## 父任务集成复核

- [x] 三个子任务均已归档，`task.py list` 状态正确（3/3 done）。提交位于堆叠分支
  `task/12-31-explicit-assembly` → `task/12-31-lifecycle-stage-model` → `task/12-31-attach-phase`，
  以 `dev` 为共同祖先；`dev` 已按用户确认快进到父任务归档提交 `11e3ab3`。
- [x] `grep -rn "go.uber.org/fx" internal cmd` 无结果；`go.mod` 无 fx/dig（`multierr` 由 zap 保留）。
- [x] 路由数量/路径与子任务 1 基线一致；`/api/v1/health`、SPA、404、SIGTERM 由 `make smoke` 覆盖。
- [x] `lifecycleStopOrder` 顺序测试全绿；`make check` 全绿。
- [x] `AGENTS.md` 与三份规格不再宣称 Fx 装配；`host-runtime-contract.md` 描述 Construct/Attach/Start。
- [x] 用 `add_session.py` 记录会话，归档父任务。

## 验证命令

```bash
# 装配根快速回归（engine 依赖走 wrapper）
python3 native/scripts/build.py go test -race ./internal/app

# 路由/HTTP 层（不依赖 engine 时可直跑）
go test -race ./internal/app -run 'TestRouter|TestMediaRoutes|TestOpenAPI|TestUpload'

# 收尾门禁（每个子任务一次，不要与 frontend-check 连跑）
make check

# 启动与信号（子任务 1 完成后）
make smoke

# 依赖清理确认
grep -rn "go.uber.org/fx" internal cmd || true
grep -n "uber" go.mod
```

## 回滚点

- 子任务 1：单提交 revert 即可恢复 Fx 装配；`go.mod` 同时恢复。
- 子任务 2：stage 模型单独提交；revert 后旧 `ready`/`close*` 仍在历史中。
- 子任务 3：按域提交；任一域可单独 revert，Attach API 与旧 setter 在过渡期允许并存。

## 完成定义

- 子任务 1、2、3 均已归档，且父任务 `Cross-child Acceptance` 全部勾选。
- 没有未跟踪的临时脚本或未提交的 `.trellis` 变更。
