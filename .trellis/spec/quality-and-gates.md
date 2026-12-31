# Zhulong 全栈质量门禁与构建命令（单一来源）

> `Makefile` 是命令的唯一来源。各分层规范只说明本层特有的约束与测试接线，不再重复抄写全栈命令。

---

## 1. 全栈门禁入口

| 命令 | 覆盖范围 | 备注 |
| --- | --- | --- |
| `make check` | `frontend-check` → `pkg-drift-check` → `native-test` → `pkg-test` → `api-docs` → `go-check` | 收尾统一跑一次；已含 `frontend-check`，不要连续执行两者。 |
| `make frontend-check` | `format:check` → `lint` → 真实 Chromium 浏览器 `test` → `build`（含 `tsc -b`） | `knip` 与 `pnpm audit --prod` **不在** `make check` 内，不得宣称已通过。 |
| `make go-check` | `native-build` → `gofmt -l cmd internal` → `go vet ./cmd/... ./internal/...` → `go test -race ./cmd/... ./internal/...` → `run_go_bridge_tests.py` | 刻意限定在 `./cmd/... ./internal/...`，避免递归 `web/node_modules`。 |
| `make native-test` | 离线构建 C++17 Engine + 固定 FFmpeg 7.1.5，跑 CTest 单元与回环 RTSP/RTP 集成测试 | 首次需联网执行 `make native-deps`。 |
| `make pkg-drift-check` | `native/scripts/check_package_drift.py` 校验多 target 算法包源码漂移 | 允许差异须登记在脚本内。 |
| `make pkg-test` | 基于本地 SDK 前缀独立构建并自测全部 `onnx` 算法包 | `INFERENCE_BACKEND=test_stub` 时跳过。 |
| `make webui-dist-check` | `scripts/check_webui_dist.sh` 校验 `web/dist` 与 `internal/platform/webui/dist` 逐文件一致 | 交叉编译前强制防带旧控制台。 |
| `make api-docs` | `swag init` 刷新 `internal/modules/openapi/docs` | 详见 §2 白名单。 |
| `make smoke` | 启动构建产物验证 `/api/v1/health`、SPA 回退、API 404 隔离与 SIGTERM 停机 | 发布前验证。 |

---

## 2. 两条最易踩的跨层规则

1. **禁止裸跑 `internal/engine` 相关 Go 命令**：凡（间接）依赖 `internal/engine` 的包，必须经 `python3 native/scripts/build.py go ...` 执行；裸跑会绕过显式静态 FFmpeg 与内容寻址 Engine 归档，静默复用陈旧库。
2. **Swagger `--dir` 是显式白名单**：新增带 `@Router` 注解的业务包，或响应结构体跨包引用其他包的公开类型时，须同步加入 `Makefile` 的 `api-docs --dir`。
   - 已知例外：`internal/modules/clientlog/handler.go` 含 `@Router /client-logs [post]`，但当前未列入 `Makefile` 的 `--dir` 白名单；若需对外生成 OpenAPI 文档，应同步补入。

---

## 3. 非 `make check` 的专项验证

- **交叉编译**：`make cross-board`（默认 `rk3568-rknn-rga`）、`make sdk-cross-install`；交叉**只允许编译，不允许跑测试**。
- **独立容器与真机**：`make sdk-clean-check`（需 docker + 网络）、`make board-check`（需真机 RK3568）均不进 `make check`。
- **主机 vs 目标板**：Host 测试通过不代表目标板 MPP / RGA / RKNN / DMA-BUF 路径可用。
