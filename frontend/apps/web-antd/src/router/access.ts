import type {
  ComponentRecordType,
  GenerateMenuAndRoutesOptions,
} from '@vben/types';

import { generateAccessible } from '@vben/access';
import { preferences } from '@vben/preferences';

import { message } from 'ant-design-vue';

import { getAllMenusApi } from '#/api';
import { BasicLayout, IFrameView } from '#/layouts';
import { $t } from '#/locales';
import { useAuthStore } from '#/store';

import { buildControlMenu } from './control-menu';

const forbiddenComponent = () => import('#/views/_core/fallback/forbidden.vue');

async function generateAccess(options: GenerateMenuAndRoutesOptions) {
  const pageMap: ComponentRecordType = import.meta.glob('../views/**/*.vue');

  const layoutMap: ComponentRecordType = {
    BasicLayout,
    IFrameView,
  };

  return await generateAccessible(preferences.app.accessMode, {
    ...options,
    fetchMenuListAsync: async () => {
      message.loading({
        content: `${$t('common.loadingMenu')}...`,
        duration: 1.5,
      });
      const menus = (await getAllMenusApi()) ?? [];
      // Merge the frontend-owned control-plane pages into the backend menu
      // tree, gated by /api/auth/me (is_root / agents roles / perms).
      const authStore = useAuthStore();
      if (!authStore.me) {
        try {
          await authStore.fetchUserInfo();
        } catch {
          // fall through: no control-plane menu when /auth/me is unavailable
        }
      }
      const control = buildControlMenu(authStore.me);
      if (control) menus.push(control as any);
      return menus;
    },
    // 无权限访问时跳转到 403 页面
    forbiddenComponent,
    // 当 route.meta.menuVisibleWithForbidden = true 时使用
    layoutMap,
    pageMap,
  });
}

export { generateAccess };
