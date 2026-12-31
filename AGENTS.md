# AGENTS.md

## 项目速览

Zhulong 是本地优先的边缘运维宿主：单个 Go 二进制内嵌 React SPA、执行版本化 SQLite 迁移，
并经一套 C ABI 静态链接 C++17 原生引擎。交付模型（「方案 A」）是一个可执行文件，运行时零 Node.js 依赖。

- 前置依赖与功能边界：`README.md`
- 开发流程、任务与规范导航：[Trellis 工作流](.trellis/workflow.md)、[规格索引](.trellis/spec/index.md)

## 命令

`Makefile` 是命令的唯一来源：

- **绝不**对（间接）依赖 `internal/engine` 的包直接跑裸 `go build`/`go test`/`go vet`。
  native wrapper 提供显式的静态 FFmpeg 归档和一个*内容寻址*的 Engine 归档；Go 不对第三方归档做哈希，
  固定的 `-L` 路径会静默复用陈旧库。Make 与 Air 已走 wrapper。
- 改完 C++ 必须 `make native-build` —— Air 只监听 Go/TOML。
- 跑单个测试：engine 相关走 wrapper，其余可以直接 `go`：

  ```bash
  python3 native/scripts/build.py go test -race ./internal/modules/camera -run '^TestCameraHandlerCreate_GeneratedULID$'
  go test -race ./internal/platform/httputil -run TestSuccess
  cd web && pnpm test -- src/features/cameras/api/cameras-api.test.ts
  ```

- `make go-check` 刻意限定在 `./cmd/... ./internal/...`，以免 `./...` 递归进 `web/node_modules` 里的 Go 示例文件。
- 前端开发迭代时不要反复运行 `make frontend-check` 或 `make check`。
  按改动范围运行单文件/单特性格式检查、lint 和测试；完整门禁留到收尾阶段统一跑一次。
  `make check` 已包含 `make frontend-check`，不要连续执行两者。
- 交叉编译需要 `CROSS_PROFILE` + `CROSS_OUTPUT`，产物必须在 `build/targets/<name>/` 下；
  交叉**只允许编译，不允许执行测试**。板端快捷入口：
  - `make cross-board`：宿主二进制（默认 `CROSS_BOARD=rk3568-rknn-rga`）
  - `make sdk-cross-install`：生成板端 aarch64 SDK 前缀（默认 `build/sdk/rk3568`，含 RKNN + RGA 运行时；算法包在各包目录独立编译打包）
  - `make cross CROSS_TARGET=<档位名>`：底层入口；任意 profile 仍走
    `make native-cross-build CROSS_PROFILE=... CROSS_OUTPUT=...`

  推理/视觉后端是编译期开关，只作用于 `libZhulongAlgoRuntime`；宿主 `Zhulong` 不链它们，
  所以没有「宿主 rknn 版 / rga 版」之分。快捷目标不重建前端，发版前先 `make frontend-build`。

- 收工前过 `make check`（前端 format/lint/type-check/test + pkg-drift-check + native-test + pkg-test + api-docs + go-check）。
- 算法包/SDK 相关：`make sdk-install BUNDLE_RUNTIME=1`（前缀）、`make sdk-dist`（分发 tarball）、
  `make sdk-clean-check`（干净容器里从零构建内置算法包 + 脚手架 round-trip）、
  `make board-check`（交叉产 aarch64 前缀后在 RK3568 上构建/自测/验包）。后两者分别要
  docker+网络、真实硬件，**都不进** `make check`。

## 架构边界速查

只有下面这些是「写错就出事」的；完整拓扑与跨层契约看 [架构地图](.trellis/spec/architecture.md)与各领域规格。

**Go 宿主（`internal/app`，显式装配）**

- 业务包不依赖任何装配框架（无 `fx`/`wire`），只暴露纯构造函数（如 `New*Components(...)`）：不开文件、不分配原生状态、不绑 socket；
  `internal/app` 用一条 `New(config) (*App, error)` 直线装配（`wiring_*.go` 按子系统分组），
  有资源依赖的启停与回滚统一接入 `lifecycleRuntime`（stage 列表与 `lifecycleStopOrder`），不各自挂无序钩子。
- 装配目标是 Construct → Attach → Start 三段：`New` 负责 Construct，跨域协作者在构造后由 provider 调一次
  `AttachX(...) error`（nil → `ErrNilDependency`，重复 → `ErrAlreadyAttached`），`New` 逐条检查并返回。
  Attach 之后不得并发调用；只有运行期可变配置才保留 `Set*`，新代码不要把跨域 setter 散布到装配点之外。
- 路由走显式 `[]RouteRegistrar` 切片（public / protected / upload / openapi，固定顺序），不是反射 value group；
  新增端点实现 `RegisterRoutes(*gin.RouterGroup)` 加进对应切片，新增带端点的包须同步加入 `Makefile` 的 `api-docs --dir` 白名单。
