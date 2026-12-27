import type { RouteRecordRaw } from 'vue-router';

/**
 * wzai 采用 **backend** 权限模式：菜单、路由、权限全部由 Go 服务下发
 * （`service/webui/webui.go` 的 `buildMenuTree` → `GET /api/menu/all`）。
 *
 * 因此这里**不再**定义页面路由 —— 曾经在这里维护的 `/system/*`、`/dashboard`
 * 静态副本已于本次改动删除，避免「改一处忘另一处」。新增页面只需改 Go。
 *
 * 保留的唯一静态条目是平台必需的基础设施页：它们不经过权限树，但登录页、
 * 用户下拉菜单等直接按路由名跳转，必须始终存在，否则 backend 不可用时连
 * 个人中心都会 404。
 */
const routes: RouteRecordRaw[] = [
  {
    name: 'Profile',
    path: '/profile',
    component: () => import('#/views/_core/profile/index.vue'),
    meta: { hideInMenu: true, title: '个人中心' },
  },
  {
    name: 'About',
    path: '/about',
    component: () => import('#/views/_core/about/index.vue'),
    meta: { hideInMenu: true, icon: 'lucide:info', title: '关于' },
  },
];

export default routes;
