# HTTP API、Swagger 与中间件规范 (Gin)

> 统一 API 契约、响应类型命名、Swaggo 护栏、中间件挂载隔离与易踩坑边界。**代码权威源**：
>
> - 信封、分页、错误映射与 i18n：`internal/platform/httputil/{response,pagination,endpoint,errors,locale,bind,safeerror}.go`
> - 中间件管道与限流：`internal/platform/httpmiddleware/`
> - 上传/路由装配测试：`internal/app/upload_router_test.go`
> - OpenAPI 契约对账：`internal/modules/openapi/contract_test.go`
> - 跨层门禁与 Swagger `--dir` 白名单：[quality-and-gates.md](../quality-and-gates.md)

---

## 1. 路由隔离与 Context 解耦

- 所有业务 API 挂 `/api/v1/`，各模块暴露 `RegisterRoutes(*gin.RouterGroup)`；`/api/*` 与 `/swagger/*` 未命中（含错误 method）必须返回 HTTP 404 JSON `ROUTE_NOT_FOUND`，**严禁**回退 SPA HTML。
- `*gin.Context` 仅留在 Handler，传 Service/Store/后台 goroutine 一律用 `c.Request.Context()`。
- **裸字节传输例外**：数据面端点（如 `/media/content/*path`）成功时允许返回 200/206 裸 body；除标准库 416 外，所有错误仍须返回统一 JSON 错误信封。

---

## 2. 统一响应信封与时间格式

- 完整信封 `{ code, message, data }`（仅 HTTP 422 可带 `details`）与错误脱敏见 [error-handling.md](./error-handling.md)。业务 Handler 严禁裸写 `c.JSON`。
- **绝对时间显式 `.UTC()`**：API 绝对时刻为 UTC RFC3339Nano（带 `Z`）。响应投影时**逐字段**调 `.UTC()` 并由测试断言 `Location() == UTC`——不要靠 SQLite DSN 没配 `_loc` 的巧合蒙混。纯日期用 `YYYY-MM-DD`。

---

## 3. 分页与列表查询

- **唯一解析入口**：`(*httputil.PaginationQuery).Normalize()` 返回 `PageWindow{Page, PageSize, Offset}`（`page` 默认 1、上限 `httputil.MaxPage` 防负 OFFSET 溢出；`pageSize` 默认 20、上限 100）。**store/service 层不得再自行从 `page/pageSize` 二次推导 `offset`**（仅防御 `Limit(0)` 全表读取）。
- **兼容 `offset` 不反推页码**：只传 `offset` 未传 `page` 时原样使用 `offset`；两者同传以 `page` 为准。
- **响应与空数组**：`httputil.PaginatedSuccess(c, items, total, window)` 输出固定 `{ items, total, page, pageSize }`（`limit`/`offset` 恒出现无 `omitempty`）；无数据时 `items` 必须为 `[]`、字典为 `{}`（注意 `json.Unmarshal("null", &slice)` 会把空切片覆盖成 `nil`，需显式兜底）。前端用 `createPaginatedSchema(itemSchema)` 解析。
- **多值筛选**：使用重复 query key（`actions=a&actions=b`），前端 Axios 传 `paramsSerializer: { indexes: null }`；组内 OR、与其它筛选 AND，非空 `actions` 优先于旧单值 `action`；计数与分页必须在同一 SQL 查询完成（严禁取一页再在前端滤）。

---

## 4. 请求校验与响应类型边界

1. **禁止直接收发 GORM Model**：用独立请求/响应类型，由 `to<Type>`（或包内一致的 `ToResponse()`）转换。
2. **命名约定（禁用 `*DTO`）**：按在响应树里的位置取后缀，前端 Zod schema 同步对应（`CameraResponse` ↔ `cameraResponseSchema`）：
   - 请求体：`*Request`
   - 顶层响应载荷：`*Response`
   - 嵌套投影 / 状态块：`*Info`
   - GET 遥测 / 状态载荷：`*Status`
3. **422 字段级校验**：返回 `httputil.NewValidationError(message, details)`，不回显原始被拒输入值或 validator 错误串。
4. **不可变字段显式拒绝**：创建后不可变的业务键（如 `persons.personId`）须**保留在 Update 请求类型中**，改动时返 `409` + 专属 code（如 `PERSON_ID_IMMUTABLE`），勿删字段让 `ShouldBindJSON` 静默丢弃。
5. **PATCH 三态**：指针区分「未提供 (`nil`)」与「提供空值」（`{"name":""}` 返 422 而非 200 忽略）。特例：`UpdateTaskRequest.Crop`（`json.RawMessage`）省略不变、显式 `null`/`[]`/`{}` 清空、合法 4 元数组设置。
6. **破坏性查询开关严格解析**：`?replace=true` 用 `strconv.ParseBool`，非法值返 422，严禁 `== "true"` 字面量比较（否则 `1`/`TRUE` 被静默当 `false`）。
7. **体积错误分层**：multipart 解析失败必须先 `errors.As(err, &maxBytesErr)` 判 `*http.MaxBytesError` → `413`（组级 `PAYLOAD_TOO_LARGE` / 端点级 `FILE_TOO_LARGE`），否则才是 `422 FILE_REQUIRED`。
8. **写后补读失败不得说谎**：优先让写路径在事务内一次返回事实（如 `isPrimary`）；必须补读时失败记 Warn 并回退已知事实，勿猜默认值。

