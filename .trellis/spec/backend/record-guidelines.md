# 感知记录、抓拍、空间画布与告警推送规范

> `internal/modules/record`（识别/告警/抓拍、证据图与保留清理）、`internal/modules/spatial`（底图与轨迹）与 `internal/modules/alertpush`（Webhook/MQTT 推送与签名媒体）核心契约。**代码权威源**：
>
> - `internal/modules/record/`（`service.go`、`ingest.go`、`events_dispatch.go`、`query.go`、`service_build.go`、`cooldown_keys.go`、`snapshot.go`、`retention.go`、`store_{retention,links}.go`、`pagination_test.go`、`algorithm_uninstall_test.go`）
> - `internal/contracts/region/filter.go`、`internal/modules/camera/stream_hub.go`、`internal/modules/storage/cleaner.go`
> - `internal/modules/spatial/`、`internal/modules/alertpush/`

---

## 1. 数据流与目标跟踪

`Runner MSG_RESULT → StreamHub 解析与区域过滤 → record.Service 持久化/抓拍 → EventHub 广播`

- **区域过滤（`internal/contracts/region/filter.go`）**：在持久化与广播前单点执行；ROI 是 allowlist（空则全放行），MASK 优先拒绝；框类按底部中心判定，分类不过滤。
- **算法归属**：AI 流按相机共享，`algorithm_id` 以结果载荷为准（缺失写 SQL `NULL`，**禁写空串**——SQLite 外键对 `""` 仍要求父行存在）。

### 目标跟踪与身份去重契约

- **`track_id` 宿主独占**：仅进程内 `(camera_id, algorithm_id, kind)` 单调自增，不进库、不回写载荷；载荷 `track_id` 仅作 `IsFaceCloseup()` 退化判据。
- **去重键前缀 `trk:`**（详见 `internal/modules/record/cooldown_keys.go`）：
  - 识别：已匹配 `rec:{cam}:trk:{id}` + `rec:{cam}:person:{person_id}` 两级抑制，陌生人 `rec:{cam}:trk:{id}:unmatched`；经原子 `AllowAllAndStamp` 允许冷却期内 `unmatched → matched` 升级并同步封锁 `:unmatched`。
  - 人体/近景：`cap:{cam}:person:trk:{id}`（回落 `face:box` / `person:box`）；车辆：`cap:{cam}:vehicle:trk:{id}` + 车牌两级 `AllowAll`；通用检测：`cap:{cam}:{label}:trk:{id}`；告警保持动作粗键 `alarm:{cam}:{label}`。
- 关联规则：IoU ≥ 0.2 主判据 + 中心距/高度比兜底，`lastSeen` 单调防倒退，TTL = `2 × CooldownWindow`。

---

## 2. 持久化、特征向量与属性合并

- **快照与弱外键**：`algorithm_name`/`algorithm_version`/`person_name`/`person_external_id`/`gallery_image_path` 均为写入时快照，算法卸载（`ON DELETE SET NULL`）后禁 join 父表补回。
- **`recognitions.feature_vector`（2048 B BLOB）隔离**：陌生人与已知人员均落盘；`ListRecognitions` **必 `.Omit("feature_vector")`**，仅详情读取；`aitypes.FaceStructureItem.FeatureVector` 标 `json:"-"`，禁广播至前端。
- **双通道属性与 `@face` 后缀（对外契约）**：人体属性与人脸属性同名标签**不得覆盖或取 max**；冲突时人脸键按字典序**循环追加 `@face`** 直至不撞（`internal/modules/record/service_build.go`）。仅单通道有值时原样返回。
- 批量写入失败时不得继续排入对应抓拍任务（防孤儿图片）。

---

## 3. 证据图生命周期与保留清理

- **后台异步抓拍**：`SnapshotStore` 队列有界（32），非阻塞、满/写门关可丢弃（读 `Dropped()`）；**仅 `alarms`/`recognitions` 触发可选 `ClipTrigger`**（`captures` 永不触发，失败只记 Warn）。
- **帧身份自证（`verifySource`）**：`snapshotJob` 带 `capture_time_ms`（首选）/`pts`（回退），与 Native 回报 `SnapshotImage.Source` 比对；滑出窗口退回**最近帧**（非最新帧）；不一致或 `Exact==false` 记 Warn 并递增 `Mismatched()`（**图照常落盘**）。
- **未注入/失败清空路径**：`SnapshotStore` 不可用或写盘失败时尽力清空记录非空路径，但调用方仍须容忍文件缺失。
- **清理归属**：常规 TTL 只删过期且**全部引用图片均已不存在**的 `recognitions`/`captures`（检查出错中止，绝不猜测）；容量淘汰走 `pending_snapshot_deletes` outbox（**禁**扫未过期全表 + `os.Stat`）；**常规清理绝不删 `alarms`**（历史告警由 `EnsureAlarmEvidenceLocks` 补 `.lock`）。仅 `emergency` 应急淘汰可按最旧删自动告警图（排 `_locked`）与独占 `evt-*.mp4` 后回调 `DeleteAlarmsByIDs`。

