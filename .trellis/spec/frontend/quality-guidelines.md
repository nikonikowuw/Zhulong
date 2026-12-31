# React 前端质量门禁与测试规范

> 真实浏览器测试避坑、伪断言自检与 Go 嵌入构建约束。全栈门禁命令见 [quality-and-gates.md](../quality-and-gates.md)。**代码权威源**：
>
> - `web/package.json`、`web/vite.config.ts`、`web/eslint.config.js`
> - `internal/platform/webui/embed.go`
> - 参考测试：`web/src/features/image-search/api/image-search-api.test.ts`

---

## 1. 门禁与迭代纪律

- `make frontend-check` 执行 `format:check` + `lint` + `test`（真实无头 Chromium）+ `build`（含 `tsc -b`）。`type-check` 与 `audit` **不是** `web/package.json` script；`pnpm audit --prod` 存在既有安全债，**不在**门禁内，不得宣称已通过。
- **迭代期定向检查**（勿每改一行跑全仓 `make check`）：在 `web/` 下跑单文件 `prettier --check`、`eslint` 和 `pnpm test -- <file|dir>`。
- **多行 `eslint-disable` 勿用 `next-line`**：prettier 拆行后 `next-line` 只盖第一行，多行受限调用须用块级 `/* eslint-disable X */ … /* eslint-enable X */`。
- `pnpm` 用 `--dir <DIR>`，非 `--prefix`；仓库只含 `pnpm-lock.yaml`，禁跑 `npm ci`。

---

## 2. Vitest 浏览器测试避坑

- **共置命名**：`[name].test.ts(x)` 与源码同目录，禁建中心化 `src/test/` 大目录。
- **effect 状态用 `vi.waitFor`**：由 `act` 之外数据流（如 rAF `onFrameDrawn`）触发的 `useEffect` 回调，DOM 就位不等于 effect 已 flush，须 `vi.waitFor`（但能 render 期派生的状态勿用 `useEffect` + `waitFor` 掩盖）。
- **Route Mock 隔离**：`@tanstack/react-router` mock 必须用 `importOriginal`，`getRouteApi` 须按 `routeId` 守卫（否则污染其他页面测试）；`<Link>` mock 必透传 `{...props}`（保 Radix `asChild` 的 `role`/`tabindex`）。
- **63315 端口 TIME-WAIT**：短时反复跑全量或异常中断可能报 CORS / iframe 断开，用 `ss -tan | grep 63315` 排查残留进程。
- **伪断言自检**：顺序/互斥逻辑须向同一记录器 `push` 完整序列断言，并用「临时破坏实现确认用例会失败」自检。
- **React 19 禁 render 期写 `ref.current`**：用 `useEffect` 同步（若首次 effect 就需正确值，直接放依赖数组或 `useCallback`）。
- **音视频 API 可测边界**：无用户手势时 `ctx.resume()` **既不 resolve 也不 reject**（`await` 会卡满 15 s 超时）；`suspended` 下 `currentTime` 恒 0 但 `addModule` 可用；`?worker&inline` 产 `data:video/mp2t` 会被 `addModule` 拒绝。单测一律 stub `AudioContext`/`AudioDecoder` 并注入 `now()`。
- **FormData 序列化陷阱**：`web/src/lib/api-client.ts` 默认 `Content-Type: application/json`，Axios 1.15 会把带此头的 `FormData` 转成 `{}`。上传调用须覆写 `headers: { 'Content-Type': 'multipart/form-data' }`（**勿手拼 boundary**）。测试须只替换 transport adapter 走真实序列化，禁只 mock `apiClient.post`。

---

## 3. 零 `any` 与 Go 嵌入构建

- ESLint 拦截全部显式 `any`；所有外部输入标 `unknown` 后用 Zod 解析。
- Vite 输出 `web/dist`，经 `Makefile` 同步至 `internal/platform/webui/dist`（保留 `.keep`），由 `internal/platform/webui/embed.go` `//go:embed all:dist` 嵌入；生产构建剥离 Devtools。交叉编译前跑 `make webui-dist-check`。
