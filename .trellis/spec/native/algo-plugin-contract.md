# 算法插件系统契约与 SDK 规范

> 纯 C ABI、现代 C++17 SDK、Stage 架构、可执行入口 CLI 退出码与绊线区域读取（§1–§5、§10）。FrameBroker IPC、底库同步与结果上报见 [frame-broker-ipc.md](./frame-broker-ipc.md)。**代码权威源**：
>
> - ABI 与 SDK 头：`native/sdk/abi.json`、`native/sdk/include/zhulong/{plugin.h,algo.hpp,algo_main.hpp,regions.hpp,runtime/*,platform/dmabuf_allocator.hpp}`
> - 入口骨架与守卫：`native/sdk/src/algo_main.cpp`、`native/sdk/src/internal/{worker_guard,stall_watch}.hpp`
> - 符号与契约测试：`native/tests/check_plugin_symbols.py`、`native/tests/plugin_c_abi_test.c`、`internal/algo/catalog/ipc_contract_test.go`、`internal/algo/runner/runner_log.go`

---

## 1. 架构原则

- **一包一进程**：每个算法包是静态链接运行时的独立可执行文件（`<manifest.id>`），故障隔离不拖垮宿主。
- **纯 C ABI + C++17 Header-only SDK**：底层结构体定义见 `plugin.h`，算法开发统一用 `zhulong/algo.hpp`；三层资源解耦为全局只读 `Model Group`、线程绑定 `Worker Context`、单路 `Task State`。

---

## 2. 纯 C ABI 与结构化结果语义 (`native/sdk/include/zhulong/plugin.h`)

字段尺寸与对齐断言以 `plugin.h`、`algo.hpp` 与 `plugin_c_abi_test.c` 为唯一权威源，只记不可违反的语义约束：

- **统一归一化坐标**：全系统采用 `[x1, y1, x2, y2] ∈ [0.0, 1.0]`（含 5 点关键点），废弃 `(x, y, w, h)`。
- **Append-only 纪律**：结构体扩展（如人体属性 v1.4、人脸属性 v1.5）只允许尾随追加并保留 8 字节自然对齐；**SCENE_STRUCTURE（type 5）人脸属性必须用「池 + 下标」**而非内嵌指针（否则元素增大会破坏旧实现算出的池基址）。
- **单块 Arena 内存**：结构化结果树打包进单块连续内存，`internal_token` 指向首址，`result_release` 一次 `free` 释放；`zhulong_face_item`（type 3）无特征槽位，回传 `feature_b64` 须走 SCENE_STRUCTURE v2（受 64 KB IPC 预算保护，按 `quality` 降序保留特征、永不丢元数据与框）。
- **空间挂载准则 (Spatial Association)**：优先用真实人体检测框（禁人脸外推人体）；人脸中心落入人体上半身（`y <= y_top + 0.45*h`）且 `IoF >= 0.50` 时挂载。
  - `filter_unmatched=true` 时无匹配人脸的人体也须一并裁掉并重排 `person_index`。
  - 近景退化人脸项：`track_id = 0`、`body_box` **逐位等于** `faces[0].box`、`body_score` 填**人脸质量分**（**禁填 `1.0f`**）。
  - 纯车牌退化语义：`vehicle_score` 填车牌**检测**置信度，严禁与 `plate.score`（字符识别置信度）互换。
- **不得导出插件 C ABI 符号**：`check_plugin_symbols.py` 断言可执行文件 `nm -D --defined-only` 中无 `zhulong_*` / `zhulong_plugin_get_api`；单次能力走 `--extract-feature` 子命令（§5.4）。
- **异常防爆门 & HAL 虚表纪律**：ABI 回调全量 `try/catch (...)` 返 `ZHULONG_PLUGIN_ERR_INTERNAL`；严禁在 `IInferenceBackend` / `IVisionBackend` 上增删/重排虚函数（诊断能力做成自由函数）。
- **黑盒验包样本契约**：骨架只解 netpbm（`P6`/`P5`）；`--verify --sample` 须如实上报 `sample_decoded`、`cost_ms` 与结构化 `result`（见 [algorithm-guidelines.md §5](../backend/algorithm-guidelines.md)）。

---

## 3. 现代 C++17 SDK 与配置/预处理契约 (`algo.hpp`)

