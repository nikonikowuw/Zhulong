# React 前端编码铁律与开发指南

> 架构约定、状态边界、表单/表格避坑与实时监控 UX。**代码权威源**：
>
> - 列表与表格：`web/src/components/list-page.tsx`、`web/src/components/data-table/`、`web/src/hooks/use-table-url-state.ts`
> - 表单与错误：`web/src/lib/form-error.ts`、`web/src/hooks/use-dialog-state.tsx`
> - 视觉令牌与布局：`web/src/lib/{status-palette,category-palette}.ts`、`web/src/components/layout/`
> - 实时音视频：`web/src/features/live/services/{presentation-scheduler,render-telemetry,audio-channel,live-audio-player,g711-decoder,aac-decoder,audio-frame-decoder}.ts`

---

## 1. 核心编码规则

- **纯函数组件 + Hook + 逻辑抽离**：严禁 Class 组件；组件只管声明式渲染（超 ~300 行按分区拆分），请求与派生抽 Hook；插槽组合优先于布尔 prop 堆积。
- **状态归属**：API 数据 100% 归 **TanStack Query**（**严禁复制进 Zustand/Context**）；Zustand 仅存跨页纯客户端状态（如 `auth-store`）；衍生值渲染期直算，**禁 `useEffect` + `setState` 同步源数据**。
- **路由 / 表格 / 表单**：路由用 `validateSearch` + Zod；后台列表用 `useTableUrlState` 同步 URL；表单统一 `react-hook-form` + Zod + `ui/form`；弹窗开关用 `use-dialog-state`。
- **类型、Key 与异步三态**：零显式 `any`（外部数据 `unknown` → Zod 解码）；列表 `key` 用业务 ID（禁 `index`）；完备处理 Loading / Error（带重试）/ Empty（区分「初始无资产」与「筛选无匹配」）。
- **设计语言**：直接用 `@/components/ui/*` 与 OKLCH 语义令牌（状态徽标统一 Dot-Indicator Outline，成对配 `dark:`）；全局快捷键须屏蔽输入框聚焦与弹窗打开态。

---

## 2. 表格与表单避坑

- **列表页骨架**：一律用 `ListPage` + `DataTableShell`（禁手拼 `Header`/`Main` 与 `DataTablePagination`，ESLint 已封禁）。
- **Sticky 右侧操作列防穿透**：悬停**禁**写 `bg-card group-hover:bg-muted/50`（半透明会冲掉实心底色）；须保持 `bg-card relative`，用 `before:pointer-events-none` 绝对定位伪元素做淡入高亮。
- **Radix `<Select>` 必受控**：用 `value={field.value}` 而非 `defaultValue`（否则 `form.reset` 不更新显示文本）。React 19 / Compiler 下用 `useWatch` 替代 `form.watch`。
- **四级错误反馈**：422 字段级 → `handleFormError` 映射回字段下并聚焦（**禁**全局 Toast 遮表单）；409 冲突/探针失败 → 弹窗保持打开留草稿 + 顶部 Warning Banner；长耗时任务 → `toast.promise`（同时配 `meta: { suppressGlobalToast: true }` 防双弹窗）；401/500/断网 → 全局兜底去重。

---

## 3. 实时视频、叠加层与按需音频 UX

- **WebCodecs 排期 (`presentation-scheduler.ts`)**：
  - **禁「拿到帧就在下个 rAF 上画」**，必按 `frame.timestamp` 排期；抛弃帧（过期/超限/重锚）必 `frame.close()` 释放显存。
  - 目标延迟默认 100 ms；队列按**时间深度**裁顶（默认 **500 ms**，勿贴着目标延迟配，RTSP over TCP 成簇到达 120–400 ms 会误丢稳态帧）。
  - 源时间轴跳变必重锚；解码拥塞用**持续**超阈值（≥1 s）而非连续 N 帧（防误跳 IDR 导致秒级冻结）；禁每帧 `onFrame` 触发 `setState`。
- **起播与稳态遥测 (`render-telemetry.ts`)**：冷启动只交一次卷（`cold_start_render` vs `stalled`），缺失点报 `null` 禁报 `0ms`；稳态窗口从**首帧解码输出后**起算；总闸 `window.__ZHULONG_PREVIEW_TRACE__ = false`。
- **中间态不遮终态**：「等待首帧」遮罩须先判解码能力，防非安全上下文盖住「切 HTTPS」引导。
- **AI 叠加层**：归一化 `[0,1]` 坐标、mutable ref + rAF 画 Canvas（零 React 重渲染）、TTL 防残留消退（~350 ms）。
- **按需音频与音画同步**：
  - 与视频**共享同一时钟**（`PresentationScheduler.clockSnapshot()`），禁另建时钟或加常数偏移。
  - **`pts_us` 用 `getBigInt64` 解析**（`getUint32` 71.6 min 会静默回绕）；`AudioData.copyTo()` 后立即 `close()`。
  - 统一用单个 `AudioWorklet` + 环形缓冲（**禁**每包建 `AudioBufferSourceNode`）。Vite 8 下唯一可用加载形态：`?raw` 导入 **`.js`** 源 → `Blob` → `createObjectURL` → `addModule` → `revoke`。
  - **禁 `await ctx.resume()`**（无手势时永不 settle）；`suspended` 时 `currentTime` 恒 0，投递侧须自维单调帧游标。
  - 三态区分：`audioChecking`（未收能力帧）/ `noAudio`（`present=false`）/ `audioUnsupported`；所有降级静默不黑屏；`4404` 禁重连，`4001/4002/4003/4500` 退避重连；默认静音、单 tab 最多一路出声。
  - **异步 `prefer-hardware` 错误**：`configure()` 报错是异步回调而非抛异常，须在回调降级 `no-preference` 并重建。
  - 跳模块同步观测出口：`createLiveAudioPlayer({ onScheduled })` 仅对真正入环帧上报。

---

## 4. 布局与跨特性深链接

- 统一 `AuthenticatedLayout`（支持 `overlay` 插槽，由路由装配层注入跨路由浮层，不反向依赖 `features/`）+ 全宽流式 `@container/content` + `Ctrl+K` `CommandMenu`；设置分区宽网格传 `max-w-5xl`。
- 会话 API 客户端位于共享层 `@/lib/auth-api`（`@/features/auth/api/auth-api` 仅 re-export）；`web/eslint.config.js` 已强制跨特性仅走公共入口（`index`/`contract`）且共享层零例外禁止反向导入 `@/features/*`。
- 跨特性跳人员统一传内部 `personId`（`/records` 渲染为可关闭 chip 而非可编辑输入框，手工搜索走 `search`；`/spatial` 就绪后按 `today` 自动检索一次；`/persons` 弹窗关闭时必须用 `navigate` 清除 URL `personId` 参数，防刷新反复弹出）。
