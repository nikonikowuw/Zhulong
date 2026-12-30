# 原生推理与硬件加速后端规范

> 编译开关、头文件隔离、真机对齐门禁与不可静默的实测避坑规则。**代码权威源**：
>
> - 开关与链接：`native/CMakeLists.txt`、`native/scripts/build.py`、`native/profiles/*.json`
> - 后端实现：`native/src/backends/{onnx,rknn,rga}/`、`native/src/nodes/decode/`、`native/src/nodes/snapshot/`
> - ABI 镜像与护栏：`native/src/common/mpp/mpp_api_types.hpp`、`native/tests/mpp_abi_conformance_test.cpp`
> - 契约与板端验证：`native/tests/{rknn_backend_contract_test,rga_backend_contract_test,onnx_load_oom_test,decoder_test,jpeg_encoder_test}.cpp`、`native/scripts/board_check.sh`

---

## 1. 编译期开关与优先级

- **正交与无默认值**：`ZHULONG_INFERENCE_BACKEND`（`onnx` | `rknn` | `test_stub`）与 `ZHULONG_VISION_BACKEND`（`cpu` | `rga`）编译进 `libZhulongAlgoRuntime`，**宿主二进制 `Zhulong` 严禁链接任何厂商 SDK**。未显式声明后端时 CMake `FATAL_ERROR`；缺 `ZHULONG_*_ROOT` 同样 fail closed。
- **解析优先级**（`native/scripts/build.py`）：CLI `--inference-backend` > profile JSON > 环境变量 `ZHULONG_INFERENCE_BACKEND` > Host 默认 `onnx`（交叉 profile 未声明即报错）。`Makefile` 留空时**不要**无条件注入 CLI 默认值，否则会覆盖交叉 profile 的 `rknn`。
- **测试桩禁出货**：`test_stub` 仅位于 `native/tests/fixtures/stub_inference_backend.cpp`（`rk3568-stub.json` 仅供板端回归），只接受 `test_stub:` 前缀夹具标记；`pack_package.py` 拒绝打 `test_stub` 包。`plugin_model_create_failed` 日志须带 `backend=`（自由函数 `zhulong::default_inference_backend_name()`，勿做成 HAL 虚函数）。
- **RKNN 模型闭环**：ARM/RKNN 档位只解析 `.rknn`，严禁回退加载 `.onnx`/`.weights` 或生成模拟结果；当前无 RKNN 包的算法（如 `plate_recognition`）不得在 RKNN 运行时下伪造输出。

---

## 2. Rockchip RKNN 推理后端（NPU）

_基线：RK3568 / Debian 11 arm64 / 内核 5.10.226 / `librknnrt.so` 2.3.2 / RKNPU 0.9.8。_

- **依赖隔离与链接**：`rknn_api.h` 仅限 `native/src/backends/rknn/`；必须链接 `librknnrt.so`（**严禁**链板端历史残留 `librknn_api.so` 1.5.2）；配 `-Wl,-rpath-link` 并清空 `BUILD_RPATH` 防止烧入开发机路径。
- **⚠️ `RKNN_QUERY_MEM_SIZE` 破坏上下文（2.3.2 缺陷）**：主 root 上下文调用过它后再调 `rknn_dup_context` 必在 `librknnrt.so` 内 SIGSEGV；需查询内存大小时必须用独立临时上下文查询后立即销毁。
- **权重共享**：`rknn_dup_context` 须由 `dup_mutex` 串行化；`RknnModelAsset` 与 `RknnSessionContext` 禁拷贝（Rule of 5），会话持有 `shared_ptr<RknnModelAsset>` 保证根上下文后销毁。RK3568 实测 4 Worker 内存增量 50.4 MB → 14.3 MB（省 ~3.5×）。
- **错误码映射**：以 `native/src/backends/rknn/` 实现为准；环境/平台不匹配映射 `NOT_SUPPORTED` 而非 `INTERNAL`。
- **单核 NPU 与预分配输出**：RK3568 为单核 NPU，禁开未经验证的 `RKNN_FLAG_ASYNC_MASK`；输入须 packed；输出用 `want_float=1`、`is_prealloc=1` 直写（仍校验 `UINT32_MAX` 与返回 `size`），`rknn_outputs_release` 由 RAII guard 管理。
- **动态 shape 会话事务**：`current_*_attrs` / `current_input_shapes` 归 Worker 会话所有，**不改共享 `RknnModelAsset`**；切换前清 `shapes_set=false`，释放旧 DMA 注册，候选属性全部校验合法（rank/dims/`n_elems`/`size` 非零且无 uint32 溢出）后才提交。3 维单帧对 4 维 `dims[0]==1` 模型自动补 batch=1；任意 `forward` 失败清空 `outputs`。

---

## 3. Rockchip RGA 视觉前处理（2D Rasterizer）

