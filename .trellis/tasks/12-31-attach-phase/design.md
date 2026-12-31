# Design: 子任务 3 — Attach 阶段

## 1. 契约

```go
var (
    ErrNilDependency   = errors.New("nil dependency")
    ErrAlreadyAttached = errors.New("already attached")
)

// 每个包定义自己的 sentinel；调用方 errors.Is 判断。
// Attach 仅在装配期调用，不承诺与运行时并发安全。
```

- `AttachX(v) error`：`v` 为 nil → `ErrNilDependency`；已挂接 → `ErrAlreadyAttached`；成功写入字段。
- 装配入口对错误加组件名包装：`fmt.Errorf("attach record AI consumer: %w", err)`。
- 若同一依赖允许 additive（`AddEncryptedDataProbe`、`AddChangeListener`），保留 `Add` 语义，不改。

## 2. 逐域改造清单

### camera.StreamHub（`internal/camera/stream_hub.go`）

| 现方法 | 新方法 | 调用方 |
| :--- | :--- | :--- |
| `SetAIConsumer` | `AttachAIConsumer(AIResultConsumer) error` | record provider |
| `SetRegionConfigProvider` | `AttachRegionConfigProvider(...) error` | task provider |
| `SetClipPolicyProvider` | `AttachClipPolicyProvider(...) error` | task provider |
| `SetTaskCropProvider` | `AttachTaskCropProvider(...) error` | task provider |

`SetPacketActivitySource` 是同域、构造期一次性设置，可保留或在 camera provider 内直接赋值。

### storage.Service（`internal/storage/service.go` + 新 `hooks.go`）

```go
type RemoteDependencies struct {
    Store           filestore.Store
    PruneProvider   RemotePruneProvider
    ClipReconciler  RemoteClipReconciler
    MigrationSource MigrationSource
    AsyncJobs       AsyncJobService           // 可 nil（测试）
    ConfigChanged   func(context.Context, *StorageConfig)
}
func (s *Service) AttachRemoteDependencies(d RemoteDependencies) error

type RetentionHooks struct {
    AfterPrune               func(context.Context, []string)
    AfterEmergencyAlarmPrune func(context.Context, []string, []string)
    EvidenceGuard            EvidenceGuard      // 可 nil
    EmergencyAlarmHelper     EmergencyAlarmHelper // 可 nil
}
func (s *Service) AttachRetentionHooks(h RetentionHooks) error
```

- 必填字段在 Attach 内校验；可空字段文档注明。
- 删除对应 `Set*`；`SetAuditor` 已在构造内调用，可保留或并入构造参数（本任务不动）。

### record（`internal/record/{service,snapshot,retention}.go`）

- `SetAlarmListener` → `AttachAlarmListener(AlarmListener) error`（alertpush 挂接）。
- `SetSnapshotStore` 留在本域构造/provider 内（无跨域）。
- `SetClipTrigger` / `SetClipPolicyProvider` → 构造 `Options` 字段（recording/task 在 record 构造前已存在）。
- `SnapshotStore.SetFileStore` / `SetPathCleaner` → `SnapshotOptions`（构造期已知）。
- `Pruner.SetRetentionDaysProvider` / `SetSnapshotFileChecker` → `NewRecordComponents` 的 Options。

### recording（`internal/recording/service.go`）

`SetRetentionDaysProvider` / `SetFileStore` / `SetTargetProvider` / `SetFileChecker` → `Options` 字段；
调用方在构造时传入。

### algorunner.Supervisor

- `SetBrokerSubscriptionResolver` → `AttachBrokerResolver`
- `SetTaskConfig` → `AttachTaskConfig`
- `SetGallerySync` → `AttachGallerySync`

（若能把前两者放进 `algorithm` 构造 Options，更优；以编译与测试成本为准，最低要求是 Attach。）

### task

