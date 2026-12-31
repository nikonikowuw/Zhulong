# FrameBroker、底库同步与推理结果 IPC 契约

> 从 [algo-plugin-contract.md](./algo-plugin-contract.md) 拆出的跨进程通信部分，保留 §6–§9 编号以便引用。**代码权威源**：
>
> - IPC 协议与 FrameBroker：`native/src/algorithm/ipc/`、`native/sdk/src/internal/{motion_gate,gallery_parser}.hpp`、`native/sdk/include/zhulong/runtime/gallery_registry.hpp`
> - Go 侧广播与契约：`internal/algo/runner/`、`internal/engine/broker.go`
> - 关键测试：`native/tests/{frame_broker_test,motion_gate_test}.cpp`

---

## 6. FrameBroker 与共享内存租赁

- **只读映射与代次防 ABA**：主进程独占创建 POSIX SHM（`/zhulong_shm_<stream_id>`），算法进程只读 `PROT_READ`；槽位状态 `FREE → WRITING → LEASED → FREE`，归还必须校验 64 位 `generation`（不匹配静默丢弃旧 ACK）。
- **背压与容量门禁**：`in_flight_count` 满载丢最新帧（Drop Latest）；`publish_frame` **在任何 `memcpy` 前**校验 `payload <= slot_size`，失败走 `fail_publish()` 完整回滚且**绝不发 `MSG_FRAME_DISPATCH`**（防新 `pts` + 旧画面）。畸形 ACK **先校验 `slot_index` 越界再扣配额**。子进程断开/POLLHUP 时立即回收全部在途租约。
- **可观测与排序**：`Zhulong_stream_get_broker_clients` 一次调用返回截断后条目 + 真实总数（按 `client_id` 升序）；流无 AI 消费者返 `ERR_NOT_FOUND` 而非 0 客户端；锁序 `control → broker mutex_`，Go 侧在锁外调用。

### 6.4 IPC 对齐、前缀兼容与 Socket 鲁棒性

- **`FrameDispatchMsg`（184 字节，8 字节自然对齐）**：追加字段**只能落在尾部**（前 96 字节兼容旧宿主/新 Runner 双向版本偏斜，统一经 `gate::decode_frame_dispatch` 解码；**禁**改回 `payload.size() >= sizeof(FrameDispatchMsg)`）。
- **双向 64 KiB 门禁**：收发两侧均硬校验 `MAX_IPC_PAYLOAD_SIZE = 64 KiB`（与 Go `MaxIpcPayloadSize` 一致）。
- **⚠️ `write_all` 的 `EAGAIN` 必有界等待**：阻塞 socket + `SO_SNDTIMEO(50ms)` 下，`EAGAIN` 是超时而非重试；须走 `poll(POLLOUT, timeout)`，**禁 `continue` 自旋**（否则会连带挂死持 `Engine::control` 锁的 `broadcast_ai_message`）。
- **DMA-BUF `SCM_RIGHTS`**：`FrameDispatchMsg.reserved_fd` 恒为 `-1`（**严禁**接收端回退读它）；真实 fd 只经 `SCM_RIGHTS` + `FD_CLOEXEC` 传递，发完 `MSG_FRAME_ACK` **立刻 `close`**。
- **CPU Cache 同步守则**：CPU 访问前 `DMA_BUF_IOCTL_SYNC` `START`，外设读取前 `END`。无 `/dev/dma_heap` 时透明降级纯 SHM。
- **运动门禁（`motion_gate.hpp`）**：仅 `has_motion == 0` 跳过推理（其余一律放行）；跳过路径**不得先 `mmap`/`SYNC`**，须归还租约并在有目标→无目标首帧补发消失信标。ROI 预门禁**尚未实现**（`motion_boxes` 暂无消费者）。
- **分析视图语义**：帧尺寸已为裁剪后视图，插件禁假设与相机分辨率一致；原样回传 `capture_time_ms` 供宿主判窗口代次；归一化坐标相对于视图，宿主负责逆映射。

---

## 7. 底库热更新与共享注册表

- **路径与握手上限**：`id`/`version` 匹配安全正则；`name` UTF-8 ≤ **32 字节**（防 `HandshakeReq.client_name[32]` 静默截断碰撞）。特征字段统一为 `features`。
- **字节数分片 & 可靠投递**：单包上限 64 KiB，Go 按实测字节切分（`90% × MaxIpcPayloadSize`，禁固定按条数）；任一分片投递数 `== 0` 即失败重试（`Supervisor.pushGalleryUntilDelivered`，60×500 ms，每次重取快照换新 `sync_id`，`gallerySyncMu` 防多阶梯交错），并辅以 30 s 周期对账。`MSG_GALLERY_ACK` 目前仅 Runner 自校验，Go 不消费。
- **分片聚合幂等**：`accumulate_sync_shard` 必验 `shard_index ∈ [0, shard_total)` 且重复分片跳过 `collected_items.push_back`（只靠 `set.insert` 会导致底库重复膨胀）。
- **身份分列**：载荷 `person_id` 恒取对外业务键原值，**绝不写入 `recognitions.person_id` 外键列**（落库由 `matched_face_id` 反查内部主键，外部键快照存 `person_external_id`，见 [database-guidelines.md](../backend/database-guidelines.md)）。
- **`GalleryRegistry` 作用域**：进程内静态链接产物单例（**非跨镜像共享**），快照按 `face_id` 升序；`GalleryIndex` 只作纯转发门面，禁留第二份副本。

---

## 8. 硬件后端

编译配置与真机规约见 [hardware-backends.md](./hardware-backends.md)。

---

## 9. 推理结果上报（`MSG_RESULT = 7`）

- 复用同一 Unix Socket，先 `MSG_RESULT` 后 `MSG_FRAME_ACK`；载荷含 `stream_id`、`pts`、`capture_time_ms`、`cost_ms`、`algorithm_id`（载荷优先、缺失回退宿主参数）、`matched_face_id` / `candidates[].face_id`；坐标恒归一化 `[0,1]`。
- **防洪峰两态机**：连续空帧静默；有目标→无目标首帧必发空目标**退出信标**（清前端幽灵框）。
- **内存与背压**：`api.result_release(result)` 同步调用，禁留异步指针；Go 回调同步 `C.GoBytes` 深拷贝，令牌用 `cgo.Handle`；Go `AIResultSubscription` 满 32 帧丢最旧并计数。
- **e2e 测试时序（`frame_broker_test.cpp`）**：`waitpid` 返回不代表 detach 读线程已完成回调，须**有界轮询**标志位，且**先 `broker.stop()` 等读线程退出再读捕获字符串**。`assert` 依赖 `CMakeLists.txt` 的 `ASSERT_TEST_TARGETS`（`-UNDEBUG`）；新增用例先 grep 占用 `stream_id`。
