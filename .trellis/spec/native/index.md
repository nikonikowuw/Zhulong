# 原生处理引擎规范总览 (C++ / CGO)

> C++ 音视频流水线（Node Pipeline）、CGO 跨语言边界、内存所有权与安全停机。

---

## 1. 规范索引

| 规范指南                                                                               | 核心内容                                                                                                      |
| -------------------------------------------------------------------------------------- | ------------------------------------------------------------------------------------------------------------- |
| [目录架构](./directory-structure.md)                                                   | C ABI 公开头文件、私有节点目录、适配层边界及单向依赖                                                          |
| [跨语言命名规范](../naming-guidelines.md)                                              | C/C++ 文件、类型、函数、变量及 C ABI 符号                                                                     |
| [CGO 交互与内存契约](./cgo-contract.md)                                                | 内存所有权、不透明句柄、Go 指针规则、异常隔离与线程绑定                                                       |
| [RTSP 接入与节点流水线](./pipeline-guidelines.md)                                      | 节点职责、有界队列背压、5 步停机、RTSP ABI 回调 drain、FFmpeg 缓存与静态构建合同（含原 `ingestion-contract`） |
| [算法插件系统与 SDK 规范](./algo-plugin-contract.md)                                   | 纯 C ABI 隔离、现代 C++17 SDK、CPU 预处理、Stage 垂直切片、CLI 退出码、绊线配置（§1–§5、§10）                 |
| [FrameBroker 与推理结果 IPC](./frame-broker-ipc.md)                                    | 共享内存租赁、底库同步、硬件后端衔接与推理结果上报契约（§6–§9）                                               |
| [推理与硬件加速后端规范 (RKNN / ONNX / RGA / MPP / 昇腾 VDEC)](./hardware-backends.md) | RKNN/ONNX 推理、RGA 视觉前处理、MPP 与昇腾 VDEC 解码的编译期配置、依赖隔离、对齐门禁与实测避坑规约            |
| [宿主可移植性 (Linux / macOS)](./host-portability.md)                                  | 平台专有路径、共享库后缀、socket 缓冲默认值、条件编译守卫位置与 Go 侧对称性                                   |

---

## 2. 开发前检查清单 (Pre-Development Checklist)

- [ ] **ABI 纯净性**：公开头文件 `include/Zhulong/engine.h` 是否纯 C 结构，无任何 C++ class/STL/模板？
- [ ] **命名自然清晰**：文件、C ABI 符号、C++ 类型、函数和变量是否自然且见名知意？
- [ ] **异常防爆门**：C ABI 导出函数是否全量 `try-catch (...)` 拦截，杜绝异常穿越 CGO 导致崩溃？
- [ ] **线程边界异常**：包骨架**自己**的代码（结果序列化、数组增长、路径拼接）在 OOM 上抛出的异常，是否在**线程入口**收口并翻译成带退出码的受控失败？退出码与 stage 是否已同步 Go 侧 `validRunnerStage` allowlist 与 `ipc_contract_test.go` 的跨语言比对？（见 [算法包契约 §5.2.1](./algo-plugin-contract.md)）
- [ ] **内存所有权明确**：谁分配谁释放？`C.CString` 是否配对 `defer C.free`？
- [ ] **Go 指针合规**：传给 C 的指针内存是否不包含 Go 指针？C 侧是否未长期持有 Go 指针？
- [ ] **队列有界背压**：节点队列是否有硬性容量上限？AI 推理队列是否采用了丢弃旧帧策略？
- [ ] **停机汇合 (Join)**：销毁引擎前是否已停止生产者、唤醒等待并等待所有工作线程 `join()`？
- [ ] **线程入口异常收口**：`noexcept` 线程入口（`decode_loop` / `publish_loop` / `reap` / `capture`）是否用 `try/catch` 包住了会分配的工作体？热路径是否还在用会在 OOM 时抛出的 `make_unique`？（见 [流水线规范 §4](./pipeline-guidelines.md)）
- [ ] **多宿主可构建**：平台专有路径、共享库后缀、内核默认值是否收敛到具名常量？条件编译的公共前提是否在 `#if` 之外？（见 [宿主可移植性](./host-portability.md)）

---

## 3. 质量检验基线

```bash
make native-test
```

该 target 离线构建 C++17 Engine 与固定 FFmpeg 7.1.5 静态依赖，运行生命周期、纯 C ABI、capture 单元、真实 loopback RTSP/RTP 和构建合同测试。首次显式执行 `make native-deps` 或导入本地固定源码包。`make check` 是全栈门禁；ASan/UBSan 与 TSan 使用独立目录，见 [接入合同](./pipeline-guidelines.md)。Linux 主机验证不等于跨编译或 RK3568 运行验证。

⚠️ **交叉 profile 各司其职**：`native/profiles/rk3568-stub.json`（`test_stub` 夹具后端，服务 mock/broker 板端回归，产物不可交付）与 `rk3568-rknn.json` / `rk3568-rknn-rga.json`（`rknn` 推理后端）。推理后端没有默认值，profile 必须显式声明 —— 详见 [硬件加速后端规范](./hardware-backends.md)。
