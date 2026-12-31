# 算法包交付、控制面与视频分析任务规范

> 算法包归档安全门禁、Supervisor 孤儿/锁隔离、单图试跑与分析任务预算契约。**代码权威源**：
>
> - 真实样板包与打包脚本：`packages/{face_recognition,plate_recognition,crowd_gathering,ppe_helmet}/`、`native/sdk/tools/{new_package.py,algo_probe.py}`
> - 制品管理/验包/试跑：`internal/algo/catalog/`（含 `locale.go`）
> - 子进程看护/清扫/锁：`internal/algo/runner/`（`sysprocattr_linux.go`、`resource_lock_linux.go`、`runner_log.go`）
> - 协议与推理契约：`internal/algo/ipc/`、`internal/contracts/aitypes/`
> - 分析任务与区域/调度：`internal/modules/task/`（`error_codes_test.go`、`locale.go`）、`internal/contracts/region/`、`internal/modules/task/schedule/`
> - 跨层门禁（`sdk-clean-check` / `board-check` / `pkg-drift-check` / `pkg-test`）：[quality-and-gates.md](../quality-and-gates.md)

---

## 1. 交付归档拓扑与打包红线

- **扁平归档 + 可执行入口**：仅接受 `.tar.gz` / `.zip` 魔数，根路径直接包含 `manifest.json`、`<manifest.id>`（`chmod 0755`）、`sample.jpg` 及可选 `models/`、`config.schema.json`、`.env`；**严禁外层套文件夹，严禁再含 `plugin.so`**（检出即 `ALGO_ENTRY_INVALID`）。
- **Stage 垂直切片**：多模型算法包按 `src/{common,<stage>,format,pipeline,main.cpp}` 组织（参照 `packages/plate_recognition/`），禁止按水平技术层 `preprocess/`/`infer/`/`postprocess/` 拆分。
- **解压安全硬限**：归档 ≤ 500 MB、文件数 ≤ 1,000、展开 ≤ 1 GB；任何条目含 `../` 或绝对路径即以 `ZIP_SLIP_ATTACK_DETECTED` 拒绝。

---

## 2. `manifest.json` 关键约束

字段结构与校验规则以 `internal/algo/catalog/` 与真实样板包 `packages/*/manifest.json` 为准，核心不可违反项：

- `id`、`version` 匹配 `^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`；`name` UTF-8 ≤ **32 字节**（否则 IPC 握手定长缓冲拒收）。
- `platform.target` 枚举为 `onnx` | `rk3568` | `cann` | `tensorrt`；**`cpu` 已退役**（安装期返 `PLATFORM_TARGET_CPU_RETIRED`，不做静默映射）。
- `resources.compute_cost` ∈ `1..1000`（全平台总预算池 1,000 点），`memory_mb ≥ 16`。

---

## 3. 环境变量 `.env`

包根可选 `.env`（标准 `KEY=VALUE`，支持 `#` 注释），宿主拉起子进程时解析注入，算法侧经 `std::getenv()` 读取。具体默认项以各包 `src/common/*_defaults.hpp` 与 `.env` 为准。

---

## 4. Native 契约索引

- 可执行入口、纯 C ABI、C++17 SDK 与 Stage 契约：[algo-plugin-contract.md](../native/algo-plugin-contract.md)（已从历史 `plugin.so` 迁移为静态链接运行时可执行文件，宿主不再 `dlopen` 任何算法库）。
- 硬件后端与 RKNN/RGA/ONNX 约束：[hardware-backends.md](../native/hardware-backends.md)。
- 框坐标恒为 `[x1, y1, x2, y2] ∈ [0.0, 1.0]`，无目标返空数组；异常严禁穿越 C ABI。

---

## 5. 黑盒验包、干净容器与错误语义

