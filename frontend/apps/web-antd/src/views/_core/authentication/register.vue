<script lang="ts" setup>
import { reactive, ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import {
  Alert,
  Button,
  Form,
  FormItem,
  Input,
  InputPassword,
  message,
  TabPane,
  Tabs,
} from 'ant-design-vue';

import { apiErrorMessage } from '#/api';
import { useAuthStore } from '#/store';

defineOptions({ name: 'Register' });

const route = useRoute();
const router = useRouter();
const authStore = useAuthStore();

type TabKey = 'account' | 'bot' | 'im';
const activeTab = ref<TabKey>('account');
const loading = ref(false);
const pendingTip = ref('');

const prefillInvite = (() => {
  const v = route.query.invite ?? route.query.code ?? '';
  return String(Array.isArray(v) ? (v[0] ?? '') : v);
})();

const accountForm = reactive({
  username: '',
  password: '',
  confirm: '',
  invite_code: prefillInvite,
});

const imForm = reactive({
  platform: '',
  im_user_id: '',
  nickname: '',
  username: '',
  password: '',
});

const botForm = reactive({
  code: '',
  username: '',
  password: '',
  confirm: '',
});

function showPending(res: any) {
  const status = String(res?.status ?? '');
  if (status === 'pending') {
    pendingTip.value =
      '注册申请已提交，当前站点开启了注册审批。请等待管理员在「用户管理」中审批通过后再登录。';
  } else {
    pendingTip.value = `注册申请已提交（当前状态：${status || '待处理'}），请等待管理员处理后再登录。`;
  }
  message.success('申请已提交');
}

async function handleAccountSubmit() {
  const username = accountForm.username.trim();
  if (!username) {
    message.warning('请输入用户名');
    return;
  }
  if (accountForm.password.length < 6) {
    message.warning('密码至少 6 位');
    return;
  }
  if (accountForm.password !== accountForm.confirm) {
    message.warning('两次输入的密码不一致');
    return;
  }
  loading.value = true;
  try {
    const invite = accountForm.invite_code.trim();
    const res = await authStore.authRegister({
      invite_code: invite || undefined,
      password: accountForm.password,
      username,
    });
    if (!(res as any)?.token) showPending(res);
  } catch (e: any) {
    message.error(apiErrorMessage(e, '注册失败'));
  } finally {
    loading.value = false;
  }
}

async function handleIMSubmit() {
  const platform = imForm.platform.trim();
  const imUserID = imForm.im_user_id.trim();
  if (!platform || !imUserID) {
    message.warning('请填写 IM 平台与 IM 用户 ID');
    return;
  }
  if (imForm.password && imForm.password.length < 6) {
    message.warning('密码至少 6 位（可留空）');
    return;
  }
  loading.value = true;
  try {
    const res = await authStore.authRegister({
      im_auto: true,
      im_user_id: imUserID,
      nickname: imForm.nickname.trim() || undefined,
      password: imForm.password || undefined,
      platform,
      username: imForm.username.trim() || undefined,
    });
    if (!(res as any)?.token) showPending(res);
  } catch (e: any) {
    message.error(apiErrorMessage(e, 'IM 自动注册失败'));
  } finally {
    loading.value = false;
  }
}

async function handleBotSubmit() {
  const code = botForm.code.trim().toUpperCase();
  if (!code) {
    message.warning('请输入注册码');
    return;
  }
  if (botForm.password.length < 6) {
    message.warning('密码至少 6 位');
    return;
  }
  if (botForm.password !== botForm.confirm) {
    message.warning('两次输入的密码不一致');
    return;
  }
  loading.value = true;
  try {
    const res = await authStore.authRegister({
      code,
      password: botForm.password,
      username: botForm.username.trim() || undefined,
    });
    if (!(res as any)?.token) showPending(res);
  } catch (e: any) {
    message.error(apiErrorMessage(e, '注册失败'));
  } finally {
    loading.value = false;
  }
}

function resetPending() {
  pendingTip.value = '';
  accountForm.password = '';
  accountForm.confirm = '';
  botForm.password = '';
  botForm.confirm = '';
  imForm.password = '';
}

function goLogin() {
  router.push('/auth/login');
}
</script>

<template>
  <div class="w-full">
    <div class="mb-4">
      <h2 class="text-2xl font-semibold">创建账号 🚀</h2>
      <p class="text-muted-foreground mt-1 text-sm">
        支持邀请码 / 开放注册、IM 自动注册（可能需要管理员审批）以及机器人注册码。
      </p>
    </div>

    <template v-if="pendingTip">
      <Alert
        class="mb-4"
        show-icon
        type="success"
        message="注册申请已提交"
        :description="pendingTip"
      />
      <div class="flex gap-3">
        <Button type="primary" @click="goLogin">返回登录</Button>
        <Button @click="resetPending">再注册一个账号</Button>
      </div>
    </template>

    <template v-else>
      <Tabs v-model:active-key="activeTab">
        <TabPane key="account" tab="账号注册">
          <Alert
            class="mb-3"
            type="info"
            show-icon
            message="开放注册可直接提交；邀请码注册必须填写有效的邀请码；若站点关闭了自助注册则会提示未开放。"
          />
          <Form layout="vertical">
            <FormItem label="用户名" required>
              <Input
                v-model:value="accountForm.username"
                autocomplete="username"
                placeholder="唯一用户名（登录名）"
              />
            </FormItem>
            <FormItem label="密码" required>
              <InputPassword
                v-model:value="accountForm.password"
                autocomplete="new-password"
                placeholder="至少 6 位"
              />
            </FormItem>
            <FormItem label="确认密码" required>
              <InputPassword
                v-model:value="accountForm.confirm"
                autocomplete="new-password"
                placeholder="再次输入密码"
              />
            </FormItem>
            <FormItem label="邀请码（邀请码注册时必填）">
              <Input
                v-model:value="accountForm.invite_code"
                placeholder="由管理员在「注册与邀请」中生成"
              />
            </FormItem>
            <Button
              :loading="loading"
              block
              type="primary"
              @click="handleAccountSubmit"
            >
              注册账号
            </Button>
          </Form>
        </TabPane>

        <TabPane key="im" tab="IM 自动注册">
          <Alert
            class="mb-3"
            type="info"
            show-icon
            message="IM 自动注册（im_auto）需要填写平台与 IM 用户 ID；用户名留空时后端会生成「平台_IM用户ID」。若开启审批，提交后需管理员通过才能登录。"
          />
          <Form layout="vertical">
            <FormItem label="IM 平台" required>
              <Input
                v-model:value="imForm.platform"
                placeholder="如 qq / telegram / wechat / feishu"
              />
            </FormItem>
            <FormItem label="IM 用户 ID" required>
              <Input
                v-model:value="imForm.im_user_id"
                placeholder="平台内的用户唯一标识"
              />
            </FormItem>
            <FormItem label="昵称">
              <Input v-model:value="imForm.nickname" placeholder="可选" />
            </FormItem>
            <FormItem label="用户名（可选）">
              <Input
                v-model:value="imForm.username"
                placeholder="留空则由后端生成"
              />
            </FormItem>
            <FormItem label="密码（可选，后续网页登录用）">
              <InputPassword
                v-model:value="imForm.password"
                autocomplete="new-password"
                placeholder="可留空；如填写至少 6 位"
              />
            </FormItem>
            <Button
              :loading="loading"
              block
              type="primary"
              @click="handleIMSubmit"
            >
              提交 IM 自动注册
            </Button>
          </Form>
        </TabPane>

        <TabPane key="bot" tab="Bot 注册码">
          <Alert
            class="mb-3"
            type="info"
            show-icon
            message="机器人在 IM 中执行 `.auth register` 会下发一次性注册码；使用注册码注册会自动绑定对应 IM 身份。"
          />
          <Form layout="vertical">
            <FormItem label="注册码" required>
              <Input
                v-model:value="botForm.code"
                placeholder="6 位一次性注册码"
              />
            </FormItem>
            <FormItem label="用户名（可选）">
              <Input
                v-model:value="botForm.username"
                placeholder="留空默认使用 IM 身份生成"
              />
            </FormItem>
            <FormItem label="密码" required>
              <InputPassword
                v-model:value="botForm.password"
                autocomplete="new-password"
                placeholder="至少 6 位"
              />
            </FormItem>
            <FormItem label="确认密码" required>
              <InputPassword
                v-model:value="botForm.confirm"
                autocomplete="new-password"
                placeholder="再次输入密码"
              />
            </FormItem>
            <Button
              :loading="loading"
              block
              type="primary"
              @click="handleBotSubmit"
            >
              使用注册码注册
            </Button>
          </Form>
        </TabPane>
      </Tabs>

      <div class="mt-4 text-center text-sm">
        已有账号？
        <a class="vben-link text-sm font-normal" @click="goLogin">去登录</a>
      </div>
    </template>
  </div>
</template>