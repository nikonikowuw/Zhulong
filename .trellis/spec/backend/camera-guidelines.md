# 摄像机、实时流与 GB/T 28181 规范

> 主子流建模、凭据加密、探活、ZLM2/ZLA1 实时协议、前置裁剪视图与 GB/T 28181 信令。**代码权威源**：
>
> - `internal/modules/camera/`（`lifecycle_test.go`、`stream_hub.go`、`discovery/`）
> - `internal/modules/gb28181/`（`doc.go`、`store_test.go`）
> - `web/src/features/cameras/`、`web/src/features/live/`（`wire-parser.ts`、`stream-pool.ts`、`webcodecs-decoder.ts`、`ai-overlay-synchronizer.ts`）

---

## 1. 凭据加密、双流门禁与乐观锁

- **AES-256-GCM + `camera.key`（0600）**：库内有密文而密钥丢失时**必须阻断启动**，禁静默生成新密钥。任何复用 `camera.key` 的新域（如 GB28181 `gb_devices.encrypted_password`）必须在 `internal/app` 注册 `AddEncryptedDataProbe`。
- **双流原子门禁**：主流必填、子流可选，并发探测（3–5 s 预算），任一失败整笔回滚；FPS 缺失存未知，禁伪造。
- **正交状态与 CAS**：`enabled` / `health` / `session` 解耦；更新须带 `revision` 做原子 CAS（冲突返 `409 CAMERA_REVISION_CONFLICT`）；`PUT` 省略 `subStream` 保留原值，显式传空 `rtspUrl: ""` 解绑移除。
- **表结构与字段细节**：见 `internal/platform/database/migrations/` 与 `internal/modules/camera/`。

---

## 2. 探活与自愈调度

- **活跃预览流**：Go 侧逐包可见，250 ms 轮询，4 s 无视频包判超时重连（分发器每关键帧或 ≥1 s 节流刷新 `EvidencePacketActivity`）。
- **⚠️ 活跃 AI 分析流**：**严禁**套用 4 s 包超时（运动门控静默期无推理结果会被误杀）；以 Native 流 `FAILED`（5 s read-idle）为准。
- **空闲流**：轻量 RTSP `DESCRIBE`（60 s ±20% 抖动，**禁发 `SETUP`/`PLAY`**），连续 3 次失败标 `offline`；支持 Digest 认证（≤5 s），停机时 `SetDeadline(time.Now())` 打断阻塞。
- **宽限期禁重连**：Native `FAILED` 流在 8 s 宽限期内禁 `acquire`（会原样交回死流并续命），`ResolveAIStreamBrokerPath` 须等 `recoveryGrace` 过后重连。

---

## 3. SSE 事件流与 WS 实时推流（ZLM2）

- **SSE (`/api/v1/cameras/events`)**：路由须先于 `/:id` 注册；首条推 `snapshot`（带 `sequence`）；有界队列满即驱逐慢客户端；每 30 s 校验会话 Cookie。
- **ZLM2 协议（32 字节大端头）**：字段定义见 `internal/modules/camera/` 与 `web/src/features/live/services/wire-parser.ts`；时基归一化固定在 Native，前端禁做 `/90` 等换算，魔数/版本不符必抛错。
- **单例拉流与热保留**：`singleflight` 合并建流；$1 \to 0$ 切 `idle` 但热保留分发器（默认 10 min，**路数上限 4**，按最久空闲淘汰）。`running`/`idle` 状态切换与 SSE 广播须在 `stateMu` 内串行重核订阅数。
- **完整 GOP 补发**：锁内补发最近 IDR 至当前帧完整窗口（128 帧 / 4 MiB），**禁退化为只补单帧 IDR**；补发后 `lastProgressDTSUS` 落到 GOP 末帧；装不下整段放弃等下个 IDR。
- **DTS 背压（非包数）**：`最新帧.dtsUS - 上次写出.dtsUS > 500ms` 时整段丢积压并置 `needsKey` 等下个 IDR；**禁挑帧丢 P 帧，禁因慢踢连接**（防重连风暴）。
- **起播拆解与探测兜底**：对比 Native `rtsp_startup_timing` 与 Go `preview first frame written`；快速探测档（128 KiB / 300 ms）失败须关闭重连并用兼容档（1 MiB / 1 s）重试一次，勿直接判相机故障。

