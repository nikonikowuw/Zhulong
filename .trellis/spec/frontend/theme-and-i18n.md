# 主题排版、设计令牌与三语国际化契约

> OKLCH 语义主题、状态/分类色板、列表页骨架、RTL 与 `en` / `zh-Hans` / `zh-Hant` 三语规范。**代码权威源**：
>
> - `web/src/styles/theme.css`、`web/src/context/direction-provider.tsx`
> - `web/src/lib/status-palette.ts`、`web/src/lib/category-palette.ts`
> - `web/src/components/list-page.tsx`、`web/src/components/data-table/{shell,column-header}.tsx`

---

## 1. 语义主题与组件视觉红线

- **禁硬编码色值**：禁用 `bg-[#fff]` / `bg-gray-100` 等绝对色或非语义类；统一用 `theme.css` OKLCH Token，深浅模式靠 `ThemeProvider` 切换 `.dark`。基础控件一律取 `@/components/ui/*`。
- **Dot-Indicator Outline 状态徽章（§1.3.3，单一来源：`web/src/lib/status-palette.ts`）**：
  - 禁用实心 `variant="destructive"` 或缺 `dark:` 的裸色串；统一用 `STATUS_LEVEL_CLASS` / `STATUS_DOT_CLASS` / `STATUS_TEXT_CLASS`（四级：`active` teal、`warning` amber、`destructive`、`inactive` neutral），状态映射显式声明并回落 `inactive`。
- **分类色板（§1.3.6，单一来源：`web/src/lib/category-palette.ts`）**：
  - 表达「哪一类」而非「什么状态」：**严禁占用 `teal`/`amber`/`destructive`/`neutral`**，**严禁带状态圆点**；色相取 `CATEGORY_BADGE_CLASS` 有序槽位（1 `blue` / 2 `violet` / 3 `emerald` / 4 `fuchsia` / 5 `cyan`——任务级 `crop` 固定用 `cyan`），亮/暗色透明度成对升级（`border/30 bg/10 text-600` → `dark:border/40 dark:bg/20 dark:text-400`）。
  - Tailwind v4 静态提取，**必须查表字面量**，禁 `border-${hue}-500/30` 模板拼接；映射显式声明，禁依赖数组下标。
- **列表页骨架（§4.1）**：统一 `ListPage` + `DataTableShell`（ESLint 封禁迁移入口直引 `Header`/`Main`）；分页条在 `totalRows === 0` 时由 shell 自动省略；服务端分页（`manualPagination: true`）**禁客户端排序**；「有数据」按业务有效项判（如 `task.algorithms.length > 0`），非表行数；空态不得残留占位卡片/统计看板。

---

## 2. RTL 逻辑属性

严禁物理方向类，一律用逻辑属性：`ps-*`/`pe-*`（代 `pl`/`pr`）、`ms-*`/`me-*`（代 `ml`/`mr`）、`start-*`/`end-*`（代 `left`/`right`）、`border-s-*`/`border-e-*`、`text-start`/`text-end`。

---

## 3. 三语国际化（`en` / `zh-Hans` / `zh-Hant`）

- 全部 UI 文案、Label、Placeholder、校验、Toast、ARIA 包裹 `t(...)`（用户自输入数据原样保留）。
- **后端驱动错误 i18n（§3.3）**：请求头必带 `Accept-Language`，前端直接展示后端返回的已本地化 `message`，**严禁**在前端维护第二份业务错误码映射表。
- 接口时间为 UTC RFC3339Nano，前端用 `Intl.DateTimeFormat` 按当前语言与本地时区展示。
- 验收矩阵：Light、Dark（对比度 ≥ 4.5:1）、RTL 镜像、英文长词不溢出。
