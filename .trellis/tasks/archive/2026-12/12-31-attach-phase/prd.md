# PRD: 子任务 3 — 跨域 Attach 阶段

## Goal

把装配期 32 个 `Set*`（其中跨域接线 13 个、策略 4 个、同域接线其余）收敛为：
**固定依赖进构造 Options，跨域/环状边进一次性 `Attach*`，运行时 setter 保留**。
`New` 对挂接失败直接返回错误；保留期/紧急清理策略从装配根下沉回 `record`。

## Requirements

### A1. 分类现有 `Set*`

三类处理，不得一刀切：

| 类别 | 处理 |
| :--- | :--- |
| 固定协作者（构造时已存在） | 收进 `Options`/构造参数（如 recording 的 4 个、snapshot 的 fileStore/pathCleaner、pruner 的 retention/fileChecker） |
| 跨域接线 / 对象级环 / 事件订阅 | `Attach*`，一次性、可失败 |
| 真正运行时 setter | 保留（如 `SetPrimaryFace`、`SetAIPublishRate`、`SetCooldown`） |

### A2. Attach 契约

- 命名 `AttachX(...) error`；nil 依赖返回 `ErrNilDependency`，重复挂接返回 `ErrAlreadyAttached`。
- 每个包定义自己的 sentinel；调用方用 `errors.Is`。
- 仅在装配期调用，不承诺并发安全；文档注明。
- 装配入口对每个 Attach 错误加组件名包装并返回，`New` 失败即 `exit 1`。

### A3. 目标清单（最低要求）

- `camera.StreamHub`：`AttachAIConsumer`、`AttachRegionConfigProvider`、`AttachClipPolicyProvider`、
  `AttachTaskCropProvider`。
- `storage.Service`：`AttachRemoteDependencies`（remote store/prune/clip reconciler/migration source/
  async jobs/config change listener）；`AttachRetentionHooks`（after-prune、after-emergency-alarm-prune、
  evidence guard、emergency alarm helper）。
- `record.Service`：`AttachAlarmListener`；clip trigger / clip policy / snapshot store 收进构造 Options 或
  `Attach`（本域内优先 Options）。
- `recording.Service`：4 个 Set 收进构造 Options。
- `algorunner.Supervisor`：`AttachBrokerResolver`、`AttachTaskConfig`、`AttachGallerySync`。
- `task.Service`：`AttachTaskSavedListener`；`ClipPolicyCache` 的 onReload 收进构造参数。
- `alertpush`：通过 `record.Service.AttachAlarmListener` 挂接；`SystemInfo.AddChangeListener` 是additive，
  保留 `Add`。

### A4. 保留期编排下沉

- 新增 `internal/record/storage_bridge.go`，承载当前 `app.go:916-993` 的策略：
  durable outbox 入队、直接删除回退、TTL 对账、pending 消费、evidence guard、emergency eviction 对账。
- `record` 不 import `storage`：bridge 暴露原始签名方法，由 app 组装成 `storage.RetentionHooks` 函数值。
- app 只保留一行 `AttachRetentionHooks(...)`；删除策略代码。

### A5. 测试

- 每个 Attach：nil → `ErrNilDependency`；重复 → `ErrAlreadyAttached`；成功后行为测试通过。
- 现有使用 `SetAlarmListener`/`SetSnapshotStore`/`SetClipTrigger` 等的测试迁移到新 API。
- 保留期策略测试从 app 迁移到 record（或保留 app 集成测试，覆盖不降低）。
- 新增装配测试：`New` 成功；关键挂接（AI consumer、alarm listener、retention hooks）非 nil / 已挂接。

### A6. 度量

- 装配根（`wiring_*.go`/`compose.go`）中裸 `Set*` 调用：32 → ≤8（只允许同域与运行时 setter）。
- 跨域可变 setter 无一次性保证：13 → 0。
- `internal/app` 非测试代码减少约 120 行（策略下沉 + 接线改名净变化）。

## Acceptance Criteria

- [ ] 上述四个 Attach 组全部落地，且 `New` 传播错误。
- [ ] `grep -n '\.Set[A-Z]' internal/app/*.go` 只剩同域/运行时调用（≤8）。
- [ ] retention bridge 单测覆盖 outbox 失败回退、TTL、pending 消费、emergency 对账。
- [ ] 相关域 `go test -race` 与 `make check` 通过；路由/行为不变。
- [ ] `host-runtime-contract.md` 增加 Attach 阶段约定（一次性、可失败、装配期）。

## Out of Scope

- 修改挂接的业务行为、重排 hook 的触发时机。
- 把真正运行时 setter 改成 Attach。
- 新的跨域事件总线/消息机制。
- 子任务 2 的 stage 模型。

## Dependencies

- 依赖子任务 1；建议在子任务 2 之后执行（减少 `runtime.go`/`app` 同文件冲突）。
- 开始前重读 `../12-31-host-architecture-optimization/research/assembly-inventory.md` §4、§6。