- `Service.SetTaskSavedListener` → `AttachTaskSavedListener`。
- `ClipPolicyCache.SetOnReload` → `NewClipPolicyCache` 的构造参数（在 task provider 内可用）。

## 3. 保留期编排下沉

新增 `internal/record/storage_bridge.go`：

```go
type StorageRetentionBridge struct {
    pruner         *Pruner
    store          *Store
    logger         *zap.Logger
    reconcileClips func(context.Context, []string) error
}

func NewStorageRetentionBridge(pruner *Pruner, store *Store, logger *zap.Logger,
    reconcileClips func(context.Context, []string) error) *StorageRetentionBridge

func (b *StorageRetentionBridge) AfterPrune(ctx context.Context, unitIDs []string)
func (b *StorageRetentionBridge) AfterEmergencyAlarmPrune(ctx context.Context, alarmIDs, clipIDs []string)
func (b *StorageRetentionBridge) EvidenceGuard(ctx context.Context, ids []string) (map[string]bool, error)
```

- 逻辑原样搬移 `app.go:916-993`（outbox 入队 → 直接删除回退 → TTL 对账 → pending 消费；
  以及 alarm 删除失败则跳过 clip 对账）。
- `record` 不 import `storage`；app 在装配时把方法值填进 `storage.RetentionHooks`，
  `EmergencyAlarmHelper` 仍由 `record.Store` 实现。
- `reconcileEmergencyDeletedClips` 等 DB 适配函数可暂留 app，作为参数传入 bridge；
  后续如无 import 环可再下沉。
- 单测从 app 迁到 record（或保留 app 集成测试，覆盖不得降低）。

## 4. 装配入口

```go
if err := camera.StreamHub.AttachAIConsumer(record.Service); err != nil {
    return nil, fmt.Errorf("attach record AI consumer: %w", err)
}
if err := storage.Service.AttachRetentionHooks(storage.RetentionHooks{
    AfterPrune:               bridge.AfterPrune,
    AfterEmergencyAlarmPrune: bridge.AfterEmergencyAlarmPrune,
    EvidenceGuard:            bridge.EvidenceGuard,
    EmergencyAlarmHelper:     record.Store,
}); err != nil {
    return nil, fmt.Errorf("attach storage retention hooks: %w", err)
}
```

- 所有 Attach 集中在构造阶段，顺序与现有 provider 内一致。
- `App` 可记录 `attached` 计数或布尔，供测试/启动日志使用。

## 5. 测试

| 测试 | 断言 |
| :--- | :--- |
| 每个 Attach | nil → `ErrNilDependency`；二次 → `ErrAlreadyAttached`；成功后可观察行为 |
| `camera` | AI consumer 挂接后包仍能分发；region/clip/crop 挂接后读取生效 |
| `storage` | remote deps / retention hooks 挂接后，prune 回调按预期触发 |
| `record` | alarm/clip/snapshot 迁移后现有事件测试绿 |
| `record` bridge | outbox 入队失败回退、TTL、pending 消费、emergency 对账 |
| assembly | `New` 成功；关键 Attach 后状态非 nil |

测试迁移：`record/events_test.go`、`clip_test.go`、`camera/stream_hub_test.go`、`crop_test.go` 中
`Set*` 调用改为 `Attach*` 并检查 error。

## 6. 风险

| 风险 | 缓解 |
| :--- | :--- |
| 误把运行时 setter 改成 Attach | 清单按「装配期调用」筛选；`SetPrimaryFace`/`SetAIPublishRate` 等不动 |
| Attach 引入锁/并发语义变化 | 文档注明装配期专用；不加锁 |
| 保留期行为漂移 | 代码原样搬移；单测先迁移再删旧路径 |
| 测试大面积改动 | 按域提交；每域测试绿后再删旧 setter |

## 7. 回滚

按域提交（camera/storage/record/recording/supervisor/task/alertpush），每个提交可单独 revert；
过渡期允许 Attach 与旧 setter 并存，直到该域测试绿。
