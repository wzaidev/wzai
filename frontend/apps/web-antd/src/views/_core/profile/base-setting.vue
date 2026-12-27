<script setup lang="ts">
import type { BasicOption } from '@vben/types';

import type { VbenFormSchema } from '#/adapter/form';

import { computed, onMounted, ref } from 'vue';

import { ProfileBaseSetting } from '@vben/common-ui';
import { useAccessStore, useUserStore } from '@vben/stores';

const profileBaseSettingRef = ref();

const ROLE_OPTIONS: BasicOption[] = [
  { label: '超级管理员', value: 'super' },
];

const formSchema = computed((): VbenFormSchema[] => {
  return [
    { fieldName: 'realName', component: 'Input', label: '名称' },
    { fieldName: 'username', component: 'Input', label: '用户名' },
    {
      fieldName: 'roles',
      component: 'Select',
      componentProps: { mode: 'tags', options: ROLE_OPTIONS },
      label: '角色',
    },
    {
      fieldName: 'introduction',
      component: 'Textarea',
      label: '说明',
    },
  ];
});

onMounted(() => {
  // wzai: no backend user API; pull from store (filled by auth stub).
  const userStore = useUserStore();
  const accessStore = useAccessStore();
  const token = accessStore.accessToken ?? '';
  profileBaseSettingRef.value?.getFormApi().setValues({
    realName: userStore.userInfo?.realName ?? 'wzai',
    username: userStore.userInfo?.username ?? 'admin',
    roles: userStore.userInfo?.roles ?? ['super'],
    introduction: `WebUI 访问令牌: ${token.slice(0, 8)}...${token.slice(-4)}`,
  });
});
</script>
<template>
  <ProfileBaseSetting ref="profileBaseSettingRef" :form-schema="formSchema" />
</template>
