<script lang="ts" setup>
import type { VbenFormSchema } from '@vben/common-ui';

import { computed, onMounted, ref } from 'vue';

import { AuthenticationLogin, z } from '@vben/common-ui';
import { message } from 'ant-design-vue';

import { apiErrorMessage, authStatusApi } from '#/api';
import { useAuthStore } from '#/store';

defineOptions({ name: 'Login' });

const authStore = useAuthStore();

// 首次部署：后端会报告 rootNeedsPassword=true，进入 root 密码初始化流程
const rootSetupMode = ref(false);
onMounted(async () => {
  try {
    const s = await authStatusApi();
    rootSetupMode.value = Boolean(s?.rootNeedsPassword);
  } catch {
    rootSetupMode.value = false;
  }
});

const formSchema = computed((): VbenFormSchema[] => {
  if (rootSetupMode.value) {
    return [
      {
        component: 'VbenInput',
        defaultValue: 'root',
        dependencies: { show: () => false, triggerFields: [] },
        fieldName: 'username',
        label: '账号',
      },
      {
        component: 'VbenInputPassword',
        componentProps: { placeholder: '为 root 设置一个密码（≥6 位）' },
        fieldName: 'password',
        label: 'Root 密码',
        rules: z.string().min(6, { message: '至少 6 位' }),
      },
      {
        component: 'VbenInputPassword',
        componentProps: { placeholder: '再次输入' },
        dependencies: {
          rules(values) {
            return z
              .string()
              .min(1, { message: '请再次输入' })
              .refine((v) => v === values.password, {
                message: '两次输入不一致',
              });
          },
          triggerFields: ['password'],
        },
        fieldName: 'confirm',
        label: '确认密码',
      },
    ];
  }
  return [
    {
      component: 'VbenInput',
      componentProps: {
        placeholder: '用户名（默认 root；新账号请先注册或由管理员创建）',
      },
      fieldName: 'username',
      label: '账号',
      rules: z.string().min(1, { message: '请输入账号' }),
    },
    {
      component: 'VbenInputPassword',
      componentProps: {
        placeholder: '账号密码（也兼容机器人 `.auth login` 签发的一次性令牌）',
      },
      fieldName: 'password',
      label: '密码 / 令牌',
      rules: z.string().min(1, { message: '请输入密码或令牌' }),
    },
  ];
});

async function handleSubmit(values: Record<string, any>) {
  try {
    if (rootSetupMode.value) {
      await authStore.authSetupRoot(values.password);
      return;
    }
    // 当 username/password 同时存在时按密码登录；只有 password 字段时按令牌登录
    const payload: Record<string, string> = {};
    if (values.username) payload.username = values.username;
    if (values.password) payload.password = values.password;
    await authStore.authLogin(payload);
  } catch (e: any) {
    message.error(apiErrorMessage(e, '登录失败'));
  }
}
</script>

<template>
  <div>
    <div
      v-if="rootSetupMode"
      class="mb-4 rounded border border-amber-400 bg-amber-50 p-3 text-sm text-amber-900"
    >
      首次启动：请为 root 账号设置初始密码。
    </div>
    <div
      v-else
      class="mb-4 rounded border border-blue-200 bg-blue-50 p-3 text-xs text-blue-900 dark:border-blue-900 dark:bg-blue-950"
    >
      支持账号密码登录；通过 IM
      一键登录链接（<code>/auth/im?token=…</code>）访问时会自动登录。没有账号？可使用注册入口或联系管理员。
    </div>
    <AuthenticationLogin
      :form-schema="formSchema"
      :loading="authStore.loginLoading"
      :show-code-login="false"
      :show-forget-password="false"
      :show-qrcode-login="false"
      :show-register="!rootSetupMode"
      :show-third-party-login="false"
      :submit-button-text="rootSetupMode ? '初始化 root' : '登录'"
      @submit="handleSubmit"
    />
  </div>
</template>
