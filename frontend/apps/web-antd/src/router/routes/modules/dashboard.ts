import type { RouteRecordRaw } from 'vue-router';

/**
 * wzai: dashboard 页同样由后端菜单下发（`/dashboard` 兜底 + 插件页）。
 * 为避免与 backend 菜单重复定义，这里不再注册静态路由。
 *
 * 保留文件是为了让 `accessRoutes` 的合并逻辑保持稳定；如需在 frontend
 * 模式下本地兜底，可在此重新添加条目。
 */
const routes: RouteRecordRaw[] = [];

export default routes;
