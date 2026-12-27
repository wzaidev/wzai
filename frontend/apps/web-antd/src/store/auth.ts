import type { Recordable, UserInfo } from '@vben/types';

import { ref } from 'vue';
import { useRouter } from 'vue-router';

import { LOGIN_PATH } from '@vben/constants';
import { preferences } from '@vben/preferences';
import { resetAllStores, useAccessStore, useUserStore } from '@vben/stores';

import { notification } from 'ant-design-vue';
import { defineStore } from 'pinia';

import { loginApi, logoutApi, meApi, registerApi, setupRootApi } from '#/api';
import { $t } from '#/locales';

export const useAuthStore = defineStore('auth', () => {
  const accessStore = useAccessStore();
  const userStore = useUserStore();
  const router = useRouter();

  const loginLoading = ref(false);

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
        const [fetchUserInfoResult] = await Promise.all([fetchUserInfo()]);
        userInfo = fetchUserInfoResult;
        accessStore.setAccessCodes(loginRes.perms ?? []);

        if (accessStore.loginExpired) {
          accessStore.setLoginExpired(false);
        } else {
          onSuccess
            ? await onSuccess?.()
            : await router.push(
                userInfo?.homePath || preferences.app.defaultHomePath,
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

  /** 注册（bot 一次性注册码 -> 用户名 + 密码，自动登录） */
  async function authRegister(params: {
    code: string;
    password: string;
    username?: string;
  }) {
    const res = await registerApi(params);
    if (res?.token) {
      accessStore.setAccessToken(res.token);
      accessStore.setAccessCodes(res.perms ?? []);
      await fetchUserInfo();
      await router.push(preferences.app.defaultHomePath);
      notification.success({ message: '注册并登录成功' });
    }
  }

  /** 首次启用：初始化 root 密码并顶替 login */
  async function authSetupRoot(password: string) {
    const res = await setupRootApi(password);
    if (res?.token) {
      accessStore.setAccessToken(res.token);
      accessStore.setAccessCodes(res.perms ?? []);
      await fetchUserInfo();
      await router.push(preferences.app.defaultHomePath);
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
    const me = await meApi();
    const userInfo = {
      userId: me.user.name,
      username: me.user.name,
      realName: me.user.name,
      roles: me.perms ?? [],
      homePath: preferences.app.defaultHomePath,
      desc: `group: ${me.user.group}`,
    } as unknown as UserInfo;
    userStore.setUserInfo(userInfo);
    return userInfo;
  }

  function $reset() {
    loginLoading.value = false;
  }

  return {
    $reset,
    authLogin,
    authRegister,
    authSetupRoot,
    fetchUserInfo,
    loginLoading,
    logout,
  };
});
