# React 前端目录架构规范

> 基于 `satnaing/shadcn-admin` 脚手架的目录拓扑、TanStack Router 文件路由边界、特性切片（Feature Slices）与组件分层契约。

---

## 1. 真实工程目录拓扑 (Repository Layout)

```text
web/
  src/
    assets/                           # 品牌图标、自定义图标、SVG 与插画资产
    components/                       # 全局通用组件体系
      data-table/                     # TanStack Table 构件 (shell 四态表格壳, toolbar, pagination, column-header, bulk-actions)
      layout/                         # 控制台框架布局构件 (app-sidebar, header, main, nav-group, nav-user, top-nav 等)
        data/sidebar-data.ts          # 导航菜单与分组结构定义
      ui/                             # shadcn/ui 原子组件 (button, dialog, input, sheet, sidebar, table 等)
      list-page.tsx                   # 列表页骨架 (标题行 + 描述 + 右侧操作, 统一 Header/Main 间距)
      confirm-dialog.tsx              # 通用操作二次确认模态窗
      password-input.tsx              # 密码显示/隐藏专用输入框
      command-menu.tsx                # 全局 Ctrl+K 快捷命令栏
    config/                           # 字体与全局配置项 (fonts.ts 等)
    context/                          # 全局 UI 状态上下文 (theme-provider, layout-provider, font-provider, direction-provider, search-provider)
    features/                         # 业务领域切片 (Feature Slices)
      alert-push/                     # 告警推送目标配置 (Webhook/MQTT)
      algorithms/                     # 算法包管理、上传、卸载与诊断
      api-tokens/                     # M2M OpenAPI Token 管理
      audit/                          # 审计日志查询
      auth/                           # 登录与认证布局
      cameras/                        # 摄像机增删改查、状态与主子流配置
      errors/                         # 401, 403, 404, 500, 503 标准错误视图
      gb28181/                        # GB/T 28181 信令配置、设备与通道导入
      image-search/                   # 以图搜图业务切片
      live/                           # 多路实时监看、按需音频与音画同步服务
      persons/                        # 人员与人脸底库管理
      records/                        # 感知识别、告警与抓拍记录检索
      settings/                       # 系统设置集合 (appearance, network, storage, system, time 等)
      spatial/                        # 2D 空间画布、点位标定与人员轨迹
      tasks/                          # 视频分析任务与区域/布防调度管理
      # 典型切片内部结构：
      #   api/                        # 强类型 REST 请求函数与 Zod schema
      #   components/                 # 模块私有 UI 组件
      #   data/                       # 静态配置、字段 schema 定义
      #   hooks/                      # 模块专属 Hooks (封装 TanStack Query 与数据派生)
      #   locales/                    # 模块级三语词条 (如适用)
      #   contract.ts                 # 跨模块共享 hook/类型门面 (避免通过 index.tsx 重导出非组件破坏 HMR)
      #   index.tsx                   # 模块页面主入口组件
    hooks/                            # 通用自定义 Hooks (use-mobile, use-dialog-state, use-table-url-state, use-account-identity)
    lib/                              # 基础通用工具库 (api-client.ts, auth-api.ts, i18n.ts, logger.ts, box-geometry.ts, media-url.ts, form-error.ts, utils.ts 等)
                                      #   设计令牌唯一来源：status-palette.ts (§1.3.3 四级状态色板)
                                      #                      category-palette.ts (§1.3.6 分类色板)
    locales/                          # 全局共享三语词条 (en, zh-Hans, zh-Hant)
    routes/                           # TanStack Router 文件系统路由层
      __root.tsx                      # 根路由 (注入 QueryClient, Toaster, Devtools 等)
      _authenticated/                 # 鉴权路由组 (挂载 AuthenticatedLayout 框架)
        route.tsx                     # 鉴权布局注入点 (经 overlay 插槽注入跨路由全局指示器)
        index.tsx                     # 控制台入口 (/)，重定向到实时监看
        algorithms/                   # 独立业务页面路由：algorithms, audit, cameras, image-search,
        audit/                        #   live, persons, records, spatial, tasks, errors/$error.tsx
        cameras/
        errors/
        image-search/
        live/
        persons/
        records/
        settings/                     # 系统设置子路由组 (含 appearance, network, storage, system, time,
                                      #   以及 gb28181.tsx, alert-push.tsx, api-tokens.tsx)
        spatial/
        tasks/
      (auth)/                         # 认证独立路由组 (sign-in.tsx)
      (errors)/                       # 错误页面路由组 (401.tsx, 403.tsx, 404.tsx, 500.tsx, 503.tsx)
    stores/                           # Zustand 客户端状态 (auth-store.ts 等)
    styles/                           # 样式定义 (index.css, theme.css - 基于 Tailwind CSS v4 & OKLCH)
    test-utils/                       # Playwright 浏览器测试通用工具库 (测试与源码同目录共置，视觉对比截图位于各 __screenshots__/)
    routeTree.gen.ts                  # ⚠️ TanStack Router 自动生成的路由树定义 (严禁手动修改)
    main.tsx                          # 应用根挂载入口
```