---

## 5. Swagger 2.0 护栏

- 宿主不挂载 Swagger UI，`internal/modules/openapi/docs/` 供契约测试与外部文档生成（`make api-docs`）。
- **`@Router` 不带 `/api/v1` 前缀**（`SwaggerInfo.BasePath` 已含），否则生成 `/api/v1/api/v1/...` 导致外部 Try-it-out 404。
- **显式 `--dir` 白名单**与已知 `internal/modules/clientlog` 例外见 [quality-and-gates.md](../quality-and-gates.md)。
- **自动对账**：参考 `internal/modules/openapi/contract_test.go`，直接解析 `swag.ReadDoc()` 与 `gin.Engine.Routes()`、第三方文档及响应 JSON 字段交叉对账，禁止手抄第二份路径清单。

---

## 6. 以图搜图边界（`POST /api/v1/persons/search-by-image`）

- 挂载于 `upload` 路由切片（上限 10 MiB）；仅静态 JPEG/PNG/WebP 且单边 ≤ 4096 px（禁 GIF/SVG/BMP）。
- **零持久化隐私红线**：查询图仅在单次请求内存处理，512 维特征即用即弃，严禁落盘、入库或写日志/审计明细（审计仅记操作人、耗时、参数与命中数）。
- **单人多模板聚合**：同人仅返一条最高分且 `matchedFaceId` 指向该最高分模板；丢弃 `len != 512` 或含 `NaN`/`Inf` 的异常向量；严禁在响应中暴露服务器磁盘路径。
- 具体请求/响应字段与错误码见 `internal/modules/person/` 实现及测试。

---

## 7. 中间件分层隔离与编排

| 层级       | 路径 / 路由切片                        | 要点与禁忌                                                                                                     |
| ---------- | -------------------------------------- | -------------------------------------------------------------------------------------------------------------- |
| 全局引擎   | `/*`                                   | 仅 `Recovery`、`RequestID`；禁挂业务鉴权 / AccessLog / CORS                                                    |
| 受保护 API | `protected` 切片 (`/api/v1/*`)       | `CORS` → `AccessLog` → `MaxBodyLimit(1 MiB)` → `Auth`                                                          |
| 上传组     | `upload` 切片（独立 Group）          | 使用放宽的 `MaxBodyLimitWithLimitAndCode`；**严禁**挂在受保护组下（Gin 在 `Group()` 求值，事后无法放宽 1 MiB） |
| OpenAPI 组 | `openapi` 切片 (`/api/v1/openapi/*`) | 根组 11 MiB + `RequireBearer`（禁 Cookie）；普通 JSON 子端点须叠 1 MiB `MaxBodyLimit`                          |
| 静态/文档  | `SPA`、`/swagger/*`                    | 仅专用 Handler，不挂日志/鉴权/限流                                                                             |

- **执行序**：`Recovery` → `RequestID` → `CORS`（`OPTIONS` 直接 `204 Abort`）→ `AccessLog` → `MaxBodyLimit` → `Handler`。
- **Recovery 与审计 panic**：handler panic 时外层 `c.Next()` 之后的代码**不会执行**（`defer` 读状态码恒为 200）；需感知 panic 必须经 `Recovery(logger, observers...)` 的 `PanicObserver` 回调（接口定义在 `internal/platform/httpmiddleware`，实现由 `internal/app` 注入）。
- **AccessLog 纪律**：固定 `Info`（无论状态码，5xx 唯一 `Error` 归 `httputil.WriteError`）；记 route template，禁记原始 URL/query/凭据/body；SSE/WS 记 `stream.started`/`stream.closed`。
- **MaxBodyLimit 与解析截断**：`ContentLength` 预检先于 Handler 拒绝，chunked 请求穿透后由 `http.MaxBytesReader` 在绑定阶段拒绝；回归护栏见 `internal/app/upload_router_test.go`。
- **per-token 并发限流回收与粒度**：使用「信号量 + 引用计数」，`refs` 归零时比较指针相等后 `delete` 防慢性泄漏；限流器**逐路由挂载**（不要挂到包含 `DELETE` 清空逃生通道的 `Group` 上）。
- **Context 与长连接**：私有 key + Accessor，禁用魔术字符串；SSE/裸流禁设短读写超时与全量缓冲；WS 握手后禁改响应头；中间件热路径禁同步阻塞 CGO。
