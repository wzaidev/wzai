<script setup lang="ts">
import type { VbenFormSchema } from '#/adapter/form';

import { computed, ref } from 'vue';

import { ProfilePasswordSetting, z } from '@vben/common-ui';
import { message } from 'ant-design-vue';

import { requestClient } from '#/api/request';

const tokenInfo = ref<{ token: string; expireAt: string } | null>(null);

const formSchema = computed((): VbenFormSchema[] => {
  return [
    {
      fieldName: 'newToken',
      label: '新访问令牌',
      component: 'VbenInputPassword',
      componentProps: {
        placeholder: '输入新令牌（48位 hex），留空则自动生成',
      },
    },
    {
      fieldName: 'confirmToken',
      label: '确认令牌',
      component: 'VbenInputPassword',
      componentProps: {
        placeholder: '再次输入令牌',
      },
      dependencies: {
        rules(values) {
          const { newToken } = values;
          return z
            .string({ error: '请再次输入令牌' })
            .min(1, { message: '请再次输入令牌' })
            .refine((value) => value === newToken, {
              message: '两次输入的令牌不一致',
            });
        },
        triggerFields: ['newToken'],
      },
    },
  ];
});

async function handleSubmit() {
  try {
    const resp = await requestClient.post('/auth/refresh');
    tokenInfo.value = resp;
    message.success('令牌已续期');
  } catch (e: any) {
    message.error(`续期失败: ${e?.message ?? e}`);
  }
}
</script>
<template>
  <div>
    <ProfilePasswordSetting
      class="w-1/3"
      :form-schema="formSchema"
      title="令牌续期"
      submit-text="续期令牌"
      @submit="handleSubmit"
    />
    <div v-if="tokenInfo" class="mt-4 p-3 bg-gray-50 rounded text-sm">
      <p>新令牌: <code>{{ tokenInfo.token }}</code></p>
      <p>有效期至: {{ tokenInfo.expiresAt }}</p>
    </div>
  </div>
</template>
