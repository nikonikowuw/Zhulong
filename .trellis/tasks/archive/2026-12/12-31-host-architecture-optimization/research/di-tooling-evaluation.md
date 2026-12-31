# Research: Fx / Wire / 手写装配选型

## 1. 结论

本系统采用**手写显式装配**。Wire 只解决「不用反射 + 编译期检查」，而这两点不是本系统的主要问题；
Wire 无法表达 optional 依赖、晚绑定 Attach 和自定义停机顺序，因此在本系统上生成的只是等价于手写的
直线调用，却额外引入生成物与工具链。

## 2. 评估维度

| 维度 | Fx | Wire | 手写 |
| :--- | :--- | :--- | :--- |
| 运行时反射 | 有 | 无 | 无 |
| 缺必填依赖 | 启动期 | 编译期 | 编译期（变量未定义） |
| 依赖环 | 启动期报错 | 拒绝 | 构造环需显式晚绑定 |
| optional/可空注入 | `optional:"true"`，静默 nil | 不支持 | 调用点显式 nil |
| 值组 | 支持 | 需手写切片 | 手写切片 |
| 启动/停止顺序 | hook，append 顺序 | 仅 LIFO cleanup | 完全显式 |
| 降级/回滚 | 需绕过 | 不支持 | 完全自控 |
| 生成物/工具 | 无 | `wire_gen.go` + `wire` 工具 + 漂移检查 | 无 |
| 图规模适应 | 大图 | 大图、多注入目标 | ≤约 60 provider |

## 3. 本系统的事实

- provider 约 26 个模块、29 个 Provide，静态、全部编译进单一二进制。
- 生命周期真源已手写（`runtime.go:568`），Fx 只剩 2 个 hook。
- 51 个 optional 标签中，生产路径几乎全部有值；optional 主要服务测试与降级启动，不是图上的可选边。
- 存在对象级环：`camera.StreamHub ↔ record`、`storage ↔ record`、`camera ↔ gb28181`（probe）。
  DI 工具（Fx/Wire）都不能构造环，这些边无论如何都要晚绑定。
- 装配期 32 个 `Set*` + 7 个注册调用；真正的运行时 setter（如 `SetPrimaryFace`）只占少数。

## 4. 为什么不选 Fx

- 生命周期所有权已经迁移到 `lifecycleRuntime`，Fx 的 hook 与真源冲突（schedule worker 抢跑 DB）。
- `optional:"true"` 把缺依赖变成静默 nil，重命名/移动类型不会编译失败。
- 静态图 + 单一注入点，运行时图构建没有换取收益。

## 5. 为什么不选 Wire

- Wire 的产物是「构造调用 + LIFO cleanup」。本项目的停机顺序不是构造逆序
  （gb28181 后构造先停；camera → algorithm → native 是业务契约），cleanup 用不上。
- Wire 不支持 optional；用 provider set / build tag 表达会引入多注入器复杂度。
- Attach 阶段、降级、回滚仍需手写；Wire 只覆盖 Construct，收益与手写等价。
- 成本：生成文件进入 review、工具版本固定、CI 漂移检查。
- 何时重新评估：provider > 约 60；出现 ≥3 个注入目标（宿主/板端/离线工具）共享 provider 集；
  需要编译期功能裁剪且 provider set 足够大。

## 6. 手写装配的约束（必须遵守）

- 顺序由依赖推导，不照抄 Module 列表（反例见 `assembly-inventory.md` §2、§6）。
- 必填依赖用函数参数/局部变量传递；optional 在调用点显式决定 nil。
- 每个 provider 的纯函数边界不变；副作用集中在构造后的 Attach 与 Start。
- 用编译期变量使用 + 装配测试补足「忘记调用某个 provider」的缺口。
