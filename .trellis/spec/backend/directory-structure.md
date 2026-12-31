# Go 后端目录架构规范

> 模块化分包架构、各目录职责及包间单向依赖规则。

---

## 1. 目录结构 (Directory Layout)

> ⚠️ 下列「已实现」部分必须与代码保持一致；「规划中」部分为指导后续实现的约定，**功能未开始前严禁创建空目录占位**。

```text
cmd/
  Zhulong/main.go               # 极简启动入口 (调用 internal/app 启动)
internal/
  arch_test.go                  # 自动化架构守卫 (CGO/导入边界/表归属/Swagger 目录一致性)
  app/                          # 显式装配、wiring 分组、适配器与生命周期编排
                                #   app.go, compose.go, config.go, logger.go, level_reload.go, tls_config.go,
                                #   router.go, runtime.go, runtime_stages.go, media_providers.go, filestore_adapters.go,
                                #   adapters_{ai,alert,misc,record,status}.go, wiring_{ai,integration,media,platform,record}.go
  algo/                         # 算法领域分层
    catalog/                    # 算法包生命周期与静态资产管理 (验包解包、Manifest、卸载影响评估与只读快照查询)
    faceextract/                # 离线单张人脸特征提取客户端 (子进程标准流协议)
    ipc/                        # 算法 Runner 子进程间二进制 IPC 编解码与定长帧头协议
    runner/                     # 算法子进程看护与自愈调度 (Supervisor 守护、退避熔断、Runtime 磁盘布局)
  contracts/                    # 跨层纯数据契约与纯逻辑包 (仅允许依赖 internal/contracts/*)
    aitypes/                    # 纯数据契约 (InferenceResult, DetectionItem, 任务与分类模型)
    eventtypes/                 # 告警/事件共享契约类型
    region/                     # 区域策略纯逻辑 (ROI/MASK 归一化矩形校验与分析窗口 crop)
  engine/                       # Go 侧 CGO 驱动桥接包 (唯一 import "C"，隔离 C ABI，无业务逻辑)
    nativelog/                  # 有界非阻塞 Native 日志通道 (隔离实时 C++ 线程与磁盘/stderr 写 I/O)
  host/                         # 宿主系统运维域
    network/                    # 异构宿主网络配置与两阶段回滚看门狗
    status/                     # 运行态聚合与健康状态视图
    systeminfo/                 # 宿主硬件遥测 (CPU/NPU/内存/网口过滤) 与设备身份配置
    systemtime/                 # 时间同步 (NTP) 与系统时区配置
  modules/                      # 核心业务领域模块
    alertpush/                  # 告警多目标推送 (Webhook / MQTT、过滤、HMAC-SHA256 签名媒体 URL)
    apitoken/                   # 机器间 OpenAPI Bearer Token 生成、哈希存储与鉴权中间件
    asyncjob/                   # 持久化后台异步任务队列与重启孤儿恢复
    audit/                      # 操作与安全审计日志核心域 (无 HTTP/Gin 依赖)
      http/                     # 审计的 Gin 适配层 (package audithttp: handler.go, scope.go, panic.go)
    auth/                       # 单用户认证、内存 Session 与登录限流
    camera/                     # 相机管理 (主子流建模、AES-GCM 凭据加密、探活调度、StreamHub)
    clientlog/                  # 前端日志安全上报端点与字段脱敏桥接
    eventclip/                  # 事件录像片段与 event_clips 生命周期 (连续 7×24 录像尚未实现)
    gb28181/                    # GB/T 28181 SIP 信令、Digest 认证、目录同步与通道转相机
    mediafile/                  # 媒体文件只读字节层 (按相对路径取元信息与 Range 传输，无列表)
    openapi/                    # 面向第三方平台的 M2M OpenAPI 端点与上传并发限流器
      docs/                     # swag 生成的 Swagger 产物 (由 make api-docs 覆盖，禁止手改)
    person/                     # 人员与人脸底库 (persons / person_faces 一人多照 CRUD、导入导出与底库反查)
    record/                     # 感知记录与结构化报警持久化 (SnapshotStore 抓拍落盘、保留清理与轨迹查询)
    spatial/                    # 2D 空间画布底图、相机点位标定与跨镜轨迹聚合
    storage/                    # 边缘媒体存储与动态生命周期 (路径规范、statfs 水位感知、回差清理)
    task/                       # 视频分析任务管理 (Camera 与 Algorithm 绑定、调度与区域配置缓存)
      schedule/                 # 时间调度模板校验与布防时段求值纯逻辑
  platform/                     # 零业务偏见的通用基础设施层
    apperr/                     # 传输无关的领域语义错误 (Kind + 机器码 + cause)
    database/                   # SQLite 连接初始化与版本化迁移执行器 (含 embedded migrations/)
    filestore/                  # 统一可插拔文件存储层 (local / s3 / memory 后端、槽位热切换与 Key 校验)
    httpmiddleware/             # 通用 API 中间件 (Recovery, RequestID, AccessLog, CORS, MaxBodyLimit, RateLimit)
    httputil/                   # HTTP 共享工具包 (统一响应信封、泛型端点适配器、分页、i18n 与错误映射)
    idutil/                     # ULID 分布式主键生成器 (保证 SQLite B-Tree 顺序追加)
    logctx/                     # 轻量 Zap 上下文传递 (requestId / traceId / streamId，无 HTTP 依赖)
    logsafe/                    # 零业务依赖的敏感字段与 URL/凭据脱敏库
    logsink/                    # 有界轮转、异步压缩、非阻塞 resilientSink 队列与日志背压门 (Pressure)
    tlscert/                    # 纯标准库自签名 X.509 证书生成与复用 (EnsureSelfSignedCert)
    webui/                      # 内嵌前端静态资源托管 (embed.FS 与 Gin 静态托管中间件)
native/                         # C++ 流水线源码、SDK 与 C ABI (独立于 Go 源码树)
web/                            # React 前端工程根目录
```

