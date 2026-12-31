# Verify: 子任务 1 — 去除 Fx，改为显式装配

## 环境

- 分支：`task/12-31-explicit-assembly`（base `dev`）
- Go 1.27.1；`gofmt`/`go vet` 干净。
- 宿主机没有 ONNX Runtime 前缀（`build/deps/onnxruntime` 不存在）。按 `Makefile` 的
  `ZHULONG_INFERENCE_BACKEND=test_stub` 约定执行引擎相关命令；因此 `make check` 中的
  `pkg-test` 被 Makefile 自动跳过（算法包不在本任务改动范围）。

## 门禁结果

| 命令 | 结果 |
| :--- | :--- |
| `python3 native/scripts/build.py --inference-backend test_stub go test -race -count=1 ./internal/app` | ok（4.5s） |
| `ZHULONG_INFERENCE_BACKEND=test_stub make go-check` | exit 0 |
| `ZHULONG_INFERENCE_BACKEND=test_stub make check` | exit 0（frontend-check、pkg-drift-check、native-test 33/33、pkg-test 跳过、api-docs、go-check） |
| `ZHULONG_INFERENCE_BACKEND=test_stub make smoke` | exit 0（health、内嵌 SPA、API 404、Swagger 404、SIGTERM 优雅退出） |
| `grep -rn "go.uber.org/fx" internal cmd` | 无结果 |
| `go build ./cmd/Zhulong`（wrapper） | exit 0 |

## 装配基线

- 路由组：public 4 / protected 15 / upload 3 / openapi 1，由 `TestNewRegistersAllRouteGroups` 守护。
- 构造顺序与 `research/assembly-inventory.md` §2 一致，关键边：
  - `asyncjob` → `storage`（迁移 job handler 注册不丢失）
  - `task.Store` → `algorithm` → `task` 组件
  - `recording` / task caches → `record` → `person`
  - `status snapshot` → `alertPush`
- `New` 构造期不打开数据库、不启动 goroutine、不绑定 socket；`Run` 才进入 lifecycle。

## 生命周期变化（唯一允许的行为变化）

- `ScheduleWorker` 从 task 的 Fx hook 移入 `lifecycleRuntime`：
  - 启动：database 迁移完成、algorithm.Start 之后；
  - 停止：`stopSequence()` 首位，先于 `camera`（其 clip-policy 监听会刷新 StreamHub）与 `algorithm`。
- `TestScheduleWorkerRunsAfterDatabaseAndStopsBeforeAlgorithm` 守护上述四条相对顺序。
- 其余停机顺序与 `startupTimeout`/`shutdownTimeout = 60s` 保持不变。

## 测试与依赖说明

- 删除 3 个 `fx.ValidateApp` 测试（`app_test.go` 整文件、`router_test.go` 中 `TestAppDependencyGraph`）；
  新增 `compose_test.go` 的装配路由基线测试。
- `go.mod`：移除 `go.uber.org/fx` 与 `go.uber.org/dig`；`go.uber.org/multierr` 保留为 zap 的间接依赖。
  `google/uuid` 由 indirect 提升为 direct，是 `go mod tidy` 对既有直接 import 的正确结果。
- `internal/record/emergency_alarm_test.go`：单行断言由 `(false,true,true)` 改为 `(true,false,true)`。
  复核时临时恢复 HEAD 断言并运行，确认原断言本身失败（删除 alarm 后仍期望 alarm 存在），
  生产代码未改动。

## 关键挂接覆盖

- GB28181 probe：`TestProvideGB28181RegistersEncryptedDataProbe` 继续覆盖。
- alarm listener / retention hooks：`provideAlertPush`/`provideRecord` 函数体未改写，`New` 无条件调用；
  alertpush 的两组路由计数也证明该 provider 已执行。Attach 化后（子任务 3）会补一次性挂接断言。

## 残留/后续

- `New` 位于 `app.go`，`App/Run` 在 `compose.go`；与 design 的文件布局建议不同，但满足 `app.go` <400、
  最大装配文件 <500 的行数目标。
- 生命周期 stage 模型、跨域 Attach 收敛分别由子任务 2、3 完成。
