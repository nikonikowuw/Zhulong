# CGO 跨语言交互与内存安全契约

> Go 与 C++ 引擎的 CGO 边界、句柄租约、锁序、ABI v5/v6/v7 与离线人脸特征提取子进程协议。**代码权威源**：
>
> - 公开纯 C ABI：`native/include/Zhulong/engine.h`、`native/tests/engine_abi_test.c`
> - Go 桥接包：`internal/engine/`（`engine.go`、`handle_lease.go`、`probe.go`、`broker.go`、`stream.go`、`subscription.go`、`ai_subscription.go`、`queue_core.go`、`clip.go`）
> - 离线特征提取：`internal/algo/faceextract/`（`client.go`、`decode.go`）

---

## 1. 指针、句柄与内存所有权

- **纯 C ABI + 谁分配谁释放**：`C.CString` 必配 `defer C.free`；批处理调用，禁逐像素/逐框跨 CGO。
- **`cgocheck` 红线**：传给 C 的内存禁含 Go 指针；C 返回后禁留 Go 指针；切片同步传参后加 `runtime.KeepAlive`。
- **职责与 nil ctx**：`internal/engine` 只管流媒体/抓拍（人脸特征提取已迁至 `internal/algo/faceextract`）；所有导出方法要求非 nil `context.Context`。
- **统一句柄租约 (`borrowHandle`)**：跨 CGO 访问必经 `borrowHandle(handleRequirement)` 在 `handleMu` 读锁下执行（排在 `Close()` 写锁与 `destroy` 之前）。停机排空路径（`releaseStream`/`unsubscribeWith`）故意不要求运行态。
- **单向锁序**：`lifecycleMu → handleMu → mu → {probesMu, streamsMu}`；`mu` 下**绝不做 CGO 调用**。
- **私有探测引擎互斥**：`Probe` 的 `stop` 与 `destroy` 必经 `probeContext.mu` 串行，`destroy` 吸收 `stop` 语义防释放后调 `stop`。
- **`cgo.Handle` 延迟排空 (`planTokenRelease`)**：仅 `Zhulong_OK` / `ERR_NOT_FOUND` 可立即 `Delete`；其余**全部**状态（含未知状态）暂存 `pendingTokens`，待工作线程全 `join()` 后再释放。
- **ABI 版本与私有码**：`expectedABIVersion` 取自 `uint32(C.ZHULONG_ABI_VERSION)`（启动不匹配即拒启）；Go 私有错误码从 `-100` 起独占，严禁复用（`TestSentinelCodesAreUnique`）；`maxAllowedTimeout`（2 min）同时是停机最坏阻塞上界。
- **`//export` 回调 panic**：`recover()` 须转为终态或丢弃计数（禁静默吞），且**先判接收者非 nil**（`cgo.Handle.Value()` 在句柄已删时自身会 panic，二次 panic 会冲出 ABI 崩进程）。

---

## 2. ABI v5 / v6 / v7 契约

- **v5 `audio_info` 缓冲**：`extradata` 必须由 `C.malloc` 分配 → `C.GoBytes` 复制 → `C.free`（**禁**把 `&goBuf[0]` 塞进结构体再传 `&view`，触发 cgo `unpinned Go pointer` panic）；容量不足返 `ERR_BUFFER_TOO_SMALL` 并回填所需长度；8 s 宽限期内仍可查询；**禁返回内部借用指针**。
- **v5 按轨订阅**：`Zhulong_stream_subscribe_track` 去重粒度 = 消费者 + `track_mask`（禁混订双轨）。音频 `pts_us` **可能为负**（禁 clamp）；缺失 DTS 时置 `DTS_SYNTHETIC`；遇 `DISCONTINUITY` 须丢陈旧音频并重锚。
- **v6 AI 分析视图**：非空窗在首帧前返 `ERR_NOT_READY(-17)`（已登记，勿当失败报用户）；最小边长只在 Go 侧（`region.MinCropSide = 0.02`，因 `float(0.02)` 实为 `0.0199999996`）；`Since == 0` 映射 `time.Time{}` 而非 Unix epoch。
- **v7 事件录像**：`Zhulong_stream_clip_trigger` 立即拷贝路径不留 Go 指针；`Zhulong_engine_clip_poll` 在 `Stop` 后、`Close` 前仍可调用以排空已完成片段。

---

## 3. 线程绑定与验证边界

- 线程敏感 TLS API 才用 `runtime.LockOSThread()`；回调令牌一律用 `cgo.Handle` 整数。
- `queueCore[T]` 单消费者（`notify` 容量 1，扇出归业务层）；包订阅满载 `ErrBackpressure` 终止，AI 结果丢最旧计数。
- 回归见 `make native-test` 与 `make go-check`（含 `TestProbeContextStopDestroyAreSerialized`、`TestPlanTokenRelease`、`TestSentinelCodesAreUnique`）；主机通过不代表目标板硬件兼容。

---

## 4. 单次人脸特征提取（`internal/algo/faceextract`，离线子进程协议）

> 宿主不装载算法二进制，与包可执行文件通过 `<entry> --extract-feature` 通信（Go 侧解码 + EXIF 归一化，跨边界支持裸 RGB24/BGR24 像元；`[person].extractor_algorithm` 每次请求解析最新安装版本）。

- **协议**：stdin 28 字节小端 `"ZLFE"` 头 + 裸像元（`payload_len` 经 `uint64` 校验且上限 `math.MaxUint32`）；stdout 逐行 JSON（单行上限 256 KiB）；stderr 打日志；exit 0 = 正常 EOF，exit 5 = 能力缺失/流截断。
- **⚠️ 隔离厂商 stdout 噪声**：`librga` 等库初始化会向 stdout 打印版本行导致 `errProtocolDesync`；骨架 `install_protocol_channel()` 须先 dup 专用协议 fd 再把 fd1 重定向到 stderr。
- **弱符号**：`zhulong_face_extract_feature` 必须来自包**直接编译**的源文件（搬进 `.a` 会静默消失）。
- **Fail-Closed 绝不写零向量**：帧级/能力级错误（`NO_FACE_DETECTED` / `MULTIPLE_FACES` / `INVALID_INPUT` / `UNSUPPORTED` / `MODEL_UNAVAILABLE`）**不换进程、不重试**（其中 `UNSUPPORTED`/`MODEL_UNAVAILABLE` 在 C++ 骨架侧还会 exit 5）；仅流失步（写/读错、超时、非 JSON、未知 `status`、`INTERNAL`/未知 `code`、`request_id` 错配、维度非 1..512 或 `len(features) != feature_dim`）杀进程组 → 重建 → **仅重试 1 次**；调用方 ctx 取消不重试。
- **进程生命周期**：并发 1、一问一答（排队等待响应 ctx 取消）；空闲超时回收（`ZHULONG_FACE_PLUGIN_IDLE_TIMEOUT_SEC`，默认 60 s，防 `time.Duration` 溢出，与请求共用 gate）；缓存 key 含 `(entry, dev, ino, size, mtime, envFinger)`（包原地替换或 `.env` 增删改必换进程）；`Close` 后不再 spawn；已 `Wait()` 回收的 pid 禁再 `kill(-pid)`（`PinnedProcess` 通过 `waitid(WNOWAIT)` + 读写锁与 `SignalGroup` 同步）；spawn 复用 `algorunner.StartPinned`（`Pdeathsig` 同 goroutine 契约）。
- **回归**：`internal/algo/faceextract/` 用桩 provider 覆盖上述全分支（含 `packRGB24` 8 方向等价性、inode 原地替换、`.env` 增删、失步替换与 PID 回收）。
