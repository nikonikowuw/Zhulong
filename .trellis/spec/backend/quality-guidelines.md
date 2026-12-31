# Go 后端质量门禁与测试规范

> 并发安全、禁止反模式与测试接线约定。全栈门禁命令见 [quality-and-gates.md](../quality-and-gates.md)。**代码权威源**：
>
> - `Makefile`、`native/scripts/build.py`
> - 参考测试：`internal/modules/task/store_fault_test.go`、`internal/modules/camera/stream_hub_test.go`

---

## 1. 门禁与并发铁律

- 依赖 `internal/engine` 的任何 Go 命令**必须**经 `python3 native/scripts/build.py go ...`（防裸跑复用陈旧静态归档）；完整后端检查跑 `make go-check`。
- **`-race` 强制开启**，数据竞争属阻断级缺陷；goroutine 必须有明确退出路径；`for { select { ... } }` 中**禁 `case <-time.After(...)`**（复用 `time.NewTimer`）。
- **禁止反模式**：业务路径 `panic`、`_ = fn()` 吞错、struct 存 `context.Context`、热路径开闭 DB 连接、全局可变业务状态。

---

## 2. 测试接线约定

- **审计 Handler 必挂真实中间件**：挂 `audithttp.Middleware(auditSvc)` + 真实 `auditSvc`（替身会绕过绑定失败留痕与 ≥400 判失败）；断言前先调用 `auditSvc.Stop(ctx)` 排空异步队列（如 `drainAudit`），防随机漏项。
- **`*Components` 从输入侧注入**：构造函数已捕获协作者，**事后替换 `comp.Verifier`/`comp.Supervisor` 字段无效**；测不同行为须在构造前准备输入参数与盘上包桩（shell 桩配 `trap 'exit 0' TERM INT`）。
- **Swagger 跨包类型解析**：`make api-docs` 报 `cannot find type definition: <pkg>.<Type>` 时，把被引用的包加进 `Makefile` 的 `api-docs --dir` 白名单。
- **多路扇出必逐路断言**：对 `StreamHub.consumeAIResults` 等 1→N 分发点，须为**每一路**注册记录型替身并各自对硬编码期望值断言（加有界轮询等待），配合「临时破坏实现确认用例会失败」自检。
- **存储层故障注入（不用 `go-sqlmock`）**：在真 SQLite 的同一个 `*sql.DB` 上注入故障（参考 `internal/modules/task/store_fault_test.go`、`service_fault_test.go`）：
  - 写路径故障用 `BEFORE INSERT/UPDATE/DELETE` 触发器执行 `SELECT RAISE(ABORT, '...')`；
  - TOCTOU 行消失竞态（`RowsAffected == 0`）用 `BEFORE DELETE` 触发器执行 `SELECT RAISE(IGNORE)`；
  - 读路径/连接断开故障直接关闭底层 `*sql.DB`；
  - 断言 `apperr.Error` 机器码与底层错误消息传播，不断言包装文案。