> **提示**：新增带 `@Router` 注解的业务包后，须同步加入根目录 `Makefile` 的 `api-docs --dir` 显式白名单，否则 Swagger 文档会静默漏掉对应端点。

---

## 2. 依赖方向与单向流转铁律

```txt
cmd/Zhulong ➔ internal/app ➔ 全量领域模块、中间件与基础设施装配
  契约层铁律（由 internal/arch_test.go 守护）：
    internal/contracts/*         ➔ 仅允许导入 internal/contracts/*
  业务域单向依赖：
    internal/modules/camera      ➔ internal/{contracts/aitypes, contracts/region, modules/auth, engine, platform/idutil, ...}
    internal/modules/gb28181     ➔ internal/modules/camera   # 只向 camera 下游创建/删除通道，camera 不知 gb28181
    internal/algo/catalog        ➔ internal/{contracts/aitypes, algo/runner, modules/task}
    internal/algo/runner         ➔ internal/algo/ipc
    internal/algo/faceextract    ➔ internal/algo/runner
    internal/modules/task        ➔ internal/{contracts/region, modules/task/schedule, platform/idutil}
    internal/modules/person      ➔ internal/{modules/asyncjob, platform/idutil, platform/filestore}   # 底库照片独立根，经 filestore 读写
    internal/modules/openapi     ➔ internal/{modules/apitoken, modules/person, platform/httpmiddleware}
    internal/modules/alertpush   ➔ internal/{platform/filestore, modules/mediafile, modules/record, platform/logsafe, platform/httpmiddleware, platform/idutil}   # 严禁 import internal/modules/person（faces 读走窄接口）
    internal/modules/record      ➔ internal/{contracts/aitypes, engine, platform/idutil}   # 算法快照/底库反查经 Attach* 窄接口注入
    internal/modules/spatial     ➔ internal/platform/{apperr, database, filestore, ...}   # 相机存在性/轨迹查询经 Attach* 窄接口注入，无 CGO 依赖
    internal/modules/mediafile   ➔ internal/{platform/filestore, modules/storage, platform/httputil, platform/apperr}   # store-only；严禁 import internal/modules/camera 与 internal/modules/person
  横切基础设施单向依赖：
    internal/engine                  ➔ internal/algo/ipc, internal/engine/nativelog
    internal/modules/audit/http      ➔ internal/{modules/audit, platform/httputil}
    internal/platform/httpmiddleware ➔ internal/{platform/apperr, platform/httputil, platform/logctx, platform/logsafe}
    internal/platform/httputil       ➔ internal/{platform/apperr, platform/logctx}
    internal/modules/clientlog       ➔ internal/{platform/httpmiddleware, platform/httputil, platform/logsafe}
    零业务内部依赖基础包：contracts/*, algo/ipc, engine/nativelog, modules/task/schedule, platform/{apperr, database, idutil, logctx, logsafe, logsink, tlscert, webui}
```

