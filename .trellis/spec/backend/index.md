# Go 后端开发规范总览

> Zhulong Go 业务服务架构、编码规约、数据库与质量标准。本目录分为**基础与横切规范**、**业务域契约**两类；全栈构建与验证命令统一见 [quality-and-gates.md](../quality-and-gates.md)。

---

## 1. 规范索引

### 基础与横切

| 规范指南                                                   | 核心内容                                                                                                 |
| ---------------------------------------------------------- | -------------------------------------------------------------------------------------------------------- |
| [目录架构](./directory-structure.md)                       | 业务能力模块分包、包依赖方向与路径规划                                                                   |
| [跨语言命名规范](../naming-guidelines.md)                  | 文件、CLI 命令/参数、Go 标识符及领域术语                                                                 |
| [宿主启动、显式装配与运行合同](./host-runtime-contract.md) | CLI、health/SPA/API 隔离、迁移、启动回滚与停机顺序（含原 `dependency-injection`）                        |
| [HTTP API、Swagger 与中间件](./http-api-guidelines.md)     | Gin 路由、响应类型命名、Swaggo 文档、中间件分层与 1 MiB `MaxBodyLimit`（含原 `middleware-guidelines`）   |
| [认证、OpenAPI 与异步任务](./authentication-guidelines.md) | 单用户认证/Session、M2M Bearer/上传并发限流、`asyncjob` 状态机（含原 `openapi-and-asyncjob-guidelines`） |
| [数据库与版本化迁移](./database-guidelines.md)             | GORM+SQLite、WAL/Pragma、启动自动迁移、事务约束、`AutoMigrate` 禁令                                      |
| [错误处理与统一契约](./error-handling.md)                  | `AppError` / `apperr` 结构、必需三字段与 422 `details`、模块化 i18n 字典与脱敏                           |
| [结构化日志规范](./logging-guidelines.md)                  | Uber Zap、`logctx` / `logsafe` / `nativelog` / `clientlog`、强类型字段与脱敏                             |
| [Go 并发约束与测试接线](./quality-guidelines.md)           | `-race`、反模式、审计中间件接线、组件包构造期捕获与 GORM 回调注错                                        |

### 业务域契约

| 规范指南                                                | 核心内容                                                                                             |
| ------------------------------------------------------- | ---------------------------------------------------------------------------------------------------- |
| [存储、Filestore 与媒体字节层](./storage-guidelines.md) | `statfs` 水位清理、Local/S3/Memory 热切换与只读 Range 传输（含原 `filestore`、`mediafile`）          |
| [摄像机与 GB/T 28181](./camera-guidelines.md)           | 主子流建模、AES-GCM 凭据、探活状态机、SIP 信令接入与互操作假设（含原 `gb28181`）                     |
| [感知记录、空间画布与告警推送](./record-guidelines.md)  | 推理结果过滤、抓拍记录、2D 底图/轨迹聚合、Webhook/MQTT 推送与签名媒体（含原 `spatial`、`alertpush`） |
| [算法包交付与视频分析任务](./algorithm-guidelines.md)   | 算法包拓扑、manifest/验包门禁、任务调度、算力预算与区域联动（含原 `task`）                           |

> **基础工具包索引**：`internal/platform/apperr` → [错误处理](./error-handling.md)；`internal/platform/logctx` / `logsafe` / `nativelog` / `clientlog` → [结构化日志](./logging-guidelines.md)；`internal/platform/idutil` → [数据库规范](./database-guidelines.md)；`internal/modules/apitoken` → [认证与 OpenAPI](./authentication-guidelines.md)；`internal/algo/faceextract` → [CGO 契约](../native/cgo-contract.md)。

---

## 2. 开发前检查清单 (Pre-Development Checklist)

- [ ] **业务模块内聚与单向依赖**：归入对应 `internal/<module>`，不反向引用 `internal/app`，无循环依赖。
- [ ] **装配纯粹性**：业务构造函数为纯函数；跨域 `Set*` 只经 `internal/app` 装配点接线，不侵入领域构造函数。
- [ ] **统一响应与中间件**：遵循 `{ code, message, data }`（仅 422 可带 `details`）；API 中间件仅挂 `/api/`；大体积上传走 `upload` 路由切片而非 `protected`（避开 1 MiB `MaxBodyLimit`）。
- [ ] **Context 类型安全与错误脱敏**：私有 key + Accessor；底层 SQLite/CGO cause 仅落服务端日志。
- [ ] **严禁 `AutoMigrate`**：Schema 变更只追加递增迁移 SQL，绝不改已应用脚本（见 [database-guidelines.md](./database-guidelines.md)）。
- [ ] **对外业务键与 Swagger 白名单**：对外业务键非空/唯一/不可变；新增带 `@Router` 包须同步 `Makefile` 的 `api-docs --dir`（见 [quality-and-gates.md](../quality-and-gates.md)）。
- [ ] **文档同步**：改动契约时同步更新对应规范。

---

## 3. 质量验证命令

统一入口与细则见 [quality-and-gates.md](../quality-and-gates.md)；后端检查：`make go-check`。