- **头布局铁律**：算法包 `target_include_directories` **只允许** `native/sdk/include` 与包自身目录，严禁 `-I native/src`（否则干净容器构建必挂）。`Tensor::data<T>()` 硬校验 `dtype()`。
- **多模型级联 Session**：主入口返回检测会话，`create_session(worker_id)` 按 `worker_id` 索引次级识别会话；任一子阶段会话失败必须立即中止返回非法 session（禁静默半死状态）。

### 3.2 CPU 图像预处理与固定尺寸 Tensor 合同

- **多平面 compact stride**：`strides[i] == 0` 按平面自然行宽推导（`YUV420P` U/V 为 `ceil(w/2)`，`NV12` UV 为 `2*ceil(w/2)`，奇数宽下勿按 `width` 回落）。
- **负 stride 一律拒绝**（底朝上缓冲静默当 top-down 读会导致静默上下翻转）；CPU 与 RGA 后端同口径。
- **`letterbox` 失败不得改写任何出参**：所有校验先于写 `dst` 与回填几何；`target_width/height <= 0` 拒绝（勿兜 640）。
- **YUV 采样唯一实现**：复用 `native/sdk/include/zhulong/runtime/yuv_sampling.hpp`（BT.601 有限范围双线性），严禁各包复制两份。
- **两层配置通道**：
  - 进程级（一包一份）：argv `--config <inline json>`（不接受文件路径；凭据禁入 argv，`/proc/<pid>/cmdline` 同机可读）。
  - 任务级（一路流一份）：IPC `MSG_TASK_CONFIG=14` → `TaskContext::params.json`（只读借用，帧边界挂载，骨架不解析）。`algorithm_id` 过滤是硬要求（广播会打到同流所有算法）。
  - **重放缓存只覆盖 `MSG_TASK_CONFIG` / `MSG_TASK_REGIONS`，不覆盖底库**；底库靠回执 + 有界重试 + 周期对账（见 [frame-broker-ipc.md](./frame-broker-ipc.md) §7）。
- **静态形状尺寸 fail fast**：`set_input_size` 校验粒度（人脸 32 / 人体 128），rk3568 静态图必须与包权重尺寸一致（不同档位默认值可能不同且 `src/pipeline/*.cpp` 在 drift 白名单内，改默认值须两边同看）。

---

## 4. 算法包工程架构：Stage 垂直切片规范

- 多模型/复杂后处理算法包必须按 `src/{common,<stage>,format,pipeline,main.cpp}` 切片（禁止水平层 `preprocess/`/`infer/`/`postprocess/`）；阶段间传强类型结构而非 `void*`，采样复用 SDK `yuv_sampling.hpp`。

---

## 5. 包根可执行文件 CLI、守卫与退出码

调用形态与完整退出码定义见 `native/sdk/src/algo_main.cpp` 及 `internal/algo/catalog/ipc_contract_test.go`（`TestRunnerExitCodeMatchesNativeSkeleton` 钉住跨语言常量）。关键契约：

- **资源锚点是可执行文件目录**（`/proc/self/exe`，无 procfs 退 `dladdr`），**不是 CWD**（`--verify` CWD 为包目录，但运行期 `--broker` 继承宿主 CWD，只按 CWD 找 `models/` 会“验包绿、装机退 2”）。
- **诊断走 `zhulongLog` JSON 行**：宿主 `runner_log.go` 会丢弃裸 `stderr` 文本；`module` 限 `[A-Za-z0-9_.-]`，`level` 限 debug/info/warn/error。
- **`--broker` 为字面 socket 路径**（可重复传多路），包从 `<base_dir>/zhulong_broker_<stream_id>.sock` 反解 `stream_id` 作为 `task_id`；任一路失败整体退 `5`（无部分成功态）。
- **FrameBroker 创建锁**：`FrameBroker::start` 须阻塞持有与 Go 清扫共享的 `{base_dir, /dev/shm}` `flock` 覆盖 shm 初始化与 `bind`/`listen` 全程（见 `broker_resource_lock.*`）。

### 5.2.1 单路 Worker 异常边界（退出码 `9`）

- `run_worker_guarded`（`sdk/src/internal/worker_guard.hpp`）将骨架代码自身在线程体内的异常（如序列化 OOM）翻译为 `stage=worker_exception` + 退出码 `9`（避免 `std::terminate` → SIGABRT 134 丢失语义）。
- `install_terminate_guard` 兜底只允许一次**不分配**的 `::write`（避开二次抛与 `g_stderr_write_mutex` 死锁）；状态位 CAS 必须先于日志。
- 故障域仍是「一路失败整包退出」；线程名设 `algo-w<idx>`。`kExitWorkerCrashed` 与 `worker_exception` 须与 Go `algoipc` 及 `validRunnerStage` 严格同步。

