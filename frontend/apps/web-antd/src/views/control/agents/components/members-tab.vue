<script setup lang="ts">
import type { MemberView } from '#/api';

import { computed, onMounted, reactive, ref, watch } from 'vue';

import {
  Alert,
  Button,
  Form,
  FormItem,
  Input,
  InputNumber,
  message,
  Modal,
  Popconfirm,
  Select,
  Space,
  Table,
  Tag,
} from 'ant-design-vue';

import {
  addAgentMemberApi,
  apiErrorMessage,
  createAgentInviteApi,
  getAgentMembersApi,
  removeAgentMemberApi,
  transferAgentApi,
  updateAgentMemberApi,
} from '#/api';

import {
  copyText,
  formatTime,
  MEMBER_ROLE_OPTIONS,
  roleColor,
  roleLabel,
  tokenLandingLink,
} from '../../shared';

defineOptions({ name: 'AgentMembersTab' });

const props = defineProps<{
  agentId: number;
  isRoot: boolean;
  ownerUserId: number;
  role: string;
}>();

const emit = defineEmits<{ changed: [] }>();

const canOwner = computed(
  () => props.isRoot || props.role === 'owner',
);

const members = ref<MemberView[]>([]);
const loading = ref(false);

const addModal = reactive({
  open: false,
  saving: false,
  ref: '',
  role: 'viewer',
});

const transferModal = reactive({
  open: false,
  saving: false,
  ref: '',
});

const inviteModal = reactive({
  open: false,
  creating: false,
  role: 'viewer',
  ttl: 3600 as number | undefined,
});

const inviteResult = reactive({
  open: false,
  token: '',
  link: '',
  role: '',
  expires_at: '',
});

async function load() {
  loading.value = true;
  try {
    members.value = (await getAgentMembersApi(props.agentId)) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载成员失败'));
  } finally {
    loading.value = false;
  }
}

onMounted(load);
watch(() => props.agentId, load);

function isOwnerRow(record: MemberView) {
  return record.role === 'owner' || record.user_id === props.ownerUserId;
}

function openAdd() {
  Object.assign(addModal, {
    open: true,
    saving: false,
    ref: '',
    role: 'viewer',
  });
}

async function submitAdd() {
  const refValue = addModal.ref.trim();
  if (!refValue) {
    message.warning('请输入用户 ID 或用户名');
    return;
  }
  addModal.saving = true;
  try {
    const payload: any = { role: addModal.role };
    if (/^\d+$/.test(refValue)) {
      payload.user_id = refValue;
    } else {
      payload.username = refValue;
    }
    await addAgentMemberApi(props.agentId, payload);
    message.success('成员已添加');
    addModal.open = false;
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '添加成员失败'));
  } finally {
    addModal.saving = false;
  }
}

async function changeRole(record: MemberView, value: any) {
  try {
    await updateAgentMemberApi(props.agentId, record.user_id, String(value));
    message.success('成员角色已更新');
  } catch (e: any) {
    message.error(apiErrorMessage(e, '更新成员角色失败'));
  }
  await load();
}

async function removeMember(record: MemberView) {
  try {
    await removeAgentMemberApi(props.agentId, record.user_id);
    message.success('成员已移除');
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '移除成员失败'));
  }
}

function openTransfer() {
  Object.assign(transferModal, { open: true, saving: false, ref: '' });
}

async function submitTransfer() {
  const refValue = transferModal.ref.trim();
  if (!refValue) {
    message.warning('请输入新 Owner 的用户 ID 或用户名');
    return;
  }
  transferModal.saving = true;
  try {
    await transferAgentApi(props.agentId, refValue);
    message.success('所有权已转移，原 Owner 将变为 Admin');
    transferModal.open = false;
    emit('changed');
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '转移所有权失败'));
  } finally {
    transferModal.saving = false;
  }
}

function openInvite() {
  Object.assign(inviteModal, {
    open: true,
    creating: false,
    role: 'viewer',
    ttl: 3600,
  });
}

async function submitInvite() {
  inviteModal.creating = true;
  try {
    const res = await createAgentInviteApi(props.agentId, {
      role: inviteModal.role,
      ttl_seconds:
        inviteModal.ttl && inviteModal.ttl > 0
          ? Number(inviteModal.ttl)
          : undefined,
    });
    inviteModal.open = false;
    Object.assign(inviteResult, {
      open: true,
      token: res?.token ?? '',
      link: res?.token ? tokenLandingLink(res.token) : '',
      role: res?.role ?? inviteModal.role,
      expires_at: res?.expires_at ?? '',
    });
  } catch (e: any) {
    message.error(apiErrorMessage(e, '创建邀请失败'));
  } finally {
    inviteModal.creating = false;
  }
}

async function copy(text: string, label: string) {
  const ok = await copyText(text);
  if (ok) message.success(`${label}已复制`);
  else message.warning('复制失败，请手动选择复制');
}
</script>

