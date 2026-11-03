import { createRouter, createWebHistory, type RouteRecordRaw } from 'vue-router'
import { getToken, getGroupName, setUnauthorizedHandler, type Role } from './lib/api'
import { adminSnapshot, groupSnapshot } from './lib/store'

const routes: RouteRecordRaw[] = [
  { path: '/', redirect: () => (getToken('system') ? '/admin' : '/login') },
  { path: '/login', name: 'login', component: () => import('./views/LoginView.vue') },

  // 系统管理员
  {
    path: '/admin',
    component: () => import('./views/admin/AdminLayout.vue'),
    meta: { role: 'system' },
    children: [
      { path: '', redirect: '/admin/overview' },
      { path: 'overview', name: 'admin-overview', component: () => import('./views/admin/OverviewView.vue') },
      { path: 'groups', name: 'admin-groups', component: () => import('./views/admin/GroupsView.vue') },
      { path: 'devices', name: 'admin-devices', component: () => import('./views/admin/DevicesView.vue') },
      { path: 'files', name: 'admin-files', component: () => import('./views/admin/FilesView.vue') },
      { path: 'events', name: 'admin-events', component: () => import('./views/admin/EventsView.vue') },
      { path: 'metrics', name: 'admin-metrics', component: () => import('./views/admin/MetricsView.vue') },
      { path: 'p2p', name: 'admin-p2p', component: () => import('./views/admin/P2PStatsView.vue') },
      { path: 'config', name: 'admin-config', component: () => import('./views/admin/ConfigView.vue') },
    ],
  },

  // 群组管理员
  {
    path: '/group',
    component: () => import('./views/group/GroupLayout.vue'),
    meta: { role: 'group' },
    children: [
      { path: '', redirect: '/group/overview' },
      { path: 'overview', name: 'group-overview', component: () => import('./views/group/OverviewView.vue') },
      { path: 'security', name: 'group-security', component: () => import('./views/group/SecurityView.vue') },
    ],
  },

  { path: '/:pathMatch(.*)*', redirect: '/' },
]

const router = createRouter({
  // history 模式：URL 干净，但需要服务端回退到 index.html（已实现）
  history: createWebHistory(),
  routes,
})

// 路由守卫：按 meta.role 检查对应凭据，避免未登录看到半截页面
router.beforeEach((to) => {
  const role = to.meta.role as 'system' | 'group' | undefined
  if (!role) return true
  if (!getToken(role)) return { path: '/login', query: { need: role } }
  if (role === 'group' && !getGroupName()) return { path: '/login', query: { need: role } }
  return true
})

// 会话失效（401）时统一回落登录页。
//
// 触发场景：24h 过期、管理员被重置密码（RevokeScope 踢掉该群组全部会话）、
// 系统管理员重启服务器（RevokeAll）。没有这个回调时，页面会停在空表格上。
setUnauthorizedHandler((role: Role) => {
  // 清掉该角色残留的快照，避免下一个登录者看到上一个人的数据
  if (role === 'system') adminSnapshot.value = null
  else groupSnapshot.value = null
  const target = role === 'system' ? '/admin' : '/group'
  if (router.currentRoute.value.path.startsWith(target)) {
    router.replace({ path: '/login', query: { need: role, expired: '1' } })
  }
})

export default router
