# Implement: 子任务 3 — Attach 阶段

## 0. 基线

- [ ] 子任务 1（与 2）已合入；`git status` 干净。
- [ ] 重读 `research/assembly-inventory.md` §4/§6，列出当前 `Set*` 调用点与测试调用点。
- [ ] 跑一次相关域测试：`python3 native/scripts/build.py go test -race ./internal/app ./internal/camera ./internal/record ./internal/storage ./internal/recording ./internal/algorunner ./internal/task`（engine 依赖走 wrapper）。

**回滚点 0**：子任务 2 的提交。

## 1. 契约与 camera

- [ ] 在 `camera` 定义 sentinel 与 4 个 `Attach*`；保留内部赋值函数，删除对应 `Set*`。
- [ ] 更新 `camera/stream_hub_test.go`、`stream_hub_crop_test.go` 的调用。
- [ ] app 中 task/record provider 改用 Attach，错误加组件名包装。

**验证**：`go test -race ./internal/camera ./internal/app`（camera 不依赖 engine 时可直跑）。

**回滚点 1**：camera 单域提交。

## 2. storage

- [ ] 新增 `storage/hooks.go`：`RemoteDependencies`、`RetentionHooks`、两个 Attach。
- [ ] 删除对应 `Set*`；更新 app 的 storage provider。
- [ ] 测试：nil/重复/成功三态；现有 storage 测试绿。

**验证**：`go test -race ./internal/storage ./internal/app`。

**回滚点 2**：storage 单域提交。

## 3. record（含保留期下沉）

- [ ] 新增 `record/storage_bridge.go`，原样搬移 `app.go:916-993` 的策略。
- [ ] `Service.SetAlarmListener` → `AttachAlarmListener`；clip/snapshot/pruner 的 Set 收进构造 Options。
- [ ] app 的 record provider 改为构造 Options + Attach；删除策略代码。
- [ ] 迁移 record 测试（`events_test.go`、`clip_test.go`、`record_test.go`）到新 API。
- [ ] 新增 bridge 单测；覆盖 outbox 失败回退、TTL、pending、emergency 对账。

**验证**：

```bash
go test -race ./internal/record
python3 native/scripts/build.py go test -race ./internal/app -run 'TestStorage|TestRecord|TestEmergency|TestSnapshot'
```

**回滚点 3**：record 单域提交（策略搬移与 API 改名可分两个提交）。

## 4. recording / supervisor / task / alertpush

- [ ] recording：4 个 Set → `Options` 字段；更新 provider。
- [ ] supervisor：3 个 Set → `Attach*`；更新 algorithm/person provider。
- [ ] task：`SetTaskSavedListener` → `AttachTaskSavedListener`；clip policy onReload → 构造参数。
- [ ] alertpush：改用 `record.Service.AttachAlarmListener`；`AddChangeListener` 不变。
- [ ] 更新对应测试。

**验证**：

```bash
python3 native/scripts/build.py go test -race ./internal/app ./internal/recording ./internal/algorunner ./internal/task
```

**回滚点 4**：按域提交。

## 5. 装配完整性

- [ ] 所有 Attach 在 `New` 中被调用，错误包装并返回。
- [ ] 新增/扩展装配测试：关键挂接（AI consumer、alarm listener、retention hooks、gallery sync）成功后行为可达。
- [ ] `grep -n '\.Set[A-Z]' internal/app/*.go` 复核 ≤8，且都是同域/运行时。

## 6. 收尾

- [ ] `internal/app` 非测试代码较子任务 2 后减少约 120 行。
- [ ] `host-runtime-contract.md` §2 增加 Attach 约定（一次性、可失败、装配期）。
- [ ] 相关域 `go test -race`；engine 相关走 wrapper。
- [ ] `make check`（只跑一次）。
- [ ] 提交并归档。

## 审查门

- 运行时 setter 未被误改（`SetPrimaryFace`、`SetAIPublishRate`、`SetCooldown` 等）。
- Attach 的 nil/重复语义有测试；装配错误不会被吞掉。
- 保留期策略逻辑与搬移前逐行等价；覆盖不降低。
- 没有新增 record → storage 的 import。
- 行为与路由不变。