<template>
  <div>
    <Alert
      v-if="!canOwner"
      class="mb-3"
      type="info"
      show-icon
      message="只有 Owner 或 root 可以添加/调整成员、转移所有权与创建邀请；你当前对该 Agent 的成员管理为只读。"
    />

    <div class="mb-3 flex flex-wrap items-center gap-2">
      <template v-if="canOwner">
        <Button size="small" type="primary" @click="openAdd">添加成员</Button>
        <Button size="small" @click="openInvite">创建邀请</Button>
        <Button size="small" @click="openTransfer">转移 Owner</Button>
      </template>
      <Button size="small" @click="load">刷新</Button>
    </div>

    <Table
      :data-source="members"
      :loading="loading"
      :pagination="false"
      :row-key="(record: MemberView) => record.user_id"
      size="small"
    >
      <Table.Column title="用户 ID" data-index="user_id" width="90" />
      <Table.Column title="用户名" data-index="username" />
      <Table.Column title="显示名">
        <template #default="{ record }">
          {{ record.display_name || '-' }}
        </template>
      </Table.Column>
      <Table.Column title="角色" width="180">
        <template #default="{ record }">
          <Select
            v-if="canOwner && !isOwnerRow(record)"
            :options="MEMBER_ROLE_OPTIONS"
            :value="record.role"
            size="small"
            style="width: 130px"
            @change="(v: any) => changeRole(record, v)"
          />
          <Tag v-else :color="roleColor(record.role)">
            {{ roleLabel(record.role) }}
          </Tag>
        </template>
      </Table.Column>
      <Table.Column title="加入时间" width="180">
        <template #default="{ record }">
          {{ formatTime(record.created_at) }}
        </template>
      </Table.Column>
      <Table.Column v-if="canOwner" title="操作" width="100">
        <template #default="{ record }">
          <Popconfirm
            v-if="!isOwnerRow(record)"
            title="确定将该成员移出 Agent？"
            @confirm="removeMember(record)"
          >
            <Button danger size="small">移除</Button>
          </Popconfirm>
          <span v-else class="text-xs text-gray-400">Owner</span>
        </template>
      </Table.Column>
    </Table>

    <!-- 添加成员 -->
    <Modal
      v-model:open="addModal.open"
      :confirm-loading="addModal.saving"
      ok-text="添加"
      title="添加 Agent 成员"
      @ok="submitAdd"
    >
      <Form layout="vertical">
        <FormItem label="用户 ID 或用户名" required>
          <Input
            v-model:value="addModal.ref"
            placeholder="已有账号的用户 ID（数字）或用户名"
          />
        </FormItem>
        <FormItem label="成员角色" required>
          <Select
            v-model:value="addModal.role"
            :options="MEMBER_ROLE_OPTIONS"
          />
        </FormItem>
      </Form>
    </Modal>

    <!-- 转移所有权 -->
    <Modal
      v-model:open="transferModal.open"
      :confirm-loading="transferModal.saving"
      ok-text="确认转移"
      title="转移 Agent 所有权"
      @ok="submitTransfer"
    >
      <Alert
        class="mb-3"
        type="warning"
        show-icon
        message="转移后新 Owner 获得最高权限，原 Owner 会变为 Admin（root 除外）。此操作不可撤销，请谨慎确认。"
      />
      <Form layout="vertical">
        <FormItem label="新 Owner 的用户 ID 或用户名" required>
          <Input
            v-model:value="transferModal.ref"
            placeholder="输入对方的用户 ID 或用户名"
          />
        </FormItem>
      </Form>
    </Modal>

    <!-- 创建邀请 -->
    <Modal
      v-model:open="inviteModal.open"
      :confirm-loading="inviteModal.creating"
      ok-text="生成邀请"
      title="创建 Agent 成员邀请"
      @ok="submitInvite"
    >
      <Form layout="vertical">
        <FormItem label="邀请加入后的角色" required>
          <Select
            v-model:value="inviteModal.role"
            :options="MEMBER_ROLE_OPTIONS"
          />
        </FormItem>
        <FormItem label="有效期（秒）">
          <InputNumber
            v-model:value="inviteModal.ttl"
            :max="86400"
            :min="30"
            style="width: 100%"
          />
        </FormItem>
        <p class="text-xs text-gray-500">
          一次性令牌默认 5 分钟有效，最长 24 小时（86400 秒）。
        </p>
      </Form>
    </Modal>

    <!-- 邀请结果 -->
    <Modal v-model:open="inviteResult.open" :footer="null" title="Agent 邀请已创建" width="620px">
      <Alert
        class="mb-3"
        type="warning"
        show-icon
        message="一次性邀请令牌，仅本次显示。请把链接发给对方：对方登录后打开链接即可自动接受邀请并加入 Agent。"
      />
      <Form layout="vertical">
        <FormItem :label="`邀请角色：${inviteResult.role}`">
          <Input :value="inviteResult.token" readonly />
        </FormItem>
        <FormItem label="邀请链接">
          <Input :value="inviteResult.link" readonly />
        </FormItem>
      </Form>
      <p v-if="inviteResult.expires_at" class="mb-3 text-xs text-gray-500">
        过期时间：{{ formatTime(inviteResult.expires_at) }}
      </p>
      <Space>
        <Button size="small" @click="copy(inviteResult.token, '令牌')">复制令牌</Button>
        <Button size="small" type="primary" @click="copy(inviteResult.link, '邀请链接')">
          复制邀请链接
        </Button>
        <Button size="small" @click="inviteResult.open = false">完成</Button>
      </Space>
    </Modal>
  </div>
</template>