---

## 4. 按需音频通道（ZLA1）

- **能力帧**：预览 WS 建连后、注册客户端与发二进制帧**之前**同步发一次 `stream_info` 文本帧（先等 `capabilityReadyTimeout = 2s`，防异步未就绪把有声相机永久标成哑巴）；`config` 为 ASC 的 base64。
- **独立通道（`/audio/ws`）**：20 字节 ZLA1 大端头（`pts_us` int64 同源时间轴）；**按登录会话 SHA-256 前 16 位隔离**（禁打 token 原文），同会话接管关旧 `4001`、全局上限 8（超限 `4002`，接管不受限）、队列 48 帧满关 `4003`、无音轨 `4404`。
- **硬隔离**：音频独立消费者与 `engine.Stream` 句柄（`Subscribe` 拒混订双轨）；关闭顺序固定 `连接 → 订阅排空 → 流引用 → 注册表`。

---

## 5. 前端播放器、AI 叠加层与设备发现

- **连接池 (`stream-pool.ts`)**：按 `${cameraId}:${role}` 引用计数复用，归零 3 s 防抖关连；**无限退避重连（1 s→16 s）+ 0.5–1.0 抖动**；`0→1` 时 `error`/`closed` 必重连。
- **WebCodecs (`webcodecs-decoder.ts`)**：`configure` **必显式声明 `format: 'annexb'`**（Safari 默认 `"avc"` 会报错）；H.265 compatibility 字段须 32 位位反转；过预热帧 + 持续拥塞才整段跳 IDR；`restartKey` **禁绑 `showAIOverlay`**；每帧必 `frame.close()`。
- **AI 叠加层**：Native 注入同源 `pts_us`；`StreamHub.consumeAIResults` 必先非阻塞广播 `eventHub` 再同步落库/抓拍；主流抬高调度延迟对齐 `VideoFrame.timestamp`，子流回退墙钟。
- **前置裁剪视图 (`StreamHub`)**：`CropFor` 失败保留当前视图；**非订阅路径禁拉起拉流**；`applySem` 锁外串行化 `CropFor`+`SetView`；`consumeAIResults` 在 `region.Filter` 前单点逆映射；`ReleaseAIStreamSubscriber` **先 `SetView(nil)` 再 `Close`**。
- **ONVIF 发现**：纯 Go WS-Discovery（`239.255.255.250:3702`），`singleflight` + 5 s 缓存，路由先于 `/:id`；入库仍走双流原子探测门禁。

---

## 6. GB/T 28181 国标信令 (`internal/modules/gb28181`)

- **单向解耦**：`gb28181 ➔ camera`（窄接口），信令绝不触媒体流/CGO；`PUT /gb28181/config` 不热重载，以 `restartRequired` 提示重启。
- **安全与生命周期**：`encrypted_password` 复用 `camera.key`（无 `json` tag + 注册 `EncryptedDataProbe`）；管理端挂 `protected_routes`；`Start` 为**可降级子系统**（绑定失败不阻断控制台）；启动调 `ResetOnlineStates` 清陈旧态；停机 `gb28181.Stop` 必先于 `camera.Stop`（见 [host-runtime-contract.md](./host-runtime-contract.md)）。
- **未实机验证假设**（详情见 `internal/modules/gb28181/doc.go`）：下行 `MESSAGE` 寻址、下行 `401/407`（暂不支持平台 Digest）、`verifyDigestURI` 仅验 `user`、HMAC 时效 Nonce、Catalog `SumNum` 完成判定——联调异常优先核对这些项。
