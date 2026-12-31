# Implement: 子任务 2 — 生命周期 stage 模型

## 0. 基线

- [ ] 子任务 1 已合入；`git status` 干净。
- [ ] `python3 native/scripts/build.py go test -race ./internal/app` 绿。
- [ ] 通读 `runtime.go` 与 `runtime_test.go` 的 17 处直接构造，列出所有 `xxxReady` 读写点。

**回滚点 0**：子任务 1 的提交。

## 1. 引入 stage 骨架（不迁移逻辑）

- [ ] 定义 `stage`、`lifecycleRuntime.stages/stopOrder`、`ensureStages()`、`stage(name)`、`stageStarted(name)`。
- [ ] 实现 `startStages`、`stopStages`，先只接 database/native/http 三个 stage 验证骨架。
- [ ] 保留旧 Start/Stop 的其余逻辑；确保编译与现有测试绿。

**验证**：

```bash
python3 native/scripts/build.py go test -race ./internal/app -run 'TestShutdown|TestStartupRollback|TestDegraded'
```

**回滚点 1**：新增类型与辅助函数，可单独 revert。

## 2. 逐域迁移启动

按 `design.md` §3 表顺序迁移，每迁一个域跑一次相关测试：

- [ ] log-sink、database、config 两缓存、audit（required + degradable 混合）。
- [ ] network/system-time/system-info/file-store/storage/person/async-jobs/spatial/recording/snapshot/record。
- [ ] native 保持单条 stage，内部子状态记录 queue/sink/engine 进度，Stop 短路语义与原 closeNative 一致；
      随后 camera-cipher、storage-remote、camera、gb28181、alert-push、algorithm、task-worker、http。
- [ ] api-token 用无 start 的 stage 放在 native 之前，保持现有 rollback 边界。
- [ ] 每步删除对应 `xxxReady` 与 Start 中的分支。
- [ ] 记录 context 的 record stage 用闭包保存/取消 `recordCancel`。

**验证**：每步 `python3 native/scripts/build.py go test -race ./internal/app`。

**回滚点 2**：按域可拆提交；若单提交，按 stage 顺序逐段 review。

## 3. 迁移停机

- [ ] `stopSequence()` 改读 `stopOrder`：http → task-worker → gb28181 → camera → async-jobs → algorithm →
      person → spatial → alert-push → record → snapshot → recording → storage → file-store → system-info →
      system-time → network → audit → api-token → native → database。
- [ ] http stop 闭包内：level reloader 停止 → graceful drain → force close。
- [ ] native stop 闭包按 engine → sink → queue 顺序执行，任一失败短路。
- [ ] record stop 闭包内：cancel recordCtx → Service.Stop。
- [ ] logger sync/close 保持在 stopStages 之后；保留 native 活跃时保留 logger 的条件。

**验证**：

```bash
python3 native/scripts/build.py go test -race ./internal/app -run 'TestAIShutdown|TestNativeLog|TestLogSink|TestCameraShutdown|TestAuditShutdown|TestAlertPush|TestGB28181|TestStorageWrite'
```

## 4. 测试适配与新增

- [ ] 用 `ensureStages()` + `stage("x").started = true` / `markStarted` 替换 `filestore_wiring_test.go` 与
      `runtime_test.go` 中的 readiness 字段读写；断言的事件序列不变。
- [ ] 新增 required/degradable 表驱动测试。
- [ ] 新增 `stopOrder` 完整性测试（有 stop 的 stage 都被覆盖，无未知/重复 name）。
- [ ] 全量 `./internal/app` 测试绿。

## 5. 收尾

- [ ] `runtime.go` ≤650 行；`grep -n "Ready bool" internal/app/runtime.go` 无结果。
- [ ] 更新 `host-runtime-contract.md` §3：stage 模型与 `stopOrder` 契约。
- [ ] `make check`（只跑一次）。
- [ ] 提交并归档。

## 审查门

- 启停相对顺序与子任务 1 前完全一致（新增 task-worker 除外，见子任务 1）。
- 降级后 `started` 仍为 true。
- required 失败触发 rollback，且 rollback 走同一 `stopOrder`。
- 测试只改构造/读取方式，不改事件断言。
