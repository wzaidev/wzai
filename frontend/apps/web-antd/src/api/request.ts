/**
 * 该文件可自行根据业务逻辑进行调整
 */
import type { RequestClientOptions } from '@vben/request';

import { useAppConfig } from '@vben/hooks';
import { preferences } from '@vben/preferences';
import {
  authenticateResponseInterceptor,
  defaultResponseInterceptor,
  RequestClient,
} from '@vben/request';
import { useAccessStore } from '@vben/stores';

import { useAuthStore } from '#/store';

import { refreshTokenApi } from './core';

const { apiURL } = useAppConfig(import.meta.env, import.meta.env.PROD);

/**
 * Read a non-HttpOnly cookie (used for the CSRF double-submit value).
 */
function readCsrfCookie(): string {
  if (typeof document === 'undefined') return '';
  const match = document.cookie.match(/(?:^|;\s*)wz_csrf=([^;]*)/);
  return match?.[1] ? decodeURIComponent(match[1]) : '';
}

/**
 * Attach a request id so backend logs stay correlatable with the UI.
 */
function newRequestId(): string {
  const c = typeof crypto !== 'undefined' ? crypto : undefined;
  if (c && typeof c.randomUUID === 'function') {
    return c.randomUUID().slice(0, 16);
  }
  return Math.random().toString(16).slice(2, 10);
}

function createRequestClient(baseURL: string, options?: RequestClientOptions) {
  const client = new RequestClient({
    ...options,
    baseURL,
  });

  /**
   * 重新认证逻辑
   */
  async function doReAuthenticate() {
    console.warn('Access token or refresh token is invalid or expired. ');
    const accessStore = useAccessStore();
    const authStore = useAuthStore();
    accessStore.setAccessToken(null);
    if (
      preferences.app.loginExpiredMode === 'modal' &&
      accessStore.isAccessChecked
    ) {
      accessStore.setLoginExpired(true);
    } else {
      await authStore.logout();
    }
  }

  /**
   * 刷新token逻辑 — wzai: 后端签发新的 bearer token
   */
  async function doRefreshToken() {
    const accessStore = useAccessStore();
    const resp = await refreshTokenApi();
    const newToken = resp?.token ?? '';
    accessStore.setAccessToken(newToken);
    return newToken;
  }

  function formatToken(token: null | string) {
    return token ? `Bearer ${token}` : null;
  }

  // 请求头处理
  client.addRequestInterceptor({
    fulfilled: async (config) => {
      const accessStore = useAccessStore();

      config.headers.Authorization = formatToken(accessStore.accessToken);
      config.headers['Accept-Language'] = preferences.app.locale;
      // wzai CSRF: echo the read-only cookie value in a header so the backend
      // can prove the write came from same-origin JS, not a cross-site form.
      const csrf = readCsrfCookie();
      if (csrf) config.headers['X-CSRF-Token'] = csrf;
      config.headers['X-Request-Id'] = newRequestId();
      return config;
    },
  });

  // 处理返回的响应数据格式
  client.addResponseInterceptor(
    defaultResponseInterceptor({
      codeField: 'code',
      dataField: 'data',
      successCode: 0,
    }),
  );

  // token过期的处理
  client.addResponseInterceptor(
    authenticateResponseInterceptor({
      client,
      doReAuthenticate,
      doRefreshToken,
      enableRefreshToken: preferences.app.enableRefreshToken,
      formatToken,
    }),
  );

  // 通用的错误处理,如果没有进入上面的错误处理逻辑，就会进入这里
  // wzai: silent — pages show their own errors; don't spam toasts.
  // client.addResponseInterceptor(
  //   errorMessageResponseInterceptor((msg: string, error) => {
  //     const responseData = error?.response?.data ?? {};
  //     const errorMessage = responseData?.error ?? responseData?.message ?? '';
  //     message.error(errorMessage || msg);
  //   }),
  // );

  return client;
}

export const requestClient = createRequestClient(apiURL, {
  responseReturn: 'data',
});

// Login/refresh run on an unauthenticated client, but they are still writes,
// so they need the CSRF header too.
export const baseRequestClient = new RequestClient({ baseURL: apiURL });
baseRequestClient.addRequestInterceptor({
  fulfilled: async (config) => {
    const csrf = readCsrfCookie();
    if (csrf) config.headers['X-CSRF-Token'] = csrf;
    return config;
  },
});

/**
 * "Guest" client for public endpoints that may also be called while signed in
 * (IM one-time token redeem, registration, ...).
 *
 * It sends the current bearer token when one exists so authenticated purposes
 * (link_identity / agent_invite) work, but it does NOT run the global
 * 401 -> refresh -> logout redirect logic. Pages using it decide themselves
 * whether a 401 means "please sign in first".
 */
export const guestRequestClient = new RequestClient({
  baseURL: apiURL,
  responseReturn: 'data',
});
guestRequestClient.addRequestInterceptor({
  fulfilled: async (config) => {
    const accessStore = useAccessStore();
    const token = accessStore.accessToken;
    if (token) config.headers.Authorization = `Bearer ${token}`;
    config.headers['Accept-Language'] = preferences.app.locale;
    const csrf = readCsrfCookie();
    if (csrf) config.headers['X-CSRF-Token'] = csrf;
    config.headers['X-Request-Id'] = newRequestId();
    return config;
  },
});
guestRequestClient.addResponseInterceptor(
  defaultResponseInterceptor({
    codeField: 'code',
    dataField: 'data',
    successCode: 0,
  }),
);
