# PRD: 宿主架构优化（父任务）

## Goal

在不改变对外行为的前提下，把 `internal/app` 从「Fx 反射装配 + 手写双轨生命周期 + 散落 setter」收敛为
**Construct → Attach → Start** 三段式显式装配，使依赖、挂接与启停顺序成为可编译、可审查、可测试的代码。

三个子任务各自独立可验证、独立回滚：

1. 去除 Fx，改为显式装配；
2. 生命周期 stage 模型；
3. 跨域 Attach 阶段。

## Background

| 编号 | 现况事实 | 证据 |
| :--- | :--- | :--- |
| F1 | Fx 仅存在于 `internal/app`，业务包零 Fx 依赖 | `grep -rn "go.uber.org/fx" internal` |
| F2 | 装配根体量大：`internal/app` 非测试 6698 行；`app.go` 1332、`adapters.go` 1288、`runtime.go` 1015 | `wc -l internal/app/*.go` |
| F3 | Fx 表面用量：29 `Provide`、26 `Module`、23 `Out`、14 `In`、4 路由值组、2 hook | `internal/app/app.go:1289` |
| F4 | 生命周期真源在 `lifecycleRuntime.stopSequence()`，Fx 只剩 runtime hook 与 task schedule worker hook | `runtime.go:568`、`app.go:656,1327` |
| F5 | 装配期有 32 个 `Set*` + 7 个 `Add*/Register*` 跨域副作用 | `grep -n '\.Set[A-Z]' internal/app/app.go` |
| F6 | 51 处 `optional:"true"`，依赖缺失退化为静默 nil | `app.go` 22 / `router.go` 10 / `runtime.go` 19 |
| F7 | 唯一业务 Fx hook 按 append 顺序先于 `runtime.Start`，schedule worker 首次 tick 可能早于 SQLite 打开 | `task/schedule_worker.go:59,76,147` |
| F8 | 生命周期测试直接构造 `&lifecycleRuntime{...}`，不依赖 Fx | `runtime_test.go:269` 等 17 处 |
| F9 | 仅有 3 个 `fx.ValidateApp` 测试依赖装配图 | `app_test.go:35`、`router_test.go:31` |
| F10 | `fx` 带入 `dig`、`multierr` 两个间接依赖 | `go.mod:21,90-91` |

## Requirements

### R1. 显式装配（子任务 1）

- 生产代码不再 import `go.uber.org/fx`；`go.mod` 移除 `fx` 与 `dig`。
  `multierr` 由 `zap` 间接依赖，不可移除，保留在 `go.mod` 的 indirect 段。
- `internal/app` 用一个显式装配入口按真实依赖拓扑构造全部领域，路由用四个显式切片。
- `ScheduleWorker` 的启停进入 `lifecycleRuntime`，首次 tick 不早于数据库就绪。

### R2. 生命周期 stage 模型（子任务 2）

- `lifecycleRuntime` 的 19 个 `xxxReady` 布尔与 19 个 `close*` 方法收敛为显式 stage 列表。
- `required` / `degradable` 成为 stage 属性，不再是散落的 if 分支。
- 启停顺序、降级与回滚语义保持不变，由现有顺序测试守护。

### R3. 跨域 Attach 阶段（子任务 3）

- 装配期一次性挂接（当前 32 个 `Set*` 中的接线部分）改为显式、一次性、可失败的 Attach API。
- 保留真正的运行时 setter（如 `SetPrimaryFace`、`SetAIPublishRate`）。
- 保留期/紧急清理编排从装配根下沉回 `record` 域，装配根只留一行挂接。
- 装配后由测试断言必需挂接全部完成。

### R4. 行为边界

- 不改 HTTP 路由、信封、错误码、配置键、SQLite schema/迁移、原生 ABI、前端、端口。
- 不改启动降级语义、`lifecycleStopOrder` 相对顺序、60s Start/Stop 预算、单二进制交付。
- 唯一允许的行为变化：`ScheduleWorker` 首次 tick 不再早于数据库打开（F7），由新增测试守护。

### R5. 门禁

- 每个子任务独立通过 `make check`；涉及 `internal/engine` 的测试必须走 `python3 native/scripts/build.py go test ...`。
- 子任务 1 完成后额外跑 `make smoke`（健康检查/SPA/404/SIGTERM）。
- 每个子任务一个可独立 revert 的提交。

### R6. 文档

- 同步 `AGENTS.md`、`.trellis/spec/architecture.md`、`.trellis/spec/backend/host-runtime-contract.md`、
  `.trellis/spec/backend/index.md` 中关于 Fx 装配的描述。

## Child Task Map

| 目录 | 交付物 | 依赖 |
| :--- | :--- | :--- |
| `12-31-explicit-assembly` | 去 Fx、显式装配、schedule worker 入 runtime、装配根拆文件 | 无 |
| `12-31-lifecycle-stage-model` | stage 列表 + required/degradable 属性 | 子任务 1 完成后开始 |
| `12-31-attach-phase` | one-shot Attach API、保留期编排下沉 | 子任务 1 完成后开始；建议在子任务 2 之后，减少同文件冲突 |

## Cross-child Acceptance

- [ ] 每个子任务各自 `make check` 绿，且提交可独立 revert。
- [ ] 三个子任务完成后，`grep -rn "go.uber.org/fx" internal cmd` 无结果；`go.mod` 无 fx/dig（`multierr` 由 zap 保留）。
- [ ] 路由四组数量与路径保持不变（子任务 1 记录基线，最终复核）。
- [ ] `runtime_test.go` 的顺序断言不变（允许为适配 stage 结构改测试构造，不允许改断言语义）。
- [ ] `make smoke` 通过；`/api/v1/health` 在 DB 与引擎就绪后返回 200。
- [ ] 装配根非测试代码不再承载记录保留期策略（子任务 3）。
- [ ] 规格与 `AGENTS.md` 不再宣称「Uber Fx 装配」。

## Out of Scope

- 引入 Wire 或其他 DI 框架/生成器（见父任务 `design.md` 的选型记录）。
- 重写领域包、拆分进程、插件化、动态模块加载。
- 修改前端、原生引擎、数据库迁移、网络/端口配置。
- 以性能为目标的改动（反射开销不是本任务动机）。

## Constraints

- 业务包继续保持零 `fx` 依赖、纯构造函数；本任务不改变该边界。
- 不把 `context.Context` 存入结构体；不新增全局可变状态。
- 装配顺序必须由依赖推导，禁止照抄当前 `Module` 声明顺序（存在反例，见子任务 1 `design.md`）。
- 每个子任务开始前读对应 `implement.jsonl` 列出的规格与 `research/` 产物。
