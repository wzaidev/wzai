<script lang="ts" setup>
import type { VbenFormSchema } from '@vben/common-ui';

import { computed, ref } from 'vue';

import { AuthenticationRegister, z } from '@vben/common-ui';
import { message } from 'ant-design-vue';

import { useAuthStore } from '#/store';

defineOptions({ name: 'Register' });

const authStore = useAuthStore();
const loading = ref(false);

const formSchema = computed((): VbenFormSchema[] => {
  return [
    {
      component: 'VbenInput',
      componentProps: {
        placeholder: '机器人发送的 .auth register 一次性注册码（6 位）',
      },
      fieldName: 'code',
      label: '注册码',
      rules: z
        .string()
        .min(6, { message: '注册码至少 6 位' })
        .max(12, { message: '注册码过长' }),
    },
    {
      component: 'VbenInput',
      componentProps: { placeholder: '登录用户名；留空则自动按平台账号起名' },
      fieldName: 'username',
      label: '用户名',
    },
    {
      component: 'VbenInputPassword',
      componentProps: {
        passwordStrength: true,
        placeholder: '账号密码（≥6 位）',
      },
      fieldName: 'password',
      label: '密码',
      rules: z.string().min(6, { message: '至少 6 位' }),
    },
    {
      component: 'VbenInputPassword',
      componentProps: { placeholder: '再次输入密码' },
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
      fieldName: 'confirmPassword',
      label: '确认密码',
    },
  ];
});

async function handleSubmit(values: Record<string, string>) {
  loading.value = true;
  try {
    await authStore.authRegister({
      code: (values.code ?? '').toUpperCase().trim(),
      password: values.password ?? '',
      username: values.username || undefined,
    });
  } catch (e: any) {
    message.error(e?.message ?? '注册失败');
  } finally {
    loading.value = false;
  }
}
</script>

<template>
  <AuthenticationRegister
    :form-schema="formSchema"
    :loading="loading"
    @submit="handleSubmit"
  />
</template>