_基线：RK3568 / RGA 驱动 v1.3.4 / `librga.so.2.1.0` API `v1.10.1_[10]`。_

- **动态探测对齐**：行跨度对齐读 `/sys/kernel/debug/rkrga/hardware`（不可读时回退 4 字节）；ROI 偏移对齐通过 `imcheck_t` 探测（RK3568 实测 2 像素）。`/dev/rga` 属组 `root:video`，运行用户须在 `video` 组。
- **格式与色彩**：`NV12`/`YUV420P` 仅支持连续内存（动态推导 `hstride`，支持 MPP 16 行对齐），非连续返 `NOT_SUPPORTED`；CSC 为 Limited-range BT.601。下采样插值与 CPU 存在滤波核差异，回归容差 `worst <= 128`。
- **⚠️ 防挂死规则**：
  - **严禁偏移目标缓冲指针**传给 `wrapbuffer_virtualaddr`（驱动按完整 `wstride×hstride` 算 DMA 地址，会越界导致 RGA D 状态死锁与看门狗复位）；偏移一律走 `drect`。
  - **先 `imcheck_t` 后补边 `memset`**，失败直接回退 CPU，不给调用方留半成品；`crop_scale` 不满足 2 像素对齐时向外扩取整。
  - `target_width/height <= 0` 与 CPU 同口径拒绝（勿再兜成 640）；热路径复用判断统一调 `native/src/algorithm/runtime/letterbox_target.hpp` 的 `prepare_letterbox_target()`。
- **降级可观测 & DMA 补边同步**：运行库不链 `ZhulongLog`，用原子 `last_error()` + `fallback_count()` 暴露原因（`map_rga_status()` 唯一映射）。DMA 目标补边须 `ScopedFdSync(fd, kDmaSyncWrite)` 包住 `memset → finish() → improcess(IM_SYNC)`；START/END 失败返 `INVALID_STATE` 且**不下发硬件、不再继续 CPU 回退**；CPU letterbox 回退亦须包住源 READ 与目标 WRITE（借用 fd 绝不 close）。
- **宿主窗口物化**（`native/src/nodes/preprocess/window_crop.cpp`）：默认 CPU 逐行拷贝到紧打包（`stride = align_up(w, 64)`），不做硬件外扩；源为 dmabuf 时包 READ 同步，绝不假设平面连续（`vstride > height` 用 `stride * vstride`）。

---

## 4. 全链路 DMA-BUF 零拷贝契约

- **分配器**（`native/src/platform/dmabuf/`）：优先扫描 `/dev/dma_heap/` 中含 `cma` 的连续堆 → 系统堆 → `/dev/dri/card*` DRM Dumb（**严禁**用 `renderD*`；固定宽 4096 折算高度；`DmaBuffer` 自 `::dup(drm_fd)` 独立持有）。
- **FrameBroker 双轨与 CMA 陷阱**：硬解 `dma_fd >= 0` 直发 fd；软解写 SHM 池（有槽位池时同步写 DMA 槽并刷 Cache）。**默认 8×4 MB = 32 MB 连续 CMA**，而 RK3568 `CmaTotal` 仅 16 MB 易 `ENOMEM`——允许降级回纯 SHM，但 `FrameBroker::start` **必须打 WARN**。
- **不靠日志的真机诊断三件套**：`/proc/interrupts`（`rkvdec` 增长 = 硬解）、`/sys/kernel/debug/rkrga/load`（RGA 在跑）、`/sys/kernel/debug/rknpu/load`（NPU 非零）。
- **Cache 同步**：用 `ScopedCpuSync` RAII 守卫（`EAGAIN`/`EINTR` 带退避与上限 50 次），杜绝早退漏刷回。
- **RKNPU2 DMA 绑定契约**：单次输入全 DMA 或全 Host（混用返 `INVALID_ARGUMENT`）；须逐维匹配当前 shape、fmt 限 NCHW/NHWC、`size_with_stride == size > 0`、`w_stride`/`h_stride` 为 0 或逻辑宽高、容量覆盖且 `<= UINT32_MAX`；**Host 与 DMA 均设 `pass_through = 0`**；注册缓存（`rknn_tensor_mem`）与绑定缓存（dtype）分离，失败回收候选注册不破坏旧凭据；会话析构先释注册再销毁 context。详见 `native/tests/rknn_backend_contract_test.cpp`。

---

## 5. Rockchip MPP 硬件视频解码（VPU）

_基线：RK3568 / `librockchip_mpp.so.1` 1.5.0-1 / `/dev/mpp_service`；实现见 `native/src/nodes/decode/mpp_decoder.cpp` 与 `mpp_loader.*`。_

