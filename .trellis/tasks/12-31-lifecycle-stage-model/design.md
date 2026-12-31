# Design: 子任务 2 — 生命周期 stage 模型

## 1. 数据模型

```go
type stage struct {
    name     string
    required bool          // true: start 失败中止并回滚；false: 降级
    start    func(context.Context) error
    stop     func(context.Context) error
    started  bool
    owned    bool          // 构造即拥有（fileStore/apitoken）：无 start 也必须在 stop 时释放
}

type lifecycleRuntime struct {
    // 保留现有组件字段（database/camera/...），删除所有 xxxReady 布尔
    stages []*stage
    stopOrder []string     // 显式停机顺序，不是 start 的逆序
    ...
}
```

- `stages` 在 `newLifecycleRuntime` 中构建；测试直接构造 `&lifecycleRuntime{...}` 时由
  `ensureStages()` 惰性构建。
- `owned` stage 构建时 `started = true`。
- 状态只有一个 `started`，语义：**Stop 必须运行**（含半启动/降级）。

## 2. 启动

```go
func (r *lifecycleRuntime) startStages(ctx context.Context) error {
    for _, s := range r.stages {
        if s.start == nil { continue }
        err := s.start(ctx)
        s.started = true            // 失败也置位：Stop 必须释放半启动资源
        if err != nil {
            if s.required {
                return r.failStart(fmt.Errorf("start %s: %w", s.name, err), r.rollback(ctx)...)
            }
            r.degradedStart(s.name, err)
        }
    }
    return nil
}
```

- 原有 Start 中的特殊步骤（log sink Prepare、config cache Reload、camera InitCipher、
  storage SyncStore/recovery、native log 注册、HTTP listener/TLS、record context）作为各自 stage 的
  `start` 闭包，或拆成相邻 stage。
- 现有 `degradedStart`、`failStart`、`rollback` 保留。

## 3. Stage 划分建议

| # | stage | start | stop | 策略 |
| ---: | :--- | :--- | :--- | :--- |
| 1 | log-sink | Prepare（health 降级由内部处理） | — | required |
| 2 | database | OpenAndMigrate | Close | required |
| 3 | region-config-cache | Reload | — | degradable |
| 4 | clip-policy-cache | Reload | — | degradable |
| 5 | audit | Start | Stop | required |
| 6 | network | Start | Stop | degradable |
| 7 | system-time | Start | Stop | degradable |
| 8 | system-info | Start | Stop | degradable |
| 9 | file-store | —（owned） | Close | degradable（仅 stop） |
| 10 | storage | Start | Stop | degradable |
| 11 | person | Start | Stop | degradable |
| 12 | async-jobs | Start | Stop | degradable |
| 13 | spatial | Start | Stop | degradable |
| 14 | recording | Start | Stop | degradable |
| 15 | snapshot | Start | Stop | degradable |
| 16 | record | Start(recordCtx) | cancel + Stop | degradable |
| 17 | native | queue.Start + SetNativeLogSink + engine.Start | engine.Stop/Close + unregister sink + queue.Stop | required |
| 18 | camera-cipher | InitCipher | — | required |
| 19 | storage-remote | SyncStore + RecoverPendingUploads | — | degradable |
| 20 | camera | Start | Stop | required |
| 21 | gb28181 | Start | Stop | degradable |
| 22 | alert-push | Start | Stop | degradable |
| 23 | algorithm | Start | Stop | degradable |
| 24 | task-worker | Start | Stop | degradable |
| 25 | http | TLS/listen/serve + level reloader | level reloader 停止 + drain + close | required |

- 具体拆分可调整（例如 storage-remote 合并进 camera-cipher 后的闭包），但表内**相对顺序**不得变。
- `stopOrder`（name 列表）：
  `http, gb28181, camera, async-jobs, task-worker, algorithm, person, spatial, alert-push, record, snapshot,
  recording, storage, file-store, system-info, system-time, network, audit, apitoken, native, database`。
  `http` 的 stop 闭包内先停 `logLevelReload`，再 graceful drain + force close（保持现有顺序）。
  这样 `stopOrder` 覆盖所有带 stop 的 stage，完整性测试可表驱动检查。
- logger sync/close 仍在 `stopOrder` 之后，保留 `failStart` 中「native 可能仍活跃则保留 logger」的条件。

## 4. 测试兼容

现有测试直接设置/读取 readiness 字段：

- `filestore_wiring_test.go:106-110,131-134` 设置 `storageReady/fileStoreReady/cameraReady/nativeReady/databaseReady`；
- `runtime_test.go:398` 设置 `httpReady`；
- `runtime_test.go:495,1383` 读取 `storageReady/alertPushReady`。

迁移方式：

- 保留组件字段名；测试构造 `&lifecycleRuntime{...}` 后调用 `ensureStages()`，
  用 `rt.stage("storage").started = true` 或测试辅助 `markStarted(rt, "storage")` 替代旧字段。
- 断言改为 `rt.stageStarted("storage")`（包内辅助），语义不变。
- 不在生产代码里为测试保留 `xxxReady` 字段。

新增测试：

1. required stage 失败：Start 返回错误，rollback 顺序执行，后续 stage 不启动。
2. degradable stage 失败：记录 `degraded`，`started == true`，Stop 执行其 stop。
3. `stopOrder` 完整性：每个有 stop 的 stage 至少出现一次；没有未知 name；没有重复。
4. 顺序回归：复用现有事件日志断言。

## 5. 风险

| 风险 | 缓解 |
| :--- | :--- |
| 拆 stage 改变相对顺序 | 先逐项对照 `runtime.go` 现有 Start/Stop；现有 17 个测试是护栏 |
| 半启动语义丢失 | `started = true` 在错误后也置位；降级测试覆盖 |
| HTTP/logger 特例被简化 | 单独保留在 `Stop` 的 head/tail，并保留现有测试 |
| 测试大规模改写 | 只改构造与读取方式，不改事件序列断言 |

## 6. 回滚

单提交；revert 后恢复 `xxxReady` 与 `close*` 实现。测试辅助可随提交保留或回滚。