---

## 2. 路由层与特性层分离契约 (Route vs Feature Boundary)

为保证代码高可维护性与测试独立性，路由层与业务特性层必须遵循**极简接入契约**：

1. **`src/routes/` 仅做薄封装 (Thin Route)**：
   - 职责限于：URL 路径声明、路由级鉴权守卫（`beforeLoad`）、Search Params 强类型校验（`validateSearch`）与挂载 Feature 主视图；
   - **严禁**在 `routes/` 文件中直接书写百行以上的复杂表单、接口请求或内联 UI 细节。

   ```typescript
   // src/routes/_authenticated/cameras/index.tsx
   import { createFileRoute } from "@tanstack/react-router";
   import { z } from "zod";
   import { CamerasPage } from "@/features/cameras";

   const camerasSearchSchema = z.object({
     page: z.number().catch(1),
     pageSize: z.number().catch(10),
     search: z.string().optional(),
   });

   export const Route = createFileRoute("/_authenticated/cameras/")({
     validateSearch: (search) => camerasSearchSchema.parse(search),
     component: CamerasPage,
   });
   ```

2. **`src/features/<feature>/` 承载核心业务**：
   - 所有的业务交互、表格组装、弹窗控制、TanStack Query 逻辑全部闭环在 `features/<feature>` 内部；
   - 模块对外通过 `index.tsx` 暴露清晰的页面入口组件（如 `CameraPage`）或跨模块共享组件。
   - ⚠️ **非组件契约走 `contract.ts`，不走 `index.tsx`**：需要跨模块共享 hook / 类型 / 数据契约时，
     另建 `features/<feature>/contract.ts` 作为契约门面。`index.tsx` 是路由页面入口，在其中 re-export
     非组件会触发 `react-refresh/only-export-components`，破坏 HMR 边界。
     例：`features/cameras/contract.ts` 向 `features/live` 提供 `Camera`/`Stream` 契约、
     `useAllCameras` 与 `useCameraEvents`，使实时预览页无需为 `/cameras` 响应二次建模。

---

## 3. UI 原子组件保护铁律 (`components/ui/`)

`satnaing/shadcn-admin` 脚手架针对 **RTL（从右至左语言支持）** 与 **后台控制台密集交互** 对原生 shadcn/ui 组件进行了增强与深度微调：

- **受保护的定制组件**：`sidebar`, `dialog`, `sheet`, `table`, `select`, `dropdown-menu`, `command`, `alert-dialog`, `calendar`, `switch`, `scroll-area`, `sonner`, `separator` 等。
- ⚠️ **禁止随意覆盖更新**：严禁执行 `npx shadcn@latest add <component> --overwrite` 机械覆盖已有组件！
- 若因上游缺陷确需升级某一原子组件，必须先比对 Git Diff，将原组件中的 RTL 适配（如 `dir` 属性处理、位置判定）和样式微调合并回新版中。

---

## 4. 模块导入与别名铁律

1. **统一使用 `@/` 别名**：在 `tsconfig.json` 与 `vite.config.ts` 中配置 `@/` 指向 `src/`。严禁出现两级以上的相对路径导入（如 `../../../../components/ui/button`）。
2. **跨模块公共导出边界（ESLint 强制）**：
   - `web/eslint.config.js` 基于原生 `no-restricted-imports` 动态读取 `src/features/` 目录，禁止跨特性深层导入内部文件，只放行 `@/features/<name>`、`@/features/<name>/index` 与 `@/features/<name>/contract`（与 5 个 `ListPage` 的 `Header`/`Main` 守卫合并生效）：
     ```typescript
     import { CameraCard, type Camera } from "@/features/cameras"; // ✅ 正确
     import { useAllCameras } from "@/features/cameras/contract"; // ✅ 正确
     // ❌ 严禁穿透导入私有路径: '@/features/cameras/components/CameraCard'
     ```
3. **共享层禁止反向导入特性（零例外，ESLint 强制）**：
   - `src/{components,hooks,context,stores,lib}/`（排除 `**/*.test.{ts,tsx}` 与静态 locale 聚合入口 `src/lib/i18n.ts`）严禁导入 `@/features` / `@/features/**`。
   - 跨特性共享的纯会话 API 置于 `src/lib/auth-api.ts`（`features/auth/api/auth-api.ts` 仅作 re-export）；跨路由全局浮层通过 `AuthenticatedLayout` 的 `overlay` 插槽由 `src/routes/_authenticated/route.tsx` 注入。
4. **禁止内部反向循环引用**：
   - 特性内部文件相互引用时使用相对路径（如 `./components/CameraCard`），**严禁**在内部通过 `from './index'` 或 `from '@/features/cameras'` 反向导入自身，防止打包时产生循环依赖（Circular Dependency）。