- **验包门禁**：`make verify` 以**包目录**为 CWD 执行 `./build/<manifest.id> --verify --sample <ppm>`；包骨架只原生解码 netpbm（`P6`/`P5`），JPEG/PNG 解码由调用侧转 PPM 承担。
- **`sample_decoded` 诚实语义**：`false` 代表回退合成灰帧，仅证明 ABI 生命周期（平台会记告警）；准确率由包内 `tests/`（`make pkg-test`）担保。`model_create` 失败日志必带 `backend=` 以区分 `test_stub` 夹具误用。
- **干净容器验收**（`make sdk-clean-check`，见 `native/scripts/sdk_clean_check.sh`）：打包清单直接复用 `make sdk-install` 前缀（不另建第二份清单）；`BUNDLE_RUNTIME=1` 须拷 **NEEDED 闭包**并带 `-Wl,--disable-new-dtags`；容器 glibc 基线必须 ≥ 开发机构建机。
- **⚠️ 模型不可用 ≠ 没检出人脸**：权重缺失/后端失败必须上报 `MODEL_UNAVAILABLE`（HTTP 500），**不得**透传 `NOT_FOUND` 伪装成 `NO_FACE_DETECTED`（HTTP 400）。
- 安装准入拦截错误码表见 `internal/algo/catalog/locale.go`。

---

## 6. 控制面分层与 `Supervisor` 并发/孤儿铁律

- **职责分离**：`internal/algo/catalog` 只管包制品与准入；`internal/algo/runner` 只管子进程看护与容灾；`internal/modules/task` 管任务绑定与算力预算；`internal/contracts/aitypes` 与 `internal/algo/ipc` 为下沉契约。
- **锁隔离 + 有界等待**：`Supervisor` 升级/重置/停止等操作必须**先释放 `s.mu` 再等待 `<-w.doneCh`**，且须 `select` 上 `ctx.Done()` / `timeout`（无界等待会把一次卡死放大成请求与后台一起挂死）。
- **锁外 IO 铁律**：`SyncBrokerSubscriptions`、`Lstat`、`fork/exec` 均必须在 `s.mu` 与 `workerWatcher.mu` 之外执行；唯一启动流水线 `spawnWatcher` 自身不得被任何锁包裹，二次校验冲突时须 `Stop` 刚拉起的子进程再返 `ErrAlgorithmAlreadyRunning`。
- **状态写入条件**：`StopAlgorithm` 仅在 `retireWatcher(algoID, w)` 返回 `true` 时写 DB `DISABLED`，防覆盖回滚/升级刚注册的新活 watcher。
- **依赖不可用 ≠ 包缺陷**：退出码 `5`（`FailureStageBrokerConnect`）与运行期断开（`FailureStageBrokerLost`，退出码 `0`）走独立 `dependencyBackoff`，**不计崩溃配额、不触发 RollbackGuard**。
- **进程组 + `Pdeathsig` 线程契约**：独立进程组（`Setpgid: true`）并按 `-pid` 发信号；Linux 设 `Pdeathsig: syscall.SIGKILL`（非 `SIGTERM`）。**`Pdeathsig` 绑定发起 `fork` 的 OS 线程**，必须由专属 goroutine 完成 `LockOSThread → cmd.Start → watchExit → Unlock`，严禁锁调用方 goroutine（见 `TestRunnerProcessSpawnThreadSurvivesWhileChildRuns`）。
- **启动孤儿清扫（`ReapOrphanRunners`）**：
  - 只认领「`argv[0]` 基名匹配 且 已被 init/`systemd --user` 收养（看 `comm` 非 `exe`）」的真孤儿，**禁**用「父进程不是我们」反向判定；`kill(-pid)` 报 `ESRCH` 仍须补发直接信号。
  - shm 回收同时扫 `/proc/*/maps` 与 `/proc/*/fd`（按 dev:ino 比对）；socket 活性以 `/proc/net/unix` 为准；**`EACCES`/`EPERM`/I/O 一律 fail-closed 不删**，unlink 前校验 inode 未变。
  - 创建（`FrameBroker::start`）与清扫对 `{base_dir, /dev/shm}` 取同一把按 `(dev, ino)` 去重排序的 advisory `flock`（创建阻塞、清扫非阻塞跳过）。
