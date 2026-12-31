# 边缘存储、可插拔 Filestore 与只读媒体字节层规范

> 涵盖 `internal/modules/storage`（水位与防穿透熔断）、`internal/platform/filestore`（Local/S3/Memory 抽象与热切换）、`internal/modules/mediafile`（只读 Range 传输与 `os.Root` 防护）。**代码权威源**：
>
> - `internal/modules/storage/`（`gate.go`、`cleaner.go`、`service.go`、`inspector_fallback.go`）
> - `internal/platform/filestore/`（`types.go`、`key.go`、`manager.go`、`local.go`、`s3.go`、`memory.go`）
> - `internal/modules/mediafile/`（`handler.go`、`service.go`）、`internal/app/media_router_test.go`

---

## 1. 媒体目录、外挂盘防穿透与读/写分离

- **目录与命名约束**：媒体根下仅含 `recordings/`、`snapshots/`、`exports/`；底库 `faces/`（`<data-dir>/faces`）与 `maps/` 是**独立根，严禁并入 `mediafile` 白名单**。
  - **⚠️ 事件录像连字符铁律**：使用 `evt-{clip_id}.mp4`（**禁用 `evt_`**），因为 `cleaner.go` 的 `mediaPrefix` 按首个 `_` 分组，用 `_` 会让一把 `.lock` 锁死整天片段。
- **写侧熔断（`EmergencyGate.CanWrite()`）**：外挂盘 `st_dev` 回落为根分区 `/`（掉线裸退）、只读挂载、可用率 ≥ `EmergencyStopPercent`（默认 95%）或可用空间 < `EmergencyStopMinMB`（默认 2048 MB）时立即停写，防填满 eMMC 变砖。root 运行时 ext4 常令 `Bavail == Bfree`，仍须靠 `EmergencyStopMinMB` 兜底。
  - `EmergencyStopMinMB × 1.25` 须小于卷容量；运行期若仍不可行，Phase 2 直接停并记 `candidates_exhausted`，不得为不可能的目标清空未过期媒体。
  - 熔断期间仍执行清理；应急止点必须**同时**满足 `free >= minMB × 1.25` **且** `usage < highWatermark`。
  - `RegisterObserver` 为追加式边沿通知（锁外回调）；宿主借此把运行日志地板抬到 `warn`。
- **读侧掉盘校验（严禁复用 `CanWrite()`）**：空间熔断、只读挂载、媒体根本来就在根分区时，**读取必须放行**。
  - **禁止**读 `storage.Service.expectedDeviceID`（未导出且默认 0）；须由 `localRootHandle` 自采 `selfDev`，仅「原本非根设备，现解析为根设备」时返 `503 MEDIA_ROOT_UNAVAILABLE`。
  - `InspectFS`（读 `/proc/mounts`）只在建/换句柄时执行一次；每请求只做 `fstat` 比对 `st_dev`（`Stat_t` **只比 `Dev` 字段**，禁结构体 `==`）。
  - 非 Linux 使用合成遥测（`deviceTelemetryIsReal == false`）或 `hasDev == false` 时必须跳过判定，防止假掉盘。

---

## 2. 双水位回差清理引擎（`internal/modules/storage/cleaner.go`）

- **回差与步进流控**：高水位（默认 90%）唤醒、低水位（默认 80%）休眠，保留 ≥5–10% 缓冲带防 I/O 震荡；每删一批主动让渡休眠避让 `jbd2` 锁；Phase 2 止点只走轻量 `statfs`（严禁每批扫 `/proc/mounts`）。
- **三阶段淘汰**：
  1. **Phase 1**：超期 TTL 出清（`exports` → `recordings` → `snapshots`）；低水位下自动清理不启动，TTL 是上限而非到点必删。
  2. **Phase 2**：容量压力 FIFO 淘汰未过期录像 → 普通快照；进入前先判止点（健康盘 `manual` 不先删）。快照按记录组原子删除，全删完才通知 DB 级联。
  3. **Phase 3（仅 `emergency` 且 Phase 2 已 `candidates_exhausted`）**：按 mtime 淘汰确实属于 `alarms` 表的自动告警快照及其独占 `evt-*.mp4`；**人工 `_locked` 与非 `alarms` 表的 `.lock` 永久豁免**；`ReferencedClipIDs` 出错必须 fail-closed 跳过删片段。
- **库表行解耦**：`storage` 只删文件、不依赖 `record`；普通行由 `record.RetentionPruner` 与 `pending_snapshot_deletes` outbox 处理（禁「全表扫 + `os.Stat`」误删在飞抓拍）；Phase 3 告警行经 `SetAfterEmergencyAlarmPrune` 回调并强制写 WARN 与审计。

