import type { RouteRecordRaw } from 'vue-router';

/**
 * wzai: 插件页面由后端菜单下发（`buildMenuTree` 的 Plugins 分组，
 * 含 `/plugins`、`/plugins/config/:plugin/:name` 以及各插件注册的页面）。
 *
 * 因此这里不再重复定义路由 —— 曾经与后端不一致的静态副本已删除。
 */
const routes: RouteRecordRaw[] = [];

export default routes;