- **对端挂断毒化 `peer_closed_`**：`UnixSocketClient::is_connected()` 不能只判 `fd_ >= 0`；`POLLHUP`/`POLLERR`/`POLLNVAL`/EOF/半包时置位 `peer_closed_`（空闲 poll 超时**绝不**置位），`connect()` 显式复位；断开事件 `broker_disconnected` 必须在 Go `validRunnerStage` allowlist 内。
- **惰性待命态**：`ACTIVE` 但无绑定任务（`len(brokerSocks) == 0`）时不拉起进程（Standby，0 占用）；任务增删双向联动；`CRASH_LOOP` 调 `EnableAlgorithm` 返 `409 ALGORITHM_IN_CRASH_LOOP`。
- **卸载影响面预览**：`GET /api/v1/algorithms/{id}/deletion-impact` 只读无副作用（不统计 `snapshots/` 字节数），弹窗必须区分「停用任务绑定、删包」与「历史证据保留（仅 `algorithm_id` 置 NULL）」——**严禁**写「将删除 N 条记录」；`DELETE` 执行时将影响面写入审计。

---

## 7. 静态单图试跑 (`POST /api/v1/algorithms/:id/trial`)

- 挂载 `upload_routes`（JPEG/PNG ≤ 10 MB、宽/高 ≤ 8192 px，**先用 `image.DecodeConfig` 预检防像素炸弹**）；**仅允许 `DISABLED` 状态试跑**（`ACTIVE`/`CRASH_LOOP` 返 409）。
- 子进程必须设 `CWD = pkgDir`、`SysProcAttr = algorunner.PackageSysProcAttr()`、`defer` 清除临时 PPM、超时 15s（返 504 `TRIAL_TIMEOUT`）。
- **⚠️ 严防合成帧假阳性**：即使 `status == "passed"`，只要 `sample_decoded == false` 必须判 `500 TRIAL_EXECUTION_FAILED`。
- **纯人脸退化框**：前端识别 `body_box == faces[0].box`（误差 `< 1e-4`）时跳过外层 Person 框只画 Face 框。
- 字段与错误码见 `internal/algo/catalog/` 及 `TestTrialInference_*`。

---

## 8. 视频分析任务管理 (`internal/modules/task`)

- **单向解耦**：`task` 定义 `AlgorithmSpecProvider` 与 `TaskChangeListener`，由 `algorithm.Service` 实现并经 `internal/app` 注入，禁止循环依赖。
- **持久化与算力预算**：`analysis_tasks`（`UNIQUE(camera_id)`）+ `task_algorithms`（`UNIQUE(task_id, algorithm_id)`）。`Enabled` **严禁**标 `gorm:"default:true"`。全平台总预算池 **1,000 点**；生产写入**只允许** `CreateTaskWithinBudget` / `SaveTaskWithinBudget`（事务内按唯一约束探针判定冲突，不匹配 SQLite 错误串；主键由 Store 在事务内决定）。
- **子项归一化**：空算法列表返 `422 TASK_ALGORITHM_REQUIRED`（清空通道走 `DELETE`）；负 `sample_fps` 返 422 不静默纠正；重复算法返 `409 DUPLICATE_ALGORITHM`；「默认开启」仅在 Request 映射层，直调 `Service` 须显式设 `Enabled`。
- **错误码门禁**：新增错误码须同步注册 `internal/modules/task/locale.go` 与 `internal/modules/task/error_codes_test.go`；共享 key（`ALGORITHM_NOT_FOUND`、`INVALID_REQUEST`）须与 `internal/algo/catalog/locale.go` 三语严格一致。
- **拌线区域配置**：`region_config_json` 支持 `tripwires`（每算法 ≤ 8 条），完整线格式与方向语义见 [SDK 绊线配置](../native/algo-plugin-contract.md#10-绊线配置与区域读取sdk-120)。
- **任务级前置裁剪（`crop_json`）**：最小边长权威 `region.MinCropSide = 0.02`；`UpdateTaskRequest.Crop` 三态解析（省略不变 / `null`/`[]`/`{}` 清空 / 4 元数组设置）；**仅 `CropJSON` 变化时跳过 `TaskChangeListener`（不重启算法进程）**，只触发 `TaskSavedListener` 通知 `StreamHub.RefreshTaskCrop` 下一帧热切换；`Store.CropFor` 读库失败必须保留当前流视图，绝不当作清空。
