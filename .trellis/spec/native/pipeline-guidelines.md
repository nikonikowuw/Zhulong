# 原生流水线与 RTSP 接入规范

> 节点拓扑、有界队列、零拷贝 `HardwareFrame`、无锁汇合停机与 RTSP/音频归一化契约。**代码权威源**：
>
> - 公开 ABI 与帧契约：`native/include/Zhulong/{engine.h,frame.hpp}`、`native/tests/engine_abi_test.c`
> - 节点与流水线：`native/src/nodes/{capture,decode,preprocess,snapshot,record}/`、`native/src/pipeline/`
> - 关键回归：`native/tests/{decoder_test,capture_unit_test,preview_normalizer_test,audio_normalizer_test}.cpp`、`native/tests/run_go_bridge_tests.py`

---

## 1. 节点拓扑与核心不变量

- **按需 `DecodeSession`**：仅在有 `Zhulong_CONSUMER_AI` 时创建；注销再接入必须新建实例（防已取消队列引发空转）。无活跃会话时 `acquire_frame` 须**阻塞满 timeout 再返 `false`**（判据 `DecodeSession::is_active()`）。`BoundedQueue::pop` 取消后不交残余元素，且旧句柄在锁外析构。
- **策略与 `FAILED` 流**：`Engine::acquire` 须透传 `decode_policy_`（禁默认值绕过 fail-closed）；查找时跳过 `FAILED` 流；`FAILED` 流随最后消费者立即退役（不等 8s 宽限期）并 `request_stop()` 释放解码资源，确保容量门控与 `get_decode_stats` 只计真实占用。
- **解码时间轴与返回码**：`pts_us` 映射在 `QueuedPacket::discontinuity`（经 `pending_discontinuity_` 传递）时、**关键帧门控前**清空。`send_packet`/`receive_frame` 共用 `decoder.hpp` 具名常量（`decode_ok`/`decode_again`/`decode_backend_failure`）；后端私有错误码须在内部归一化，禁外溢。`receive_frame` 不区分 EAGAIN 与 EOF，drain 后继续送包必须先 `flush()`。`IDecodeNode` 禁拷贝/移动。
- **订阅隔离与事务化**：`Stream::dispatch` 逐订阅者 `try/catch`（违约者置 `enabled=false` 静默失效，**勿**在 `Subscription::invoke` 内吞异常，测试依赖其重抛验 TLS 恢复）。订阅表更新须**先构建新快照、再移动提交**（反序会留半提交状态，见 `decoder_test.cpp` §5.2）。
- **音频纪元重锚**：视频跳变时 `AudioNormalizer` 随 `discontinuity_generation` 重锚（`base ← 音频到达 − video_epoch_arrival_us_`），防仅视频 DTS 回退时音频前跳双倍时长。

---

## 2. 有界队列与背压策略

- **Capture → Decode**（30–60 包）：满载置 `waiting_keyframe_`，丢 P/B 帧直至新 IDR 到来后 `packet_queue_.clear()`（不触取消标记）并恢复；单包解码错调 `dec->flush()`。
- **Demux → ClipRecorder**：默认 32 MiB 环形缓冲 / 16 MiB 写队列；**绝不反压**，写满即截断当前片段并标 `truncated`。
- **Decode → AI**（2–3 帧）：**丢弃旧帧（Drop Oldest）**，始终分析最新画面。

---

## 3. 零拷贝与 `HardwareFrame` 契约

- 使用 `std::shared_ptr<const HardwareFrame>` 只读共享，下游**严禁**就地改像素；硬件预处理完成即 drop 引用，禁持有至 NPU 推理。
- **负 `linesize`**：整帧判 `FRAME_FORMAT_UNKNOWN` 且不填平面指针（静默归零 stride 会错行）。
- **时间戳**：以 `raw_pts != AV_NOPTS_VALUE` 判 `has_pts`（首帧 `0` 合法，缺失置 `false`）。NV12 UV 偏移用 `y_plane_size() = stride * (vstride > 0 ? vstride : height)`。
- **资源解耦 & 锁外析构**：`mpp_buffer_inc_ref` 须校验返回值；帧资源（`AVFrame`/`MppBuffer`/`BufferGroup` `shared_ptr`）生命周期与解码器实例解耦。**丢弃/淘汰对象的析构必须在队列互斥锁外执行**（防 `release_fn` 死锁，引用自 `frame_publisher.cpp`）。

---

## 4. 无锁汇合与五步优雅停机

流程：**持锁摘出对象 → 释放 `Stream::mutex` / `Engine::control` → 锁外 `request_stop()` → 锁外 `join()` → 锁外析构**。