---

## 3. 统一可插拔文件存储（`internal/platform/filestore`）

- **边界**：不依赖 `engine`/`camera`/业务域；SQLite、密钥（`camera.key`/`media_url.key`）、证书、日志、算法包与录制暂存 `.part`/Spool 始终留本地磁盘。
- **并发热切换**：`Manager` 用读写锁 + 引用计数槽位（`managerSlot`），旧槽位等在途操作归零再关闭；键校验走 `ValidateKey` / `ValidateObjectKeyForWrite`（拒绝空键、前导 `/`、`.`/`..`、反斜杠与空段）。
- **读优先级链**：`spool` → `primary`（S3/Local）→ `fallback`（`LocalFallback=true` 时读旧本地根）。事件片段收尾标 `pending`，上传校验成功后才改 `uploaded` 并删 Spool。
- **S3 清理与安全红线**：
  - 启用 S3 后由 **SQLite 索引驱动**（`storage_backend = 's3'`），**严禁 `ListObjectsV2` 全桶扫**；`EvidenceGuard` fail-closed。
  - `SecretAccessKey` 经 AES-GCM 加密持久化，API 仅返 `hasSecretAccessKey`（留空保持原值）；日志/审计/错误必须剥离明文 Secret 及预签名查询参数（`X-Amz-Signature` 等）。
- **投递模式**：默认 `proxy`（宿主代理 Range）；可选 `redirect` 仅对 `!ExistsInSpool && ExistsInPrimary` 签发 `302` + `Cache-Control: no-store`，其余自动回落 `proxy`。

---

## 4. 只读媒体字节层（`internal/modules/mediafile`）

- **定位与禁令**：只按相对路径提供元信息与 Range 裸字节，**严禁 `ReadDir` / 目录列表 / 缩略图 / 解码 / 建表 / 审计**（Range 有放大效应会挤爆 `DefaultMaxEntries = 5000` 审计表）；`internal/modules/mediafile` **严禁 import `internal/modules/camera`（会拖入 CGO 引擎）或 `internal/modules/person`**（须能裸跑 `go test -race`）。
- **存相对路径契约**：事件表存相对路径（如 `snapshots/...`），严禁存绝对路径或 URL；`contentUrl` 在响应投影时派生。`person_faces.image_path` 存裸文件名，走独立端点与签名路由，不走 `/media/content/*`。
- **四层路径防护**（缺一不可）：
  1. 形态校验：拒空串（`GET /media/content/` 剥 `/` 后为空）、NUL、超 512、绝对路径、`.`/`..` 段（禁 `filepath.Clean` 后放行）；
  2. `os.Root`（逐组件 `openat` + `O_NOFOLLOW`）：**相对符号链接放行、绝对目标链接（即使在根内）拒绝**；`Root.Open` 对目录不报错，须显式判 `info.IsDir()`；逃逸错误含 `path escapes from parent`（未导出哨兵，须有文案回归测试），`ENOENT` 型归 404 不泄露存在性；
  3. `st_dev` 掉盘穿透（见 §1）；
  4. 顶层白名单仅 `recordings` / `snapshots` / `exports`。
- **HTTP 与 Range 陷阱**：
  - **必须显式注册 `HEAD`**（Gin 不从 GET 派生 HEAD）；
  - 全部校验先于 `http.ServeContent`（**禁用 `c.File()`**）；成功体为裸字节，416 为标准库 `text/plain`，其余错误为 JSON 信封；
  - **MIME 白名单**：`mediafile.SafeContentType` 仅放行 `mp4`/`jpg`/`jpeg`/`png`/`webp`，其余 `application/octet-stream` + `Content-Disposition: attachment`；**无条件** `X-Content-Type-Options: nosniff`；不加长 `Cache-Control`；
  - 标准库 Range quirks：`bytes=abc` → 416、`bytes=-0` → 206 零字节体、上界越界静默截断、`If-Range` 不匹配 → 200（非 412）；
  - `MEDIA_ROOT_UNAVAILABLE` 一律用 `apperr.Unavailable(...)` 映射 **503**（勿用 `Internal` 覆写）；`Store == nil` 按 503 报装配缺陷。
- **审计边界测试**：须挂真实 router + `audithttp.Middleware` + `audit.Service`，`Stop(ctx)` 排空后再断言，并保留写端点对照组（参考 `internal/app/media_router_test.go`）。
