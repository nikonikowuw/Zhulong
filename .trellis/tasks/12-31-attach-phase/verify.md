# Verify: 子任务 3 — 跨域 Attach 阶段

## 环境

- Linux x86_64，Go 1.27.1；宿主机没有 ONNX Runtime 前缀，统一使用
  `--inference-backend test_stub` / `ZHULONG_INFERENCE_BACKEND=test_stub`。
  该模式下 `make check` 按 Makefile 规则跳过 `pkg-test`，其余门禁照常执行。

## 门禁结果

| 命令 | 结果 |
| :--- | :--- |
| `python3 native/scripts/build.py --inference-backend test_stub go test -race -count=1 ./internal/camera ./internal/recording ./internal/record ./internal/storage ./internal/task ./internal/algorunner` | 通过 |
| `ZHULONG_INFERENCE_BACKEND=test_stub make check` | 通过（frontend format/lint/type-check/test、pkg-drift-check、native-test、api-docs、go-check；pkg-test 因 test_stub 跳过） |
| `ZHULONG_INFERENCE_BACKEND=test_stub make smoke` | 通过（health、内嵌 SPA、API 404 隔离、Swagger 关闭、优雅停机） |
| `gofmt -l`（全部改动包） | 无输出 |
| `git diff --check` | 干净 |

## 实现摘要

### Attach API（15 个入口，替换 28 个 Set 方法）

| 包 | Attach | 被替换/迁移的 Setter |
| :--- | :--- | :--- |
| camera | `AttachAIConsumer` / `AttachRegionConfigProvider` / `AttachTaskCropProvider` / `AttachClipPolicyProvider` | 同名 4 个 `Set*` |
| storage | `AttachRemoteDependencies`（5 个协作者 + `ConfigChanged`）/ `AttachRetentionHooks`（4 个回调） | 10 个 `Set*` |
| record | `AttachAlarmListener`；`ClipTrigger` / `ClipPolicyProvider` 进 `ServiceOptions`；保留期 provider 进 `RetentionOptions` | `SetAlarmListener`、`SetClipTrigger`、`SetClipPolicyProvider`、`SetRetentionDaysProvider`、`SetSnapshotFileChecker` |
| recording | `AttachRetentionDaysProvider` / `AttachFileChecker` / `AttachFileStore` / `AttachTargetProvider` | 同名 4 个 `Set*` |
| algorunner | `AttachBrokerSubscriptionResolver` / `AttachGallerySync` / `AttachTaskConfig` | `SetBrokerSubscriptionResolver` / `SetGallerySync` / `SetTaskConfig` |
| task | `AttachTaskSavedListener`；`onReload` 进 `NewClipPolicyCache` 构造参数 | `SetTaskSavedListener`、`SetOnReload` |

- 每个包自定义 `ErrNilDependency` / `ErrAlreadyAttached`；Attach 在锁内做 nil 与重复检查，
  只在装配期调用一次。固定协作者优先走 `*Options`，跨域/环依赖/事件订阅才用 Attach。
- `internal/app` 的 provider 依次检查 Attach 错误并包装（如 `wire storage components`），
  `New` 失败即回滚；`TestNewRegistersAllRouteGroups` 通过真实 `New` 覆盖全部 Attach 成功路径。

### Retention 编排下沉

- 新增 `internal/record/storage_bridge.go`：`StorageRetentionBridge` 持有 outbox → 直接删除回退 →
  TTL `PruneNow` → pending 消费的顺序，以及 emergency 告警删除失败时跳过 clip 对账的短路。
  依赖收窄为 `RetentionPolicy` / `AlarmEvidenceStore` 接口，便于单测。
- 装配根只构造 bridge 并传方法值给 `storage.AttachRetentionHooks`；record 不 import storage。

### 指标（A6）

| 指标 | 结果 |
| :--- | :--- |
| `internal/app` 裸 `Set*` 调用 | 11 行，其中领域相关 4 个（`snapshots.SetFileStore`、`SetPathCleaner`、`comp.Service.SetSnapshotStore`、`scheduler.SetPacketActivitySource`），均为同域/包内装配 |
| 跨域可变 setter | 0（目标 13 → 0） |
| app 非测试代码 | storage/record 保留期闭包（约 110 行）整体迁入 `record/storage_bridge.go`；app 子任务 diff 净 0 行（删闭包、加 bridge 构造与 Attach 调用） |

## 测试

- 新增 Attach 合同测试（每个入口 nil → `ErrNilDependency`、首次成功、再次 → `ErrAlreadyAttached`）：
  `internal/{camera,recording,record,task,storage,algorunner}/attach_test.go`、`internal/storage/hooks_test.go`。
- 新增 `internal/record/storage_bridge_test.go`，覆盖：
  - outbox 成功后 TTL、pending 的固定顺序；
  - outbox 失败回退直接删除，且后续 TTL/pending 仍执行；
  - 直接删除与 TTL/pending 同时失败时安全网不被阻断；
  - 空 ID 跳过 outbox 但仍执行 TTL/pending；
  - emergency 告警删除失败时跳过 clip 对账；无 clip 时不调用对账；
  - `EvidenceGuard` 透传与错误传播。
- 既有测试改为通过 `RetentionOptions` / `ServiceOptions` / `Attach*` 注入，未改变断言；
  storage/record 测试用 `attachRemoteForTest` / `attachRetentionForTest` 绕过生产校验。

## 行为保持

- 未改路由、HTTP 载荷、DB schema、迁移、native ABI 或前端。
- Attach 语义在装配期完成，运行期行为与旧 setter 版本一致；`depsMu` 仍保护运行期读取。
- retention bridge 的日志级别、调用顺序与短路条件与迁移前 `wiring_record.go` 的闭包逐行一致。

## 文档

- `AGENTS.md` 架构边界：Construct → Attach → Start 已落地，记录 Attach 合同。
- `.trellis/spec/backend/host-runtime-contract.md` §2：补充 Attach 合同、Options 取舍与 retention 桥归属。
