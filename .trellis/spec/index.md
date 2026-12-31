# Zhulong 项目工程规范总览

> Zhulong（基于深度学习的轻量化网络视频录像机 NVR）全链路架构契约、编码守则与质量标准。

---

## 1. 规范导航地图

| 分层 | 规范入口 | 核心覆盖范围 | 查阅时机 |
| --- | --- | --- | --- |
| **系统架构** | [architecture.md](./architecture.md) | 稳定拓扑、交付模型、当前实现边界与跨层职责 | 跨层设计与全局规划 |
| **跨语言命名** | [naming-guidelines.md](./naming-guidelines.md) | 文件、CLI 命令/参数、函数/方法、变量及领域术语 | 新增、重命名或评审标识符时 |
| **全栈质量门禁** | [quality-and-gates.md](./quality-and-gates.md) | `make check` / `go-check` / `frontend-check` / `native-test` / `api-docs --dir` 单一来源 | 构建、验证与发版前 |
| **Go 后端** | [backend/index.md](./backend/index.md) | 横切架构规范（HTTP/DB/错误日志/宿主）与核心业务域契约 | 编写或评审 Go 代码 |
| **原生 C++/CGO** | [native/index.md](./native/index.md) | C ABI/CGO、流水线与 RTSP 接入、算法 SDK、FrameBroker IPC、硬件后端 | 音视频、推理及 CGO 开发 |
| **React 前端** | [frontend/index.md](./frontend/index.md) | shadcn-admin 控制台、TanStack Router/Query/Table、OKLCH 主题与三语 i18n | 编写或评审前端组件 |
| **思考指南** | [guides/index.md](./guides/index.md) | 跨层数据流排查清单、代码复用与单一真实源原则 | 跨多层或抽公共能力时 |

---

## 2. 全局核心铁律

1. **方案 A 单主程序交付**：前端构建产物 `//go:embed` 内嵌至 Go 二进制；C++ 引擎内联链接；允许依赖宿主 Linux 动态库（glibc/NPU 驱动）；SQLite 与录像外置。
2. **Go 业务能力分包**：按业务域划分，遵循单向依赖且禁止循环依赖；具体模块见 [Go 后端规范](./backend/index.md)。
3. **显式装配与生命周期编排**：构造函数保持纯粹，由 `internal/app` 的 `New` 按依赖拓扑直线装配、`lifecycleRuntime` 统一启停；**启动时必须先自动执行版本化 SQLite 迁移**，成功后方可放行 HTTP 流量与启动 Pipeline。
4. **统一响应信封与后端 i18n**：所有 JSON 响应必含 `{ code, message, data }`，HTTP 422 字段校验错误可附加 `details`；错误时 `data: null`。后端按 `Accept-Language` 翻译顶层与字段级消息；底层细节在服务端 Zap 日志中严格脱敏。
5. **C ABI 绝对隔离**：CGO 仅通过 `include/Zhulong/engine.h` 交互（不透明句柄）；C++ 异常绝对禁止穿越 C ABI；内存遵循“谁分配谁释放”。
6. **前端核心约定**：函数组件与 Hook、严格类型、服务端状态归 TanStack Query、表格 URL 状态同步及英/简中/繁中三语支持。
7. **必要注释**：注释应说明代码本身无法清楚表达的意图、关键约束或非显而易见行为（如所有权、生命周期、并发与错误语义），不得逐行复述实现；实现变化时同步更新或删除过期注释。

---

## 3. 仓库现状与规划约定区别

- **仓库客观事实**：`go.mod` 声明模块 `github.com/nikonikowuw/Zhulong`。Go 业务域、数据库迁移、原生 Engine 与前端宿主均已有实现；当前模块边界见 [Go 后端规范](./backend/index.md)、[原生规范](./native/index.md) 与 [前端规范](./frontend/index.md)，不要在总览中维护易过时的包清单或迁移编号。
- **本规范定位**：目录树与代码示例是**契约**，但**已实现的部分必须与代码保持一致**——发现文档落后于实现（模块清单、迁移编号、表结构、契约字段）时应即时修正文档，而不是让文档保持"看起来已实现"或"尚未开始"的错误状态。
- **禁止空目录占位**：切勿在开发具体功能前预先创建空目录或占位文件。
