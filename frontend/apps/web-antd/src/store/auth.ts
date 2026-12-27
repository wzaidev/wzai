import type { AuthApi } from '#/api';
import type { Recordable, UserInfo } from '@vben/types';

import { computed, ref } from 'vue';
import { useRouter } from 'vue-router';

import { LOGIN_PATH } from '@vben/constants';
import { preferences } from '@vben/preferences';
import { resetAllStores, useAccessStore, useUserStore } from '@vben/stores';

import { notification } from 'ant-design-vue';
import { defineStore } from 'pinia';

import { loginApi, logoutApi, meApi, registerApi, setupRootApi } from '#/api';
import { $t } from '#/locales';

/** Only allow same-origin absolute paths as post-login redirect targets. */
function safeRedirect(target: unknown, fallback: string): string {
  if (typeof target !== 'string' || !target) return fallback;
  let path = target;
  try {
    path = decodeURIComponent(target);
  } catch {
    // keep raw value
  }
  if (!path.startsWith('/') || path.startsWith('//')) return fallback;
  return path;
}

export const useAuthStore = defineStore('auth', () => {
  const accessStore = useAccessStore();
  const userStore = useUserStore();
  const router = useRouter();

  const loginLoading = ref(false);
  /** Full /api/auth/me payload for the signed-in account (DB control plane). */
  const me = ref<AuthApi.MeResult | null>(null);

  const isRoot = computed(() => Boolean(me.value?.is_root));
  const meAgents = computed(() => me.value?.agents ?? []);
  const mePerms = computed(
    () => me.value?.perms ?? me.value?.permissions ?? [],
  );

  /** Permission-code check (root/super groups carry "*"). */
  function hasPerm(code: string): boolean {
    const perms = mePerms.value;
    return perms.includes('*') || perms.includes(code);
  }

  /** Role of the current account on an agent ('' when unknown / not a member). */
  function agentRole(agentId: number | string): string {
    if (isRoot.value) return 'owner';
    const id = Number(agentId);
    const hit = meAgents.value.find((a) => Number(a.id) === id);
    return hit?.role ?? '';
  }

  function currentRouteRedirect(fallback: string): string {
    const query = router.currentRoute.value?.query ?? {};
    return safeRedirect(query.redirect, fallback);
  }

  /**
   * 登录。两个路径任一：
   *  - { username, password } 走密码校验
   *  - { token } 走 bot 签发的 5 分钟令牌
   */
  async function authLogin(
    params: Recordable<any>,
    onSuccess?: () => Promise<void> | void,
  ) {
    let userInfo: null | UserInfo = null;
    try {
      loginLoading.value = true;
      const loginRes = await loginApi({
        password: params.password,
        token: params.token,
        username: params.username,
      });

      if (loginRes?.token) {
        accessStore.setAccessToken(loginRes.token);
        accessStore.setAccessCodes(loginRes.perms ?? []);
        const fetchUserInfoResult = await fetchUserInfo();
        userInfo = fetchUserInfoResult;
        accessStore.setIsAccessChecked(false);

        if (accessStore.loginExpired) {
          accessStore.setLoginExpired(false);
        } else {
          onSuccess
            ? await onSuccess?.()
            : await router.push(
                currentRouteRedirect(
                  userInfo?.homePath || preferences.app.defaultHomePath,
                ),
              );
        }

        if (userInfo?.realName) {
          notification.success({
            description: `${$t('authentication.loginSuccessDesc')}:${userInfo?.realName}`,
            duration: 3,
            message: $t('authentication.loginSuccess'),
          });
        }
      }
    } finally {
      loginLoading.value = false;
    }

    return { userInfo };
  }

  /**
   * 注册：bot 注册码 / 邀请码 / 开放注册 / IM 自动注册。
   * 返回后端结果：成功且立即激活时包含 token，待审批时包含 status（无 token）。
   */
  async function authRegister(params: AuthApi.RegisterParams) {
    const res = await registerApi(params);
    const token = (res as any)?.token;
    if (token) {
      const perms = (res as any)?.perms ?? [];
      accessStore.setAccessToken(token);
      accessStore.setAccessCodes(perms);
      const info = await fetchUserInfo();
      accessStore.setIsAccessChecked(false);
      await router.push(
        currentRouteRedirect(
          info?.homePath || preferences.app.defaultHomePath,
        ),
      );
      notification.success({ message: '注册并登录成功' });
    }
    return res;
  }

  /** 应用一个已签发的会话（IM 一键登录等），并拉取账号信息。 */
  async function applySessionToken(token: string, perms?: string[]) {
    accessStore.setAccessToken(token);
    accessStore.setAccessCodes(perms ?? []);
    accessStore.setIsAccessChecked(false);
    return await fetchUserInfo();
  }

  /** 首次启用：初始化 root 密码并顶替 login */
  async function authSetupRoot(password: string) {
    const res = await setupRootApi(password);
    if (res?.token) {
      accessStore.setAccessToken(res.token);
      accessStore.setAccessCodes(res.perms ?? []);
      const info = await fetchUserInfo();
      accessStore.setIsAccessChecked(false);
      await router.push(
        currentRouteRedirect(
          info?.homePath || preferences.app.defaultHomePath,
        ),
      );
      notification.success({ message: 'root 密码已设置' });
    }
  }

  async function logout(redirect: boolean = true) {
    try {
      await logoutApi();
    } catch {
      // 后端会话可能已失效；本地清干净即可
    }
    resetAllStores();
    me.value = null;
    accessStore.setLoginExpired(false);

    await router.replace({
      path: LOGIN_PATH,
      query: redirect
        ? {
            redirect: encodeURIComponent(router.currentRoute.value.fullPath),
          }
        : {},
    });
  }

  async function fetchUserInfo() {
    const meRes = await meApi();
    me.value = meRes;
    const displayName = meRes.user?.display_name || meRes.user?.name || '';
    const userInfo = {
      avatar: '',
      userId: String(meRes.user?.id ?? meRes.user?.name ?? ''),
      username: meRes.user?.name ?? '',
      realName: displayName,
      roles: meRes.perms ?? [],
      homePath: preferences.app.defaultHomePath,
      desc: `group: ${meRes.user?.group ?? ''}`,
    } as unknown as UserInfo;
    userStore.setUserInfo(userInfo);
    return userInfo;
  }

  function $reset() {
    loginLoading.value = false;
    me.value = null;
  }

  return {
    $reset,
    agentRole,
    applySessionToken,
    authLogin,
    authRegister,
    authSetupRoot,
    fetchUserInfo,
    hasPerm,
    isRoot,
    loginLoading,
    logout,
    me,
    meAgents,
    mePerms,
  };
});
