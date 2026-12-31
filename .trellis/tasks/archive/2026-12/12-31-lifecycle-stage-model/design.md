# Design: 子任务 2 — 生命周期 stage 模型

## 1. 数据模型

```go
type stage struct {
    name             string
    required         bool          // true: start 失败中止并回滚；false: 降级
    stopOnStartError bool          // required 且半启动也必须 Stop（当前只有 database）
    start            func(context.Context) error
    stop             func(context.Context) error
    started          bool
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
- 无 `start` 的 stage（file-store、api-token）在启动循环走到该位置时置 `started = true`；
  启动没走到该位置时不会被 Stop，保持现有 rollback 的边界。
- `started` 唯一语义：**Stop 必须运行**。degradable 失败置位；required 只有成功或
  `stopOnStartError` 才置位（audit/native/camera 现有失败路径不调用自身 Stop）。
- Stop 成功后才清零；Stop 失败保留 `started`，供「native 可能仍活跃则保留 logger」判断。

## 2. 启动

```go
func (r *lifecycleRuntime) startStages(ctx context.Context) error {
    for _, s := range r.stages {
        var err error
        if s.start != nil {
            err = s.start(ctx)
        }
        if err == nil {
            s.started = true
            continue
        }
        if s.required {
            if s.stopOnStartError {
                s.started = true // 半启动资源仍需 Stop，例如 database.Close
            }
            return r.failStart(err, r.rollback(ctx)...)
        }
        s.started = true // 降级域失败也必须 Stop（现有语义）
        r.degradedStart(s.name, err)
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
| 1 | logging | Prepare；health 降级由内部处理 | — | required |
| 2 | database | OpenAndMigrate | Close | required, stopOnStartError |
| 3 | region_config_cache | Reload | — | degradable |
| 4 | clip_policy_cache | Reload | — | degradable |
| 5 | audit | Start | Stop | required |
| 6 | network | Start | Stop | degradable |
| 7 | system_time | Start | Stop | degradable |
| 8 | system_info | Start | Stop | degradable |
| 9 | file_store | —（无 start，到达即 started） | Close | required |
| 10 | storage | RegisterWriteObserver + Start | Stop | degradable |
| 11 | person | Start | Stop | degradable |
| 12 | async_jobs | Start | Stop | degradable |
| 13 | spatial | Start | Stop | degradable |
| 14 | recording | Start | Stop | degradable |
| 15 | snapshot | Start | Stop | degradable |
| 16 | record | recordCtx + Start | cancel + Stop | degradable |
| 17 | api_token | —（无 start，到达即 started） | Close | required |
| 18 | native | queue.Start + SetNativeLogSink + engine.Start | engine optional Stop + Close → unregister sink → queue.Stop（含 pending 校验） | required, stopOnStartError |
| 19 | camera_cipher | InitCipher | — | required |
| 20 | storage_remote | SyncStore + RecoverPendingUploads | — | degradable |
| 21 | camera | Start | Stop | required |
| 22 | gb28181 | Start | Stop | degradable |
| 23 | alertpush | Start | Stop | degradable |
| 24 | algorithm | Start | Stop | degradable |
| 25 | task_worker | Start | Stop | degradable |
| 26 | http | TLS/listen/serve + level reloader | level reloader 停止 + drain + close | required |

- 条件 stage 与现有 `if r.xxx != nil` 一一对应。native 保持**一条** stage：内部 `nativeLifecycleState`
  记录 queue/sink/engine 各自的进度；Stop 按 engine → sink → queue 顺序执行且任一失败立即短路，
  与旧 `closeNative` 完全一致（engine 仍可能回调日志 sink，不能提前 unregister）。
- `stopOrder`（name 列表）：
  `http, task_worker, gb28181, camera, async_jobs, algorithm, person, spatial, alertpush, record, snapshot,
  recording, storage, file_store, system_info, system_time, network, audit, api_token, native, database`。
  `http` 的 stop 闭包内先停 `logLevelReload`，再 graceful drain + force close（保持现有顺序）。
  这样 `stopOrder` 覆盖所有带 stop 的 stage，完整性测试可表驱动检查。
- logger sync/close 仍在 `stopOrder` 之后，保留 `failStart`/`Stop` 中「native 可能仍活跃则保留 logger」的条件。

## 4. 测试兼容

现有测试直接设置/读取 readiness 字段：

- `filestore_wiring_test.go:106-110,131-134` 设置 `storageReady/fileStoreReady/cameraReady/nativeReady/databaseReady`；
- `runtime_test.go:398` 设置 `httpReady`；
- `runtime_test.go:495,1383` 读取 `storageReady/alertPushReady`。

迁移方式：

- 保留组件字段名；测试构造 `&lifecycleRuntime{...}` 后调用 `ensureStages()`，
  用测试辅助 `markStarted(rt, "storage", "database", ...)` 替代旧字段。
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
