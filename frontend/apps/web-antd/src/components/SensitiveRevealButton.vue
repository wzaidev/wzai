<script lang="ts" setup>
import { ref, watch } from 'vue';

import { Alert, Button, InputPassword, message, Modal } from 'ant-design-vue';

import { apiErrorMessage } from '#/api';

defineOptions({ name: 'SensitiveRevealButton' });

const props = withDefaults(
  defineProps<{
    /** Called with the current account's password; resolves with revealed data. */
    action: (password: string) => Promise<any>;
    block?: boolean;
    buttonText?: string;
    danger?: boolean;
    description?: string;
    size?: 'large' | 'middle' | 'small';
    title: string;
    type?: 'default' | 'dashed' | 'link' | 'primary' | 'text';
  }>(),
  {
    block: false,
    buttonText: '揭示',
    danger: false,
    description:
      '敏感信息揭示需要输入当前账号密码进行二次确认，本次操作会写入审计日志。',
    size: 'small',
    type: 'default',
  },
);

const pwdOpen = ref(false);
const loading = ref(false);
const password = ref('');
const resultOpen = ref(false);
const resultText = ref('');

watch(pwdOpen, (open) => {
  if (!open) password.value = '';
});

function formatResult(data: any): string {
  if (typeof data === 'string') {
    try {
      return JSON.stringify(JSON.parse(data), null, 2);
    } catch {
      return data;
    }
  }
  try {
    return JSON.stringify(data, null, 2);
  } catch {
    return String(data);
  }
}

async function confirmReveal() {
  if (!password.value) {
    message.warning('请输入当前账号密码');
    return;
  }
  loading.value = true;
  try {
    const data = await props.action(password.value);
    resultText.value = formatResult(data);
    pwdOpen.value = false;
    password.value = '';
    resultOpen.value = true;
  } catch (e: any) {
    message.error(apiErrorMessage(e, '揭示失败'));
  } finally {
    loading.value = false;
  }
}

function clearResult() {
  resultOpen.value = false;
  resultText.value = '';
}
</script>

<template>
  <Button
    :block="block"
    :danger="danger"
    :loading="loading"
    :size="size"
    :type="type"
    @click.stop="pwdOpen = true"
  >
    {{ buttonText }}
  </Button>

  <Modal
    v-model:open="pwdOpen"
    :confirm-loading="loading"
    :title="title"
    cancel-text="取消"
    ok-text="确认揭示"
    @ok="confirmReveal"
  >
    <Alert
      class="mb-3"
      :description="description"
      show-icon
      type="warning"
    />
    <InputPassword
      v-model:value="password"
      autocomplete="current-password"
      placeholder="当前账号密码"
      @press-enter="confirmReveal"
    />
  </Modal>

  <Modal
    :open="resultOpen"
    :title="title"
    :width="720"
    @cancel="clearResult"
  >
    <Alert
      class="mb-3"
      description="敏感信息仅本次临时展示，不会长期缓存；本次操作已写入审计日志。请勿截图分享或长期保存，关闭后页面中的明文将立即清除。"
      message="敏感信息（已审计）"
      show-icon
      type="warning"
    />
    <p class="mb-2 text-xs text-gray-500">以下是本次揭示结果（JSON）：</p>
    <pre
      class="max-h-96 overflow-auto rounded bg-gray-50 p-3 text-xs leading-5 dark:bg-gray-900"
      >{{ resultText }}</pre
    >
    <div class="mt-4 flex justify-end">
      <Button type="primary" @click="clearResult">我已查看，关闭并清除</Button>
    </div>
  </Modal>
</template>