- **⚠️ 禁令**：严禁持 `Engine::control` / `Stream::mutex` 调用 `join()`；`on_fatal_error` 回调在解码线程内执行，禁在 `Stream::mutex` 内调 `request_stop()`（同线程自死锁）。
- **故障码不覆盖**：`Stream::capture` 收尾仅在「未记录非取消故障」时写入 `CANCELLED`，否则硬件故障会被覆盖成“受控停机”。
- **`noexcept` 线程入口自收口**：`decode_loop` / `publish_loop` / `reap` / `capture` 必须用 `try/catch` 包工作体；热路径禁 `make_unique`（用 `std::optional` 就地构造）。
- **`RetiredResources` 与锁序**：`release` / `acquire` 回滚共用 `detach_consumer_locked`；`RetiredResources` 声明在锁守卫**之前**并持 Stream `keepalive`，按 `publisher → broker → 会话 → 流` 停机。
- **Broker 锁外启动与退役串行**：`FrameBroker::start` 在 `control` 锁外执行；用 `brokers_pending` + `brokers_retiring` + `broker_settled` 保证新 broker 必等旧 broker 完成 `unlink` 后再启动。
- **查找表读写分离**：`registry_mutex` 专供只读路径拷贝 `shared_ptr`，socket 写与回调在全部锁外；写路径先 `control` 再 `registry_mutex`。
- **`Engine::stop` 与 `BoundedQueue` 析构**：锁内仅 `swap` 摘出，Reaper 先于流 `join()`；`BoundedQueue` 析构不调 `cancel()`（防 `deque` 构造抛异常穿透隐式 `noexcept`）。

---

## 5. AI 分析通道、`FramePublisher` 与视图

- **AI 禁走 `Subscribe`**：仅经 `Stream::acquire_frame` → `FramePublisher` 按 `max(sample_fps)`（跨包取 max）发布至 `FrameBroker`；`broker_->has_ready_client_or_record_drop()` 先做背压门控，仅实际 `delivered_clients > 0` 入抓拍历史。
- **两级抓拍历史**：4 帧借用环 + 淘汰期**按需物化**副本环（3000 ms / 12 帧 / 24 MiB，`SnapshotBufferPool` 复用）。淘汰时若已干净 ACK 且无检测结果，**零拷贝**直接归还（勿在发布瞬间无条件拷贝 3 MiB DMA-BUF）。未命中回退最近帧（绝非最新帧）并限频告警 `snapshot_pts_evicted`。
- **帧身份与自证（ABI v8）**：首选身份键 `capture_time_ms`（严格递增 `max(now, last+1)`，防 drain 成批同毫秒撞键），其次 `pts`；结果返回 `source_pts`/`source_capture_time_ms`/`source_exact`，`exact=false` 时宿主**必须**拒绝绑定证据图。
- **发布失败与慢消费者**：`publish_frame` 失败须完整回滚且不发 `MSG_FRAME_DISPATCH`；慢消费者发送超时走租约清算，禁无界自旋（详见 [frame-broker-ipc.md](./frame-broker-ipc.md) §6.4）。
- **停止顺序**：`FramePublisher` 持 `FrameBroker` 裸指针，任何退出路径必先 `publisher->stop()` 再停 broker；Go 侧硬约束 `camera.Stop → algorithm.Stop → native.Close`（`TestAIShutdownOrderPrecedesNativeClose`）。
- **运动检测**：发布侧每流每帧算一次（320×180 Y 平面）；**检测失败、首帧、大面积突变（>70%）一律 fail-open**；DMA-BUF 路径按行 `memcpy` 到栈缓冲再下采样。
- **分析视图（ABI v6）**：像素窗口只认**解码帧尺寸**（禁信 `codecpar`）；`view.active==true` 必物化紧打包（禁把全幅 fd 配窗口尺寸下发）；`view_snapshot` 与 `capture_time_ms` 同临界区取出；`ReleaseAIStreamSubscriber` 须先 `SetView(NULL)` 再 `Close`（防复用残留旧窗）。
- **共享内存预算**：默认 8×4 MB = 32 MB/路且 `start` 时一次分配；RK3568 `/dev/shm` 实测 976 MB（约 30 路上限），需按最坏情况核算。

---

## 6. RTSP 接入、双轨音频与静态构建合同

- **超时与取消解耦**：默认 TCP / 5000 ms open / 5000 ms idle。**空闲截止时间在派发回调返回之后刷新**（防下游慢被误判相机断流）。Go 侧 `Probe` 禁把 `ctx` deadline 折进原生 open timeout（异步取消优先）；`Acquire` 同步调用必须折叠。
- **URI 去重与 8s 宽限期**：规范化 URI 去重，消费者归零后保留 8s 宽限期可无缝复用（`FAILED` 流例外）。
- **预览整形（ABI v3，`preview_normalizer.*`）**：`pts_us`/`dts_us` 归一化、缺失参数集注入关键帧、帧分类不确定一律归 `PREDICTIVE`（只允许无条件丢 `NON_REFERENCE`）；时钟源切换（真实 DTS ↔ PTS 回退）仅 >5 s 跳变才标 discontinuity。`ZHULONG_ABI_VERSION` 与 Go `expectedABIVersion` 启动校验不匹配即拒启。
- **双轨音频（ABI v5，`audio_normalizer.*`）**：拉流用 `allowed_media_types="video+audio"`（`+` 非 `,`）；AAC 采样率/声道从 ASC 解析（勿信 `mpeg4-generic/90000`）。建连失败**仅对 `ERR_IO` 降级重开纯视频一次且不刷新 open 截止点**。首包缺 PTS 后首枚真实 PTS 到来须重锚一次；单包 ≤8 KiB、extradata ≤256 B；音频**不刷新视频空闲超时**。
- **静态 FFmpeg 与交叉链接**：固定 FFmpeg 7.1.5（SHA-256 校验，禁联网/禁系统库）；改动 `native/src/**` 后需清缓存并 `nm libZhulongEngine.a | grep` 确认符号防伪绿；**交叉编译须显式链接 `Threads::Threads`**（glibc 2.31 仍为独立 `libpthread`）。
