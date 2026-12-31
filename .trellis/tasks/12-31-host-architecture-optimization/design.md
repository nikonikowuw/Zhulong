# Design: 宿主架构优化

## 1. 诊断

本系统的架构张力集中在 `internal/app`，Fx 是放大器而不是根因。四类问题：

### 1.1 三种边共用一种表达

| 边的类型 | 例子 | 当前表达 |
| :--- | :--- | :--- |
| 静态依赖 | storage → database、record → storage | 构造函数参数（合理） |
| 晚绑定/环状挂接 | `StreamHub ↔ record`、`storage ↔ record` | 构造后 `Set*`（隐式时序） |
| 生命周期 | DB、引擎、HTTP、各域 worker | Fx hook + `lifecycleRuntime` 双轨 |

三者混在 provider 中，顺序知识只存在于书写顺序，类型系统不保护。

### 1.2 `Set*` 是静默契约

装配期 32 个 `Set*` 可覆盖、可漏调、无一次性保证。对象级环是晚绑定的合理原因
（`StreamHub` 先于 record 构造，却需要 record 作为 AI consumer；record 又依赖 StreamHub 抓拍），
但不合理的是一堆语义不同的 setter 长得一样。

### 1.3 业务策略寄居装配根

`app.go:916-993` 的 after-prune 流水线（持久化 outbox、直接删除回退、TTL 兜底）是 record+storage
的保留期策略；`app.go:450-466` 是 storage 自身的完整性编排。组合根负责接线合理，承载策略不合理。

### 1.4 生命周期双轨

`runtime.go` 已接管启停顺序与降级/回滚；Fx 仅剩两个 hook。唯一业务 hook 排在 `runtime.Start`
之前，schedule worker 首 tick 与 SQLite 打开存在竞态（`task/schedule_worker.go:76,147`）。

## 2. 目标模型

```
Construct（纯构造）
  └─ 全部领域组件，静态依赖走参数/Options，编译期校验
Attach（一次性挂接）
  └─ 跨域 hook / 环状边，显式、可失败、重复挂接报错
Start（有序 stage）
  └─ required / degradable 是 stage 属性；stop 顺序是唯一契约
```

- **Construct** 阶段禁止副作用；`provideX` 纯函数保留，`fx.Out`/`fx.In` 退化为普通结构体。
- **Attach** 阶段只做对象图连接，不启动 goroutine、不打开资源；装配完成后可断言完整性。
- **Start** 阶段是现有 `lifecycleRuntime.Start/Stop` 的模型化，不是新框架。

## 3. DI 选型记录

| 维度 | Fx | Wire | 手写装配 |
| :--- | :--- | :--- | :--- |
| 反射 | 运行时 | 无 | 无 |
| 缺必填依赖 | 启动期报错 | 编译期 | 编译期（变量未定义） |
| optional/可空 | 支持（静默 nil） | 不支持 | 调用点显式 nil |
| 路由值组 | 支持 | 需手写切片 | 手写切片 |
| 有序启停/降级/回滚 | hook 与真源冲突 | 仅 LIFO cleanup | 完全自控 |
| 生成物/工具链 | 无 | `wire_gen.go` + 工具 + 漂移检查 | 无 |
| 本系统适配度 | 差 | 只覆盖 Construct | 好 |

**决策：手写装配。** Wire 与手写生成的调用形状等价；它无法表达 optional、Attach 阶段和自定义停机顺序，
而这些正是本任务要优化的部分。触发重新评估 Wire 的条件：静态 provider 超过约 60 个、出现至少 3 个
独立注入目标（宿主/板端/离线工具）且共享 provider 集，或需要 build tag 做编译期功能裁剪。

## 4. 不改的契约

- HTTP 四路路由值组与路径、`httputil` 信封、错误码、Swagger 白名单。
- SQLite 迁移只追加；原生 ABI、`internal/engine` 边界、`PacketView`/`AIResultView` 语义。
- 启动降级：可选域失败只降级；stage 的 `started` 语义是「Stop 必须运行」。
- `lifecycleStopOrder` 相对顺序及其测试（`TestStartupRollbackSharesShutdownOrder` 等）。
- 60s Start/Stop 预算；单二进制、无 Node 运行时依赖。
- 构造函数纯净：不开文件、不分配原生状态、不绑 socket。

## 5. 迁移与回滚

| 阶段 | 提交边界 | 回滚 |
| :--- | :--- | :--- |
| 子任务 1 | 一个 PR/提交：去 Fx + 显式装配 + worker 入 runtime + 文档 | revert 提交；恢复 fx 依赖与 `Module` |
| 子任务 2 | 一个提交：stage 模型 | revert；旧 `ready` 字段与 close 方法仍在历史中 |
| 子任务 3 | 按域拆分提交，最后一个提交做装配根收敛 | 每个域提交可单独 revert；Attach API 与旧 setter 可短期并存 |

子任务 1 是后续两步的前提；子任务 2 与 3 理论独立，但按 1 → 2 → 3 执行以减少同文件冲突。

## 6. 风险与缓解

| 风险 | 缓解 |
| :--- | :--- |
| 手写顺序与 Fx 实际拓扑不一致，optional 依赖静默丢失 | `research/assembly-inventory.md` 记录真实顺序；装配后路由数量与关键 attach 断言 |
| `ScheduleWorker` 时机变化引入新行为 | 显式列入 PRD；新增顺序测试；降级语义不变 |
| 移除去 Fx 后丢失信号/退出码语义 | `main` 用 `signal.NotifyContext` + 60s 超时；启动失败 `exit 1`；`make smoke` 验证 SIGTERM |
| stage 重构破坏 17 个顺序测试 | 先写 stage 模型测试，再迁移；断言语义不改 |
| Attach 改造面过大 | 按域拆分提交，保留兼容 setter 至该域测试绿后再删 |
| `go mod tidy` 影响 go.sum | 单独提交/检查构建；不裸跑依赖 engine 的测试 |

## 7. 完成度量

| 指标 | 现状 | 目标 |
| :--- | ---: | ---: |
| `go.uber.org/fx` 生产 import | 4 文件 | 0 |
| `fx`/`dig` 依赖 | 2 | 0（`multierr` 由 zap 间接保留） |
| 装配期 `Set*` 调用 | 32 | ≤8（其余为 Attach/构造 Options） |
| `lifecycleRuntime` 行数 | 1015 | ≤650（子任务 2） |
| `app.go` 行数 | 1332 | <400（provider 按域拆文件） |
| 装配根最大单文件 | 1332 | <500 |
| 路由组数量 | public 4 / protected 15 / upload 3 / openapi 1 | 不变 |
| 记录保留期策略位于装配根 | 约 80 行 | 0（下沉 record） |