---

## 4. 空间画布与轨迹（`internal/modules/spatial`）

- `spatial.Start` 建 `<data-dir>/maps`（构造函数禁碰 FS）；上传 `POST /spatial/maps` 挂 `upload_routes`。
- 仅收静态图 `.png`/`.jpg`/`.jpeg`/`.webp`/`.svg`（禁动图）；`GET/HEAD /spatial/maps/:id/image` 必带 `X-Content-Type-Options: nosniff`、`Cache-Control: private, max-age=86400` 与 SVG 沙盒 `CSP: default-src 'none'; style-src 'unsafe-inline'; sandbox`。
- 轨迹聚合驻留合并窗口 `defaultDwellWindow = 30s`（严格小于才合并）；错误码加领域前缀（如 `SPATIAL_PERSON_ID_REQUIRED`）。

---

## 5. 告警多目标推送与签名媒体（`internal/modules/alertpush`）

- **实时身份与元信息**：`Dispatcher` 动态读 `DeviceIDProvider`/`HeartbeatSnapshotProvider`（身份变更触发 `RequestReload()` 刷 MQTT LWT）；`SourceResolver` 15 s TTL 短缓存，失败省略名称不丢事件。
- **SSRF、保留头与出站签名**：
  - 禁覆盖系统保留头（`ErrReservedHeaderUsed`）；Dial 前解析并校验全部 IP（**保留 RFC1918 私网**，阻断回环、链路本地/云元数据 `169.254/16`、`0/8`、组播）。
  - Webhook 附 `X-Zhulong-Timestamp` 与可选 `X-Zhulong-Signature: sha256=<hex>`（HMAC）；带凭据心跳须同源；HTTP 客户端禁 `HTTPS → HTTP` 降级、禁跨源携凭据重定向、禁 >3 次重定向及 301/302/303 降 GET；`multipart` 单图 ≤16 MiB / 单事件 ≤24 MiB。
- **草稿 `/test` 凭据隔离**：带草稿覆写的 `/test` 不污染线上健康态；**目标地址变更时严禁沿用库内已保存凭据**（防换源外泄）。
- **MQTT 要点**：可选字段用指针区分省略与清空；`ensureConnected` 以 **`IsConnectionOpen()`**（非 `IsConnected()`）判真连通；探测关 `AutoReconnect`；`filter.event_types` 只认 `{alarm, face, vehicle}`。
- **载荷 v1（`schema_version: 1`）**：事件/心跳/离线分型独立结构；入队分配单调 `seq`（探测用 `0`，LWT 省 `seq`）；无框省 `box` 禁 `[0,0,0,0]`；图片 `images{scene?,object?,reference?}` 单载体原则，`inline_max_kb`（64..8192）按 `object → reference → scene` 扣减。
- **布尔列与上限**：`AlertDestination` 布尔字段**禁写 GORM `default:true`**（见 [database-guidelines.md](./database-guidelines.md)）；更新用 `Select(...)`；目标上限 `32` 事务原子校验。
- **签名媒体（`/api/v1/media/signed/*path`）**：独立 32 B `media_url.key`（`0600`，拒 symlink）；仅放行 `snapshots/` 与单层 `faces/<file>`（**禁将 `faces/` 并入 `mediafile`**）；独立 IP 限流（`MEDIA_URL_RATE_LIMITED`）；响应带 `nosniff` 与白名单 MIME；**S3 `redirect` 预签名 TTL 必截断为 `min(exp-now, defaultTTL)`**。
- **停机窗口语义**：`alertPush.Stop` 先于 `record`/`snapshot`/`storage`（见 [host-runtime-contract.md](./host-runtime-contract.md)）；停机瞬间仍在 `pendingAlarms` 等待写盘的极窄窗口未推事件按 best-effort 丢弃（记录与证据图仍完好落盘）。
