# 错误处理与统一响应契约规范

> Go 内部错误传播、`apperr`、统一响应信封、模块化 i18n 与脱敏边界。**代码权威源**：
>
> - `internal/platform/apperr/`
> - `internal/platform/httputil/{response,errors,locale,endpoint,safeerror}.go`
> - 各业务包 `internal/<pkg>/locale.go`

---

## 1. 核心原则

- **唯一成功判据**：`code == "OK"`。
- **后端主导 i18n**：按 `Accept-Language`（`en` / `zh-Hans` / `zh-Hant`）翻译顶层 `message` 与 422 `details[].message`，前端直接展示。
- **绝对脱敏**：SQLite/CGO/NPU 底层 cause、堆栈、SQL、原始被拒输入值只落服务端 Zap 日志，绝不进响应体。

---

## 2. 响应信封与 `details` 边界

- 全部 JSON 响应必含 `code`、`message`、`data`（**`data` 不加 `omitempty`**，错误时显式 `null`）。
- **`details` 仅限 HTTP 422 字段校验错误**（非校验错误必须省略），元素为 `{ field, code, message }`（`field` 为 JSON 字段路径而非 Go 字段名）。
- 业务 Handler 一律走 `httputil.Success` / `httputil.WriteError`（或泛型适配器 `HandleJSON` / `Handle`），严禁裸 `c.JSON` 或直接序列化 `AppError`。

---

## 3. 模块化 i18n 字典（`RegisterMessages`）

- `internal/platform/httputil/locale.go` 只放通用 HTTP/校验码；业务专属码放在各自 `internal/<pkg>/locale.go` 的 `init()` 注册。
- **一个 code 只有一个归属模块**：`RegisterMessages` 是全局表且**后注册静默覆盖先注册**（`init()` 顺序依赖 import 图）；跨领域复用入口（如 `internal/modules/openapi`）禁抄第二份；不同语义同名 code 须加领域前缀改名（如 `SPATIAL_PERSON_ID_REQUIRED`）。

---

## 4. 领域语义错误 (`apperr`) 与状态码映射

- 领域层不引用 `net/http` 或 `gin`，统一返回 `*apperr.Error`（含 `Kind` / `Code` / `Message` / 内部 `Err`）。
- **状态码由 `Kind` 决定，Handler 禁做 `switch ae.Code` 二次映射**（权威映射见 `internal/platform/httputil/errors.go` 的 `KindToHTTPStatus`）：
  - `KindBadRequest` → 400 · `KindUnauthenticated` → 401 · `KindPermissionDenied` → 403 · `KindNotFound` → 404 · `KindConflict` → 409 · `KindPrecondition` → 412 · `KindPayloadTooLarge` → 413 · `KindInvalid` → 422 · `KindRateLimited` → 429 · `KindInternal` → 500 · `KindUnavailable` → 503。
- 字段级 `details` 仅 `httputil.AppError` 携带（422 校验仍由 Handler 调 `httputil.NewValidationError` 构造），其余错误一律返回 `apperr.Error`。