### 5.2.2 单路 Worker 无进展看门狗（退出码 `10`）

- 判据**只有**「已收帧、未 ACK」耗时（`StallTracker::ProcessingScope`）；勿用「距上次 ACK」（断流空转会被误杀）。
- 默认 60000 ms（`ZHULONG_WORKER_STALL_TIMEOUT_MS` 覆盖，`<=0` 关闭，**非法值回退默认**）；触发时栈上 `snprintf` + `::write` + `std::_Exit(10)`（不走日志通道防持锁死锁）。
- `std::thread` 创建失败仅告警降级；`kExitWorkerStalled` 与 `worker_stalled` 同 §5.2.1 受跨语言契约测试守护。

### 5.4 `--extract-feature`（可选能力，弱符号接入）

- 28 字节小端头（`"ZLFE"`）+ 裸像元；经 `extern "C" __attribute__((weak)) zhulong_face_extract_feature` 接入，**必须位于包直接编译的源文件**（移进 `.a` 会静默丢失）。
- 帧级错误（`NO_FACE_DETECTED`/`INVALID_INPUT`/`MULTIPLE_FACES`）**不退出进程**；仅能力缺失（`UNSUPPORTED`/`MODEL_UNAVAILABLE`）或截断退 `5`；多脸必须报 `MULTIPLE_FACES`（**禁**盲选最高分脸）；回显 `request_id`。宿主生命周期见 [cgo-contract.md](./cgo-contract.md)。

### 5.5 测试归属：包内独立测试

- `native/CMakeLists.txt` / `native/tests/` **不得**直编任何算法包源码或依赖具体权重；各包测试放 `packages/<id>/<target>/tests/`，通过 `make unit-test`、`make test`（`dev_infer --check`）、`make pkg-test` 与 `make sdk-clean-check` 驱动。
- **勿用 `assert()` 作为唯一判据**（`RelWithDebInfo` 定义 `NDEBUG` 会编译掉断言）；多 target 包须过 `make pkg-drift-check`。

---

## 6–9. FrameBroker、底库同步与推理结果 IPC

跨进程共享内存租赁（§6）、底库同步（§7）、硬件后端衔接（§8，含 **CPU Cache 同步守则**）及推理结果上报契约（§9）见：[frame-broker-ipc.md](./frame-broker-ipc.md)。

---

## 10. 绊线配置与区域读取（SDK 1.2.0）

- **触发与范围**：随任务参数播种时机下发（不承诺无重启热更新）；SDK 只提供配置与坐标转换，不做跟踪/越线/计数/告警。
- **线格式**（详见 `native/sdk/include/zhulong/regions.hpp`、`internal/contracts/region/`）：`MSG_TASK_REGIONS=15`（复用 68 字节 `TaskConfigMsg` 头 + `region_config_json` 原文，禁止混入 `params.json`）；`FrameDispatchMsg::input_view[4]` 自 offset 168 起（总长 184，兼容旧 96/168 字节宿主，`known=false`）。
- **语义契约**：`tripwires` 为全幅归一化坐标，`direction ∈ {a_to_b, b_to_a, both}`，`(p1-p0) × (target-p0)` 负为 A、正为 B、零在线上（端点序禁重排）；Broker 按 `(流, 消息类型, algorithm_id)` 缓存最新（最多 256 项）并重放；worker 借用视图跨帧须拷贝；`revision` 仅在当前 worker 生命周期有意义（首收 0→1，内容不变不增，清空亦增）；`input_view` 为像素对齐后**实际窗口**，`to_input` 不 clamp；配置或窗口变化须重置历史状态。
- **校验要点**：≤ 8 条、ID `[A-Za-z0-9_-]{1,64}` 唯一、名称 1..64 Unicode、线长 ≥ `0.01 - 1e-9`（失败返 `INVALID_REGION_CONFIG`）；IPC 长度/ID 不符或 > 64 KiB 时 SDK 忽略且不替换旧快照。
- **必测**：`internal/contracts/region/tripwire_test.go`、`internal/algo/runner/taskconfig_test.go`、`native/tests/frame_broker_test.cpp`、`native/tests/motion_gate_test.cpp`。
