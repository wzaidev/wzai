import {
  appCopyrightPreferences,
  defineOverridesPreferences,
  definePreferencesExtension,
} from '@vben/preferences';

import { preferences, updatePreferences } from '@vben/preferences';

/** wzai: the Go service owns the menu, so backend access mode is mandatory. */
const ACCESS_MODE = 'backend' as const;

interface WebAntdPreferencesExtension {
  defaultTableSize: number;
  enableFormFullscreen: boolean;
  reportTitle: string;
  tenantMode: 'multi' | 'single';
}

/**
 * @description 项目配置文件
 * 只需要覆盖项目中的一部分配置，不需要的配置不用覆盖，会自动使用默认配置
 * !!! 更改配置后请清空缓存，否则可能不生效
 */
export const overridesPreferences = defineOverridesPreferences({
  // overrides
  app: {
    name: import.meta.env.VITE_APP_TITLE,
    // wzai: backend-driven menus — the Go service filters by user group perms.
    accessMode: ACCESS_MODE,
    // wzai webui: disable external health-check requests that surface as
    // "内部服务器错误" toasts in the default layout.
    enableCheckUpdates: false,
    enablePreferences: false,
    enableRefreshToken: true,
  },
  copyright: appCopyrightPreferences,
});

/**
 * Preferences are persisted to storage and CACHED VALUES WIN over the defaults
 * above (see PreferenceManager.initPreferences: `cachedPreferences` is merged
 * last). A returning user who ever had `frontend` cached would silently fall
 * back to static routes and miss every page the backend now defines.
 *
 * Pinning it after initialization makes the mode authoritative: menu and
 * permissions come from /api/menu/all only, and adding a page needs no rebuild.
 */
export function pinAccessMode() {
  if (preferences.app.accessMode !== ACCESS_MODE) {
    updatePreferences({ app: { accessMode: ACCESS_MODE } });
  }
}

export const preferencesExtension =
  definePreferencesExtension<WebAntdPreferencesExtension>({
    tabLabel: 'preferences.antd.tabLabel',
    title: 'preferences.antd.title',
    fields: [
      {
        component: 'switch',
        defaultValue: true,
        key: 'enableFormFullscreen',
        label: 'preferences.antd.fields.enableFormFullscreen.label',
        tip: 'preferences.antd.fields.enableFormFullscreen.tip',
      },
      {
        component: 'select',
        defaultValue: 'single',
        key: 'tenantMode',
        label: 'preferences.antd.fields.tenantMode.label',
        options: [
          {
            label: 'preferences.antd.fields.tenantMode.options.single.label',
            value: 'single',
          },
          {
            label: 'preferences.antd.fields.tenantMode.options.multi.label',
            value: 'multi',
          },
        ],
      },
      {
        component: 'number',
        componentProps: {
          max: 200,
          min: 10,
          step: 10,
        },
        defaultValue: 20,
        key: 'defaultTableSize',
        label: 'preferences.antd.fields.defaultTableSize.label',
      },
      {
        component: 'input',
        defaultValue: '',
        key: 'reportTitle',
        label: 'preferences.antd.fields.reportTitle.label',
        placeholder: 'preferences.antd.fields.reportTitle.placeholder',
      },
    ],
  });