- **零编译期依赖 + 永不卸载**：宿主严禁链 `librockchip_mpp.so`，全部经 `MppLoader` 运行期 `dlopen`/`dlsym`。`HardwareFrame::release_fn` 持有 `MppLoader*`，因此单例用静态存储 + placement-new + `~MppLoader() = delete`，**永不 `dlclose`**。
- **⚠️ `mpp_init` 前置命令字**：`MPP_DEC_SET_PARSER_SPLIT_MODE`（失败即判定初始化失败）与 `FAST_MODE` **必须在 `mpp_init` 之前**下发，否则单包无 AU 边界导致首帧滞留。其余性能开关失败仅告警；`extradata` 入队背压记 WARN、其余错误记 ERROR（不 fail closed）。
- **`info_change` 与非阻塞拉取**：输入/输出超时配 0；遇到 `info_change` 帧重建/复用外部缓冲组并下发 `SET_EXT_BUF_GROUP` + `SET_INFO_CHANGE_READY`，**立即 `mpp_frame_deinit`**（无图像载荷）。
- **⚠️ 防帧池死锁 & 缓冲组解耦**：
  1. 提取 `MppBuffer` 后必须 `::dup(raw_fd)`、`mpp_buffer_inc_ref`（**校验返回值**，失败立即 `close(dup_fd)`），再**立刻 `mpp_frame_deinit`**（持有 `MppFrame` 会几帧耗尽 16–24 槽位死锁）；`mpp_buffer_put` + `close(owned_fd)` 放进 `release_fn`。
  2. 外部缓冲组由 `BufferGroup`（`shared_ptr`）保活并被 `release_fn` 捕获；解码器析构/`info_change` 仅解本地引用，防止在途帧 UAF。
- **真实格式与步长**：仅放行 `MPP_FMT_YUV420SP`（NV12 8bit），10bit 等丢弃并告警一次（严禁硬编码 NV12）；`stride`/`vstride` 填真实 16 对齐物理跨度。

---

## 6. ONNX Runtime 推理后端

_基线：ORT 1.16+ / 1.21；实现见 `native/src/backends/onnx/`。_

- **隔离与静态初始化器避坑**：ORT 头仅限 `native/src/backends/onnx/`；`onnx_error_map.hpp` 只含纯 C 头 `<onnxruntime_c_api.h>`（避开 `Ort::Global<void>::api_` 符号扩散），构造/析构在 `.cpp` 类外定义。仅 `ZhulongAlgoRuntime` 私有链接 `libonnxruntime.so`，清空 `BUILD_RPATH`；宿主二进制 `NEEDED` 不得含 ORT，`engine.cpp` 不得 `dlopen`/`dlsym`。
- **资源与线程**：进程级共享 `Ort::Env`；`OnnxModelAsset` / `OnnxSessionContext` 禁拷贝/移动（Rule of 5）；`SetIntraOpNumThreads(1)` + `SetInterOpNumThreads(1)` 防多 Worker 超额订阅。
- **加载错误状态 & 零拷贝桥接**：输入直接挂载 `Tensor::raw_data()`；`load_model` 无状态码返回通道，失败须写入原子 `last_load_status()`（成功复位 `OK`）以区分 `NOT_FOUND` 与 `INVALID_ARGUMENT`；`forward` 全异常拦截映射（含 `bad_alloc`）。**不再**对 `mock.model`/`.weights` 做委派，测试桩一律走 `test_stub`。
- **跨平台特征不可混用**：不同档位模型向量不在同一度量空间，`[person].extractor_algorithm` 必须与流式识别指向**同平台**人脸包，否则永远匹配不上且无报错。

---

## 7. Rockchip VEPU JPEG 硬件编码（抓拍）

_基线：RK3568 / `vepu@fdee0000`；实现见 `native/src/nodes/snapshot/mpp_jpeg_encoder.*`。_

- **硬件节点独立**：JPEG 硬编在 `fdee0000.vepu`，H.264/H.265 在 `fdf40000.rkvenc`，互不干扰、无需仲裁。
- **尺寸无对齐门槛**：16×16 到非 16 对齐 1080p 级（如 66×66、1922×1082）输出 SOF 均精确一致且无 range 转换；**严禁**为对齐改动 ROI 框。
- **分流阈值**：`ZHULONG_JPEG_BACKEND=cpu|mpp|auto`（未知值 fail closed 到 `cpu`）。小图受上传+ioctl 固定开销（~0.5 ms）拖累，`w*h > 16384`（128×128）才走硬件（1080p CPU 耗时 53 ms → 2.35 ms，直通 0.91 ms）。
- **⚠️ 强制启动自检**：`self_test()` 用 Y=16 vs 235 两张合成帧断言 SOI/EOI、SOF 尺寸、**两份字节必须不同**（拦“合法纯灰图”静默 bug）；失败即 WARN 回退软编，不得跳过。
- **会话池与异常边界**：按 `(w, h, hor_stride, ver_stride)` 四元组分桶（LRU 上限 8），`Session::~Session()` 自带 RAII 收尾；`acquire()` 可返 `nullptr` 须判空；公开编码接口绝不抛异常；编码符号表独立于 `nodes/decode/mpp_loader`。

