# 认证、M2M OpenAPI 与后台异步任务规范

> 单用户认证（Cookie Session）、M2M Bearer Token（`internal/modules/apitoken`）、OpenAPI 并发限流（`internal/modules/openapi`）与持久化异步任务（`internal/modules/asyncjob`）。**代码权威源**：
>
> - `internal/modules/auth/`（`cookie.go`、limiter、session store）
> - `internal/modules/apitoken/`、`internal/modules/openapi/`（`contract_test.go`）
> - `internal/modules/asyncjob/`

---

## 1. 单用户认证（`internal/modules/auth`，纯内存 Session）

- **单管理员、无 `sessions` 表**：凭据存 SQLite `users`；Session（32 字节 CSPRNG hex）与登录限流仅驻内存，重启后全部失效。唯一配置键 `[auth].session_ttl`（默认 `24h`）。
- **bcrypt 72 字节上限**：绑定 `max=64` 按 rune 计，64 个 CJK 字符（192 字节）会超 bcrypt 72 字节限制；统一走 `validateNewPassword` 返 `422 PASSWORD_TOO_LONG`，禁冒泡 500。
- **Cookie 属性**：`HttpOnly; SameSite=Lax; Path=/`；`Secure` 默认 `false`（明文局域网 HTTP 部署），**前置终结 TLS 的部署必须改 `internal/modules/auth/cookie.go` 的 `sessionCookieSecure` 为 `true`**。滑动续期通过路由级 `withoutCookieRenewal()` 跳过 `/logout`，禁 URL 字符串匹配。
- **防枚举与限流租约**：按 IP 15 分钟滑动窗口最多 5 次失败。`RateLimiter.Reserve(ip)` 返回一次性幂等 `Attempt`（`defer attempt.Cancel()` 兜底释放，基础设施错误不计失败）。未知用户名须跑同 cost 的 `timingEqualizerHash` 比较，禁提前 return。
- **并发与错误语义**：并发初始化须事务保证仅 1 次成功、仅 1 行 `users`；数据库故障返 `500 INTERNAL_ERROR`，绝不伪装成 `401 INVALID_CREDENTIALS`。前端须带 `credentials: "include"` 与 `Accept-Language`。

---

## 2. M2M Bearer Token（`internal/modules/apitoken`，互斥通道）

- **与 Cookie Session 互斥**：`/api/v1/openapi/*` 只能挂 `RequireBearer`（挂 `RequireAuth` 会全灭 401）。未装配 `APITokenService` 时必返 500，**绝不免密放行**。
- **明文只出现一次**：`sk-` + 32 字节 CSPRNG hex，仅创建响应返回且带 `Cache-Control: no-store`；库只存 SHA-256 哈希与 masked 前缀；任何日志/审计/错误均禁现明文。
- **配额与合并写**：名称 1–48 字符全表唯一（**含已吊销**，供审计 `api_token:<name>` ≤ 64 字符）；生效上限 10；`last_used_at` 按 60 s 合并异步写（`Close()` 排空须先于 DB 关闭）；鉴权 DB 故障返 500 勿降 401。

---

## 3. OpenAPI 并发限流与契约对账（`internal/modules/openapi`）

- 挂载 `group:"openapi_routes"`：根组 11 MiB 上限供人脸图上传，普通 JSON 子端点必叠 1 MiB `MaxBodyLimit`。
- **`UploadLimiter` 双层信号量**：全局 `3`、单 Token `1`；按引用计数 `refs` 归零删除槽位防泄漏；并发限流独占机器码 `FACE_UPLOAD_CONCURRENCY_LIMITED`（不复用 `TOO_MANY_REQUESTS`）。
- 契约门禁 `internal/modules/openapi/contract_test.go` 直接解析 `swag.ReadDoc()` 与实际 Gin 路由及对接文档对账（`@Router` 不带 `/api/v1` 前缀）。

---

## 4. 持久化后台异步任务（`internal/modules/asyncjob`）

- **单向不可逆状态机**：`PENDING → EXTRACTING | PROCESSING → COMPLETED | FAILED | CANCELLED`；认领/进度/终态 SQL 条件均限 `activeStatuses`，防迟到写入复活终态行。
- **有界与重启恢复**：内存队列上限 128（满返 `ASYNC_JOB_QUEUE_FULL`）；单次 DB 写入限时 10 s；`error_code` 只存稳定机器码（非原始错误文本）；重启后 `RecoverOrphanJobs` 标记孤儿任务失败。
- **生命周期**：`asyncJobs.Start` 必在 `person.Start` 清理 stale staging **之后**；`asyncJobs.Stop` 必在 `person.Stop`、`algorithm.Stop`、`native.Close` **之前**。
