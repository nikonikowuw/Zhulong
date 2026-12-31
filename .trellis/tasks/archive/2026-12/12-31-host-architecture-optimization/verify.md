# Verify: 宿主架构优化（父任务集成复核）

## 子任务状态

| 子任务 | 实现提交 | 归档提交 | 状态 |
| :--- | :--- | :--- | :--- |
| `12-31-explicit-assembly` | `e765104` | `8e8c0f6` | 已归档 |
| `12-31-lifecycle-stage-model` | `aa092f7` | `0fc2f7a` | 已归档 |
| `12-31-attach-phase` | `1b664a0` | `b9a3017` | 已归档 |

三个子任务以 `dev`（`6f416bd`）为共同祖先依次堆叠：
`task/12-31-explicit-assembly` → `task/12-31-lifecycle-stage-model` → `task/12-31-attach-phase`。
本地 `dev` 已按用户确认快进到父任务归档提交 `11e3ab3`（与堆叠分支末端一致）。

## Cross-child Acceptance

| 条目 | 结果 |
| :--- | :--- |
| 每个子任务 `make check` 绿、提交可独立 revert | 通过。子任务 1/2/3 的 `verify.md` 各自记录门禁；三个实现提交按阶段分离。 |
| `grep -rn "go.uber.org/fx" internal cmd` 无结果 | 通过（退出码 1，无匹配）。 |
| `go.mod` 无 fx/dig | 通过。仅 `go.uber.org/zap` 与间接 `go.uber.org/multierr`。 |
| 路由四组数量与路径不变 | 通过。`TestNewRegistersAllRouteGroups` 仍断言 public/protected/upload/openapi = 4/15/3/1。 |
| `runtime_test.go` 顺序断言语义不变 | 通过。事件顺序断言保留，仅构造方式改为 `markStarted`。 |
| `make smoke` 通过；DB 与引擎就绪后 `/api/v1/health` 返 200 | 通过（health、内嵌 SPA、API 404 隔离、Swagger 关闭、优雅停机）。 |
| 装配根不再承载记录保留期策略 | 通过。策略迁入 `internal/record/storage_bridge.go`，app 只构造 bridge 并传方法值。 |
| 规格与 `AGENTS.md` 不再宣称 Fx 装配 | 通过。`AGENTS.md`、`architecture.md`、`host-runtime-contract.md` 均描述手写显式装配与 Construct → Attach → Start。 |

## 最终门禁

| 命令 | 结果 |
| :--- | :--- |
| `ZHULONG_INFERENCE_BACKEND=test_stub make check` | 通过（frontend、pkg-drift、native-test、api-docs、go-check；`pkg-test` 在该后端下按 Makefile 跳过） |
| `ZHULONG_INFERENCE_BACKEND=test_stub make smoke` | 通过 |
| `python3 native/scripts/build.py --inference-backend test_stub go test -race -count=1 ./internal/app -run TestNewRegistersAllRouteGroups` | 通过 |
| `gofmt -l` / `git diff --check` | 干净 |

## 架构结果

- `internal/app` 单条直线 `New(config)` 装配，无 Fx/Wire；provider 按子系统拆分在 `wiring_*.go`。
- 启停由 `buildStages()` + `lifecycleStopOrder` 单一真源驱动，`required` / `stopOnStartError` 为 stage 属性。
- 28 个装配期 `Set*` 收敛为 15 个 one-shot `Attach*`；固定协作者进入构造 Options；跨域可变 setter 为 0。
- storage 保留清理后的 record 对账经 `record.StorageRetentionBridge` → `storage.AttachRetentionHooks`，record 不 import storage。

## 备注

- 宿主机无 ONNX Runtime 前缀，所有 Go 门禁统一使用 `test_stub` 后端。
- 未修改路由、HTTP 载荷、DB schema/迁移、native ABI 或前端。