### 自动化架构守卫 (`internal/arch_test.go`)

- `TestArchCGOBoundary`：仅 `internal/engine` 可 `import "C"`。
- `TestArchImportBoundaries`：锁定 `contracts/*`、`platform/*`、`modules/mediafile` 等分层与反向依赖禁令。
- `TestArchTableOwnershipAndAppPurity`：禁止 `internal/app` 直接写 SQL，并禁止新增跨包 `.Table()` / `TableName()`。当前仅保留 6 条因 SQLite 事务原子语义刻意豁免的 `readOnlyAllow`：
  - `algo/catalog/impact_store.go`（5 条：`alarms`、`analysis_tasks`、`captures`、`recognitions`、`task_algorithms`）—— 卸载弹窗单事务三表 `COUNT` 一致快照。
  - `modules/task/store.go`（1 条：`algorithms`）—— 写事务内读取 `compute_cost` 防算力预算 TOCTOU。
- `TestArchSwaggerDirParity`：守护 `Makefile` `api-docs --dir` 白名单与带 `@Router` 注解包一致。

1. **禁止反向依赖**：业务模块严禁导入 `internal/app`。
2. **中间件无业务偏见**：`internal/platform/httpmiddleware` 仅承载通用 HTTP 管道行为，可依赖 `internal/platform/httputil`、`apperr`、`logctx`、`logsafe`，严禁反向依赖 `internal/modules/camera` 等上层业务模块。
3. **禁止循环依赖**：业务模块之间严格禁止形成导入环路（A ➔ B ➔ A）；跨模块交互由 `internal/app` 适配器或窄接口解耦。
4. **底层基础无业务偏见**：`engine`、`database`、`httputil`、`apperr`、`idutil`、`logctx`、`logsafe`、`nativelog` 严禁反向导入任何上层业务模块。
5. **禁止根公共库 `pkg/`**：单机程序私有实现收敛在 `internal/`，不暴露外部库。
6. **C++ 类型不出 engine 包**：`internal/engine` 必须将所有 C 类型（`C.int`, `unsafe.Pointer`）转为 Go 原生类型，业务模块严禁 `import "C"`。
7. **审计核心无 HTTP 偏见**：`internal/modules/audit` 不得导入 Gin 或 `httputil`；Gin 中间件、Tag API 与审计 Handler 全部位于 `internal/modules/audit/http`（包名 `audithttp`）。`audit/http` 不得导入 `internal/modules/auth` 等业务包，避免 `auth ➔ audit/http ➔ auth` 环路。
8. **审计 API 仅 Handler 层调用**：Service 层不得持有 `*gin.Context`、不得导入审计包。用户操作的审计声明归属 HTTP Handler；后台事件仅可通过只含 `RecordSystem` 的窄接口记录（如 `systemtime.SystemEventRecorder`）。
9. **`internal/modules/mediafile` 禁止 import `internal/modules/camera`**：`camera` 间接依赖 `internal/engine`（CGO），一旦引入，该包及其测试将被迫走 native wrapper。它依赖 `internal/platform/filestore`（`Store` / `SplitKey` / `ValidateMediaKey`）、`internal/modules/storage`（交付模式读取；`storageMediaRootProvider` 仍供 `recording` / `record` 作 `MediaRootProvider` 适配器）、`httputil`、`apperr`，不含 CGO，因此可裸跑 `go test -race`。
