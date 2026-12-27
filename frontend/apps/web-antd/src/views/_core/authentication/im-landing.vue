<script lang="ts" setup>
import type { AuthApi } from '#/api';
import type { LocationQueryValue } from 'vue-router';

import { computed, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import { useAccessStore } from '@vben/stores';

import {
  Alert,
  Button,
  Descriptions,
  DescriptionsItem,
  Result,
  Space,
  Spin,
  Tag,
} from 'ant-design-vue';

import { apiErrorMessage, imTokenRedeemApi } from '#/api';
import { useAuthStore } from '#/store';
import { prettyJson } from '#/views/control/shared';

defineOptions({ name: 'IMGate' });

const route = useRoute();
const router = useRouter();
const authStore = useAuthStore();
const accessStore = useAccessStore();

type Stage = 'error' | 'loading' | 'need-login' | 'result';

const stage = ref<Stage>('loading');
const errorMsg = ref('');
const result = ref<AuthApi.ImRedeemResult | null>(null);

function firstQuery(v: LocationQueryValue | LocationQueryValue[] | undefined) {
  if (Array.isArray(v)) return v[0] ?? '';
  return v ?? '';
}

/** Supports both /#/auth/im?token=... and path-style /auth/im?token=... */
const token = computed(() => {
  const q = firstQuery(route.query.token);
  if (q) return String(q);
  if (typeof window !== 'undefined') {
    return new URLSearchParams(window.location.search).get('token') ?? '';
  }
  return '';
});

const purpose = computed(
  () => result.value?.purpose || (result.value?.token ? 'im_login' : 'im_login'),
);
const scopeAgentId = computed(() => {
  const r: any = result.value;
  return (
    r?.scope?.agent_id ??
    r?.agent_id ??
    r?.member?.agent_id ??
    r?.guidance?.agent_id
  );
});
const scopePlatform = computed(() => {
  const r: any = result.value;
  return r?.scope?.platform ?? r?.platform ?? r?.guidance?.platform ?? '';
});
const scopeGroupID = computed(() => {
  const r: any = result.value;
  return r?.scope?.group_id ?? r?.group_id ?? r?.guidance?.group_id ?? '';
});

const resultTitle = computed(() => {
  switch (purpose.value) {
    case 'agent_invite': {
      return '已接受 Agent 邀请';
    }
    case 'group_admin': {
      return '群管理员身份校验通过';
    }
    case 'link_identity': {
      return 'IM 身份绑定成功';
    }
    case 'reveal_secret': {
      return '揭示令牌已兑换';
    }
    default: {
      return '令牌已兑换';
    }
  }
});

const resultSubTitle = computed(() => {
  switch (purpose.value) {
    case 'agent_invite': {
      const role = result.value?.member?.role;
      return `你已加入对应 Agent${role ? `（角色：${role}）` : ''}。`;
    }
    case 'group_admin': {
      return `你已验证为群 ${result.value?.scope?.platform ?? ''}:${result.value?.scope?.group_id ?? ''} 的管理员，可前往该 Agent 的「群配置」编辑群级设置。`;
    }
    case 'link_identity': {
      return '该 IM 身份已绑定到当前账号，之后可通过 IM 一键登录进入 WebUI。';
    }
    case 'reveal_secret': {
      return '令牌已兑换。请前往对应 Agent 页面，通过敏感项旁的“揭示”按钮并输入当前账号密码完成查看（该操作会被审计）。';
    }
    default: {
      const msg = result.value?.guidance?.message;
      return typeof msg === 'string' ? msg : '';
    }
  }
});

async function redeem() {
  const raw = token.value;
  if (!raw) {
    stage.value = 'error';
    errorMsg.value = '链接缺少一次性令牌（token）参数，请重新从 IM 中获取登录/绑定链接。';
    return;
  }
  stage.value = 'loading';
  try {
    const res: any = await imTokenRedeemApi(raw);
    const p = res?.purpose || (res?.token ? 'im_login' : '');

    // im_login: result is a session view -> store token and continue to the app
    if (p === 'im_login') {
      if (!res?.token) {
        stage.value = 'error';
        errorMsg.value = '令牌兑换成功，但后端未返回会话令牌。';
        return;
      }
      await authStore.applySessionToken(res.token, res.perms ?? []);
      const guidanceRedirect = res.guidance?.redirect;
      const redirect =
        typeof guidanceRedirect === 'string' &&
        guidanceRedirect.startsWith('/') &&
        !guidanceRedirect.startsWith('//')
          ? guidanceRedirect
          : '/';
      await router.replace(redirect);
      return;
    }

    // group_admin: the backend may also return a web session (when the token
    // is bound to an active account). Sign in with it, remember the proof
    // payload so the group editor can submit platform_role + im_user_id, then
    // show the result page with a jump into the Agent's group config tab.
    if (p === 'group_admin') {
      if (res?.token) {
        await authStore.applySessionToken(res.token, res.perms ?? []);
      }
      const payload = res.payload ?? {};
      const scope = res.scope ?? {};
      try {
        sessionStorage.setItem(
          'wz_group_admin_proof',
          JSON.stringify({
            agent_id: scope.agent_id ?? res.agent_id,
            group_id: scope.group_id ?? res.group_id,
            im_user_id:
              payload.im_user_id ??
              payload.imUserId ??
              payload.imUserID ??
              res.guidance?.im_user_id ??
              '',
            platform: scope.platform ?? res.platform,
            platform_role:
              payload.platform_role ??
              payload.platformRole ??
              payload.role ??
              res.guidance?.platform_role ??
              '',
          }),
        );
      } catch {
        // sessionStorage unavailable: the user can still type the proof manually
      }
    }

    result.value = res;
    stage.value = 'result';
  } catch (e: any) {
    const status: number | undefined = e?.response?.status;
    if (status === 401) {
      // link_identity / agent_invite need a signed-in account. Drop a stale
      // local token (if any) so the login page is shown, then come back here.
      if (accessStore.accessToken) {
        accessStore.setAccessToken(null);
      }
      stage.value = 'need-login';
      return;
    }
    stage.value = 'error';
    errorMsg.value = apiErrorMessage(e, '令牌兑换失败');
  }
}

watch(token, redeem, { immediate: true });

function goLogin() {
  const raw = token.value;
  const target = raw ? `/auth/im?token=${encodeURIComponent(raw)}` : '/';
  router.push({
    path: '/auth/login',
    query: { redirect: encodeURIComponent(target) },
  });
}

function goHome() {
  router.replace('/');
}

function openAgent(tab = 'basic') {
  const id = scopeAgentId.value;
  if (!id) {
    router.push('/control/agents');
    return;
  }
  router.push({ path: `/control/agents/${id}`, query: { tab } });
}

function openGroupConfig() {
  const id = scopeAgentId.value;
  if (!id) {
    router.push('/control/agents');
    return;
  }
  router.push({
    path: `/control/agents/${id}`,
    query: {
      group_id: scopeGroupID.value,
      platform: scopePlatform.value,
      tab: 'groups',
    },
  });
}
</script>

<template>
  <div class="w-full">
    <div v-if="stage === 'loading'" class="flex flex-col items-center py-12">
      <Spin size="large" />
      <p class="mt-4 text-sm text-gray-500">正在兑换一次性令牌…</p>
    </div>

    <Result
      v-else-if="stage === 'need-login'"
      status="warning"
      title="需要登录后继续"
      sub-title="该令牌需要登录已有账号后才能绑定 IM 身份或接受 Agent 邀请。请先登录，登录成功后会自动回到本页继续。"
    >
      <template #extra>
        <Button type="primary" @click="goLogin">前往登录并继续</Button>
      </template>
    </Result>

    <Result
      v-else-if="stage === 'error'"
      status="error"
      title="令牌兑换失败"
      :sub-title="errorMsg"
    >
      <template #extra>
        <Space>
          <Button type="primary" @click="redeem">重试</Button>
          <Button @click="router.push('/auth/login')">返回登录</Button>
        </Space>
      </template>
    </Result>

    <template v-else-if="stage === 'result' && result">
      <Result
        :status="purpose === 'reveal_secret' ? 'info' : 'success'"
        :title="resultTitle"
        :sub-title="resultSubTitle"
      >
        <template #extra>
          <Space wrap>
            <template v-if="purpose === 'link_identity'">
              <Button type="primary" @click="router.push('/profile')">
                前往个人中心
              </Button>
              <Button @click="goHome">返回首页</Button>
            </template>
            <template v-else-if="purpose === 'agent_invite'">
              <Button type="primary" @click="openAgent('members')">
                打开 Agent
              </Button>
              <Button @click="goHome">返回首页</Button>
            </template>
            <template v-else-if="purpose === 'group_admin'">
              <Button type="primary" @click="openGroupConfig">
                打开群配置
              </Button>
              <Button @click="goHome">返回首页</Button>
            </template>
            <template v-else-if="purpose === 'reveal_secret'">
              <Button v-if="scopeAgentId" type="primary" @click="openAgent('basic')">
                前往 Agent 页面
              </Button>
              <Button @click="goHome">返回首页</Button>
            </template>
            <template v-else>
              <Button type="primary" @click="goHome">返回首页</Button>
            </template>
          </Space>
        </template>
      </Result>

      <Alert
        v-if="purpose === 'reveal_secret'"
        class="mt-2"
        type="info"
        show-icon
        message="如何查看敏感信息"
        description="本次一次性令牌不能在页面中直接换取明文。请打开对应 Agent 的详情页，在敏感配置、群级模型 API Key 或 SSH 沙盒凭据旁点击“揭示”，输入当前账号密码完成二次确认；结果会临时展示并记录审计日志。"
      />

      <Descriptions
        v-if="purpose === 'link_identity' && result.identity"
        class="mt-4"
        bordered
        :column="1"
        size="small"
      >
        <DescriptionsItem label="平台">
          {{ result.identity.platform }}
        </DescriptionsItem>
        <DescriptionsItem label="IM 用户 ID">
          {{ result.identity.im_user_id }}
        </DescriptionsItem>
        <DescriptionsItem label="昵称">
          {{ result.identity.nickname || '-' }}
        </DescriptionsItem>
        <DescriptionsItem label="状态">
          <Tag color="green">已绑定</Tag>
        </DescriptionsItem>
      </Descriptions>

      <Descriptions
        v-if="purpose === 'agent_invite' && result.member"
        class="mt-4"
        bordered
        :column="1"
        size="small"
      >
        <DescriptionsItem label="Agent ID">
          {{ scopeAgentId ?? '-' }}
        </DescriptionsItem>
        <DescriptionsItem label="成员角色">
          <Tag color="blue">{{ result.member.role || '-' }}</Tag>
        </DescriptionsItem>
      </Descriptions>

      <Descriptions
        v-if="purpose === 'group_admin' || purpose === 'reveal_secret'"
        class="mt-4"
        bordered
        :column="1"
        size="small"
      >
        <DescriptionsItem label="Agent ID">
          {{ scopeAgentId ?? '-' }}
        </DescriptionsItem>
        <DescriptionsItem label="平台">
          {{ scopePlatform || '-' }}
        </DescriptionsItem>
        <DescriptionsItem label="群 ID">
          {{ scopeGroupID || '-' }}
        </DescriptionsItem>
      </Descriptions>

      <pre
        v-if="
          (purpose === 'group_admin' || purpose === 'reveal_secret') &&
          (result.scope || result.payload)
        "
        class="mt-4 max-h-72 overflow-auto rounded bg-gray-50 p-3 text-xs dark:bg-gray-900"
        >{{ prettyJson({ scope: result.scope, payload: result.payload }) }}</pre
      >

      <template v-if="purpose !== 'link_identity' && purpose !== 'agent_invite' && purpose !== 'group_admin' && purpose !== 'reveal_secret'">
        <pre
          class="mt-4 max-h-72 overflow-auto rounded bg-gray-50 p-3 text-xs dark:bg-gray-900"
          >{{ prettyJson(result) }}</pre
        >
      </template>
    </template>
  </div>
</template>