### 7.6 DMA-BUF 直通（仅整帧）

- `encode_dma_frame()` 将解码器 fd 直接 `mpp_buffer_import(MPP_BUFFER_TYPE_EXT_DMA)` 交 VEPU（1080p wall 地板 ~20 ms，CPU 0.91 ms vs 软编 53 ms）。
- 裁剪框不走直通（源偏移 UV 语义未验证，且多为 ≤128×128 软编区间）。
- **`stride`/`vstride` 必须原样取自帧**，禁用 `align16(width)` 顶替（否则斜切图）。
- 写者是硬件解码器，无需 `DMA_BUF_IOCTL_SYNC`；若未来接入 CPU 写入（OSD/水印）必须显式 end-write 同步，否则静默灰图。
- **运行期自证**：首次直通与上传路径逐字节比对，不等即 ERROR 并**永久停用**；连续失败 3 次同样永久停用。

### 7.7 MPP 手工镜像 ABI 护栏

- 升级 BSP 时**先更新 `native/vendor/mpp/include/rockchip/`**，再编译 `native/tests/mpp_abi_conformance_test.cpp`（`static_assert` 对齐 `sizeof`/`offsetof`/枚举值）；断言失败即修 `mpp_api_types.hpp`，勿反改断言。

---

## 8. 华为昇腾 DVPP VDEC 解码（310P/310B）

_实现见 `native/src/nodes/decode/ascend_{vdec,decoder}.*`；未设 `ZHULONG_ASCEND_ROOT` 时编译为桩（`backend="ascend"` fail closed）。_

- **编译期真头 + 运行期 dlopen**（与 MPP 相反，因无 vendored 公开头）：设 `ZHULONG_ASCEND_ROOT` 才编译真实 CANN 分支；**改 `ascend_channel.cpp` 须在有 CANN 环境至少 `make native-build` 一次**。22 个符号任一缺失整体 fail closed。
- **只用 `hi_mpi_vdec_*` 拉取式**（CANN 7.0+，不实现回调式 `aclvdec*`）；CANN 6.x 无该符号 fail closed 属预期。
- **线程与 context 绑定**：创建、`send`、`get_frame`、`release` 必须同一线程（由 `IDecodeNode` 单线程循环保证）；构造函数异常须显式 `teardown()` 回滚 ACL 引用计数。
- **内存与几何**：码流 H2D 进 `hi_mpi_dvpp_malloc`；首期 `receive_frame` D2H 拷贝后**立即** `release_frame`（在途上限 64，超限返 `decode_again`）；**取帧后以驱动实际 `width_stride`/`height_stride` 覆盖本地几何**。
- **错误与配置**：`BUF_FULL`/`BUF_EMPTY` → `decode_again`；其余非 `HI_SUCCESS` 置 `healthy_=false` 并返 `decode_backend_failure`；`virt_addr[0]==nullptr` 按失败处理（防空转）；`flush()` 是错误恢复路径，不看 `healthy_`。`allow_software_fallback=false` 映射 `hardware_auto` 而非 `mpp_hw`；设备号 `ZHULONG_ASCEND_DEVICE`。
- **310P1 真机待核**：CANN 版本 ≥ 7.0、22 符号齐全、`hi_vdec_stream.pts` 回填、Annex-B 输入、`send_eos()` 接受 `pic_info=nullptr`、30 min 无缓冲泄漏。

---

## 9. 关键验证入口

- 隔离检查：`grep` 确认 `rknn_api.h`/`onnxruntime` 仅在 `native/src/backends/`；`readelf -d` 确认宿主 `Zhulong` 不含厂商 `.so` 且运行时无 `BUILD_RPATH`。
- 宿主契约回归：`ctest --test-dir build/native/host -R 'Zhulong(RknnContract|RgaContract|OnnxLoadOom|AscendDecode)' --output-on-failure`（`--wrap` RGA stub 仅在宿主执行）。
- Go 桥接缓存陷阱：切换 `cpu ↔ onnx` 后 **`go test` 不感知运行期插件变化**，必须带 `-count=1`。
- 真机验证：`make board-check`（板上自建）与 `build_package.py --target rk3568`（交叉出货），注意交叉工具链设了 `CMAKE_FIND_ROOT_PATH_MODE_* ONLY`，须显式传 `-DZhulongAlgoSDK_DIR`、`RKNN_ROOT`、`RGA_ROOT`（见 `native/scripts/build.py` 与各包 `Makefile` 的 `.configure-args` 指纹）。
