import type { RouteRecordRaw } from 'vue-router';

/**
 * wzai: about/profile 由 `system.ts` 统一提供给 frontend 兜底，
 * backend 模式则由 Go 服务下发（buildMenuTree 的隐藏节点）。
 * 此处留空以避免重复注册同名路由。
 */
const routes: RouteRecordRaw[] = [];

export default routes;
