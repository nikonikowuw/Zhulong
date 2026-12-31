import { createFileRoute, redirect } from '@tanstack/react-router'
import { useAuthStore } from '@/stores/auth-store'
import { AuthenticatedLayout } from '@/components/layout/authenticated-layout'
import { RecordsExportJobIndicator } from '@/features/records/job-indicator'

export const Route = createFileRoute('/_authenticated')({
  beforeLoad: async ({ location }) => {
    const { auth } = useAuthStore.getState()
    if (!auth.user) {
      // 尝试向后端校验当前 Session Cookie 并恢复用户信息
      const user = await auth.checkAuth()
      if (!user) {
        // 如果访问的是控制台首页，直接跳转 /sign-in，不在地址栏附加冗余的 ?redirect=%2F
        const isRoot = location.pathname === '/' || location.pathname === ''
        throw redirect({
          to: '/sign-in',
          search: isRoot
            ? undefined
            : {
                redirect: location.pathname,
              },
        })
      }
    }
  },
  // 导出任务不跟页面走：进度卡在路由装配层注入布局壳，跨路由可见
  component: () => (
    <AuthenticatedLayout overlay={<RecordsExportJobIndicator />} />
  ),
})
