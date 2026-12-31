# Verify: 子任务 2 — 生命周期 stage 模型

## 环境

- Linux x86_64，Go 1.27.1；宿主机没有 ONNX Runtime 前缀，因此统一使用
  `--inference-backend test_stub` / `ZHULONG_INFERENCE_BACKEND=test_stub`。
  该模式下 `make check` 会按 Makefile 规则跳过 `pkg-test`，其余门禁照常执行。

## 门禁结果

| 命令 | 结果 |
| :--- | :--- |
| `python3 native/scripts/build.py --inference-backend test_stub go test -race -count=1 ./internal/app` | 通过（4.5s） |
| `ZHULONG_INFERENCE_BACKEND=test_stub make go-check` | 通过 |
| `ZHULONG_INFERENCE_BACKEND=test_stub make check` | 通过（frontend format/lint/type-check/test、pkg-drift-check、native-test、api-docs、go-check；pkg-test 因 test_stub 跳过） |
| `ZHULONG_INFERENCE_BACKEND=test_stub make smoke` | 通过（health、内嵌 SPA、API 404 隔离、Swagger 关闭、优雅停机） |
| `gofmt -l internal/app` | 无输出 |
| `git diff --check` | 干净 |

## 实现摘要

- `internal/app/runtime.go` 526 行（目标 ≤650），`internal/app/runtime_stages.go` 新增 502 行。
- 删除 19 个 `xxxReady` 布尔与全部领域 `close*` 方法；只保留 `closeLogSink`（logger tail）。
- `stage` 字段：`name`、`required`、`stopOnStartError`、`start`、`stop`、`started`。
  - degradable 失败：记录 `degradedStart(name, err)`，仍置 `started`，Stop 必须运行。
  - required 失败：置 `stopOnStartError` 的 stage（database、native）进入回滚；
    其余 required（audit/camera/http）失败不调用自身 Stop，保持旧行为。
- 启动顺序显式化为 `buildStages()`；停机顺序为独立的 `lifecycleStopOrder`
  （http → task_worker → gb28181 → camera → … → native → database），不是启动逆序。
- file_store / api_token 用无 `start` 的 stage 表达「启动走到这一步才需要释放」，
  保持旧 rollback 的边界（audit 失败不关闭 apiToken；native 及之后的失败会关闭）。
- native 保持**单条** stage：`nativeLifecycleState` 记录 queue/sink/engine 进度，
  Stop 按 engine → sink → queue 执行且任一失败短路，与旧 `closeNative` 一致。

## 测试

- 现有顺序/降级/回滚测试的事件断言未改动；只把直接构造 runtime 的 readiness 字段读写
  换成 `markStarted(rt, "...")` 与 `runtime.stageStarted("...")`（`runtime_test.go`、
  `filestore_wiring_test.go`）。
- 新增：
  - `TestStartStagePolicy`：required 失败中止并回滚、不调用自身 Stop；degradable 失败记录并仍 Stop。
  - `TestStopOrderCoversEveryStoppableStage`：每个带 stop 的 stage 在 `lifecycleStopOrder`
    中恰好出现一次，无未知/重复 name。
  - `TestNativeStopChainAbortsOnEngineFailure`：engine.Stop 失败后不得 Close、不得 unregister
    log sink、不得停止 queue。

## 顺序修正

- 子任务 1 已把 `task_worker` 修正为最先停止（先于 gb28181/camera/algorithm）；
  本子任务规划文档中旧的「gb28181 → camera → asyncJobs → taskWorker」已同步为真实顺序。
- `host-runtime-contract.md` §3 改为以 `buildStages()` 与 `lifecycleStopOrder` 为唯一真源，
  并记录 native 的短路链与 logger 保留条件。

## 独立复核

- 由独立 check agent 对照 `HEAD:internal/app/runtime.go` 审查：
  Start 顺序、条件分支、错误包装、degraded 名称逐项一致；native 短路、record cancel、
  apiToken 回滚边界、logger tail 均保持。
- 修复 3 处机械问题：两处测试注释仍写 `ready`/`stopSequence`；contract 中
  `stopOnStartError` 的说明漏掉 native。未发现行为回归。

## 残留说明

1. **Stop 重试语义**：旧实现的多数领域 `close*` 在调用 Stop 前先清 ready，
   HTTP 在排空出错时也清 `httpReady`；新实现只在 Stop 成功后清 `started`，
   因此对同一 runtime 再次调用 Stop 会重试失败的 stage。`App.Run` 只调用一次 Stop，
   rollback 之后也不会再 Stop，当前不可达；保留「成功后清零」是为了让 native 失败时
   logger 仍被保留。若未来引入 Stop 重试，需要单独定义幂等契约。
2. **数据库打开失败的错误文本**：旧路径直接返回 `database.Close()` 的原始错误，
   新路径经 `stopDatabase` 包装为 `close database: %w`。底层调用相同，无测试断言文本；
   正常 Stop 路径原本就是该包装。
3. 测试使用 `test_stub` 推理后端；真实后端（RKNN/RGA/ONNX）不在本机验证范围。