- 健康检查的 `ready` 只代表数据库**与**引擎就绪，与摄像头无关。

**HTTP 层**

- JSON 响应一律用 `internal/platform/httputil` 的信封 `{code,message,data,details?}`，成功恒为 `code: "OK"`；
  handler 里**绝不**写裸 `c.JSON`。
- 错误返回 `apperr.Error`（`Kind` + 稳定机器码 + 内部 cause）。`httputil.WriteError` 负责映射 HTTP 状态码、
  按 `Accept-Language` 选本地化文案、且只在服务端记录 cause；code 与文案在 `internal/platform/httputil/locale.go`。
- 未匹配的 `/api/*` 与 `/swagger/*` 返回 JSON 错误信封，其余未匹配 GET/HEAD 回退到内嵌 SPA。
- `internal/platform/httpmiddleware` 必须与业务无关。
- **不直接收发持久化模型（`sqlcgen.*` / domain model）。** 请求/响应类型名按位置取后缀：`*Request` / `*Response`（顶层载荷）/ `*Info`（嵌套投影）/ `*Status`（状态载荷）；**类型名不用 `*DTO`**。详见 [Go 宿主与 HTTP](.trellis/spec/backend/http-api-guidelines.md)。

**持久化**

- **不用 `AutoMigrate`。** 迁移走 `pressly/goose/v3`：Schema 变更 = 在 `internal/platform/database/migrations/`
  新增单个编号 SQL（`00000N_name.sql`，含 `-- +goose Up` / `-- +goose Down`）；已应用的迁移绝不修改，只追加。
- 静态查询/写入走 `sqlc`（`internal/platform/database/queries/*.sql` → `sqlcgen/`）；动态筛选/CTE/带 `LIKE ? ESCAPE '\'`
  查询保留参数化 `database/sql`。改完 SQL 执行 `sqlc generate`，`make go-check` 会跑 `sqlc diff`。
- 领域 store 依赖 `database.SQLProvider` 接口，不是 `*sql.DB`（也已彻底移除 GORM）。

**原生引擎边界**

- `native/include/Zhulong/engine.h` 是宿主对 Go 暴露的唯一 C ABI 公开头文件；`internal/engine` 是唯一可 `import "C"` 的包。
- 绝不向 C 传 Go 指针（回调 token 是 `cgo.Handle` 整数）；C++ 异常绝不穿越 ABI
  （每个导出函数隔离异常并返回状态码）。
- 回调借用视图（`PacketView` / `AIResultView`）**仅在同步回调期间**有效，要保留就拷贝。
- 所有权显式：`Engine.Start` → `engine_create`，`Engine.Close` → `engine_destroy`；不靠 GC 释放 C 内存。
- `make native-deps` 是唯一联网的构建步骤（固定版 FFmpeg + SHA-256 校验）；其余离线且做缓存身份校验，
  构建期不下载、不动态链接 FFmpeg。

**前端（`web/`）**

- 特性切片：`src/features/<feature>/{api,hooks,components,data,locales}`，从 `index.tsx` 出页面入口；
  `src/routes/**` 只做路径声明、鉴权守卫、参数校验。跨特性只走对方的 `index.tsx`。
- `src/routeTree.gen.ts` 是生成物，不手改；`src/lib/api-client.ts` 注入 `Accept-Language` 并保留 Go 信封；
  特性 API 解包并用 Zod 解析外部数据，而非断言类型。
- `src/components/ui/**` 是改造过的 shadcn/ui fork：未合并本地改动前**不要** `shadcn add --overwrite`。
- 端口三处统一为 `8000`：`app.DefaultConfig`、仓库内 `config.toml`、Vite 的 `/api` 代理。
  改端口必须同步 `internal/app/config.go` 与 `web/vite.config.ts`；网络重配的确认链接
  （`internal/host/network`）从 `http.address` 取端口，不再有独立常量。
- 发布前确认 `internal/platform/webui/dist` 的内嵌副本是最新的。

**配置**：`config.toml` 从 CWD 读取，viper 严格模式（未知键即中止启动）；数据目录存放 `zhulong.db`、
摄像头凭据密钥（`camera.key`）与算法包；`[algorithm].target` 必须与某包的 `manifest.json` 中
`platform.target` 一致。

## 硬性约定

- 测试与源码同目录（`*_test.go`、`*.test.ts(x)`），尽量表驱动；Go 的 `-race` 强制，数据竞争是阻塞级 bug。
- 前端测试跑在**真实无头浏览器**里，不是 JSDOM —— 不要写只在 JSDOM 下成立的假设。
- 业务路径无 `panic`；不用 `_ = fn()` 吞错；不把 `context.Context` 存进结构体字段；
  无全局可变业务状态（通过构造函数注入）。
- 动手前从[规格索引](.trellis/spec/index.md)阅读对应领域，按改动路径加载对应 `spec/<package>/index.md` 的 Pre-Development Checklist。
