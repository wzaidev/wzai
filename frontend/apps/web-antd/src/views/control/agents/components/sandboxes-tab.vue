<script setup lang="ts">
import type { SandboxInput, SandboxView } from '#/api';

import { onMounted, reactive, ref, watch } from 'vue';

import {
  Alert,
  Button,
  Form,
  FormItem,
  Input,
  InputNumber,
  InputPassword,
  message,
  Modal,
  Popconfirm,
  Select,
  Switch,
  Table,
  Tag,
  Textarea,
} from 'ant-design-vue';

import {
  apiErrorMessage,
  createAgentSandboxApi,
  deleteAgentSandboxApi,
  getAgentSandboxApi,
  getAgentSandboxesApi,
  revealAgentSandboxApi,
  updateAgentSandboxApi,
} from '#/api';
import SensitiveRevealButton from '#/components/SensitiveRevealButton.vue';

import { formatTime } from '../../shared';

defineOptions({ name: 'AgentSandboxesTab' });

const props = defineProps<{
  agentId: number;
  canAdmin: boolean;
}>();

const AUTH_TYPE_OPTIONS = [
  { label: '密钥认证（key）', value: 'key' },
  { label: '密码认证（password）', value: 'password' },
  { label: '无认证（none）', value: 'none' },
];

const rows = ref<SandboxView[]>([]);
const loading = ref(false);

const modal = reactive({
  open: false,
  saving: false,
  mode: 'create' as 'create' | 'edit',
  id: 0,
  name: '',
  host: '',
  port: 22 as number | undefined,
  user: '',
  auth_type: 'key',
  private_key: '',
  password: '',
  has_private_key: false,
  has_password: false,
  working_dir: '',
  allow_network: false,
  allowed_tools: [] as string[],
  enabled: true,
});

async function load() {
  loading.value = true;
  try {
    rows.value = (await getAgentSandboxesApi(props.agentId)) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载 SSH 沙盒目标失败'));
  } finally {
    loading.value = false;
  }
}

onMounted(load);
watch(() => props.agentId, load);

function openCreate() {
  Object.assign(modal, {
    open: true,
    saving: false,
    mode: 'create',
    id: 0,
    name: '',
    host: '',
    port: 22,
    user: '',
    auth_type: 'key',
    private_key: '',
    password: '',
    has_private_key: false,
    has_password: false,
    working_dir: '',
    allow_network: false,
    allowed_tools: [],
    enabled: true,
  });
}

async function openEdit(record: SandboxView) {
  let detail = record;
  try {
    detail = await getAgentSandboxApi(props.agentId, record.id);
  } catch {
    // fall back to the list row (already masked)
  }
  Object.assign(modal, {
    open: true,
    saving: false,
    mode: 'edit',
    id: detail.id,
    name: detail.name ?? '',
    host: detail.host ?? '',
    port: detail.port || 22,
    user: detail.user ?? '',
    auth_type: detail.auth_type || 'key',
    private_key: '',
    password: '',
    has_private_key: Boolean(detail.has_private_key),
    has_password: Boolean(detail.has_password),
    working_dir: detail.working_dir ?? '',
    allow_network: Boolean(detail.allow_network),
    allowed_tools: Array.isArray(detail.allowed_tools)
      ? [...detail.allowed_tools]
      : [],
    enabled: Boolean(detail.enabled),
  });
}

async function submit() {
  const name = modal.name.trim();
  const host = modal.host.trim();
  if (!name || !host) {
    message.warning('请填写名称与主机地址');
    return;
  }
  const port = Number(modal.port || 22);
  if (!Number.isFinite(port) || port < 1 || port > 65535) {
    message.warning('端口必须在 1~65535 之间');
    return;
  }
  const base: Record<string, any> = {
    allow_network: modal.allow_network,
    allowed_tools: modal.allowed_tools,
    auth_type: modal.auth_type,
    enabled: modal.enabled,
    host,
    name,
    port,
    user: modal.user.trim(),
    working_dir: modal.working_dir.trim(),
  };

  modal.saving = true;
  try {
    if (modal.mode === 'create') {
      await createAgentSandboxApi(props.agentId, {
        ...base,
        password: modal.password,
        private_key: modal.private_key,
      } as SandboxInput);
      message.success('SSH 沙盒目标已创建');
    } else {
      // 凭据字段留空表示不覆盖已保存的加密值
      if (modal.private_key.trim()) base.private_key = modal.private_key;
      if (modal.password) base.password = modal.password;
      await updateAgentSandboxApi(props.agentId, modal.id, base as SandboxInput);
      message.success('SSH 沙盒目标已更新');
    }
    modal.open = false;
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '保存 SSH 沙盒目标失败'));
  } finally {
    modal.saving = false;
  }
}

async function remove(record: SandboxView) {
  try {
    await deleteAgentSandboxApi(props.agentId, record.id);
    message.success('SSH 沙盒目标已删除');
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '删除 SSH 沙盒目标失败'));
  }
}
</script>

<template>
  <div>
    <Alert
      v-if="!canAdmin"
      class="mb-3"
      type="info"
      show-icon
      message="Viewer 只读：SSH 沙盒目标由 Agent Admin / Owner / root 管理；私钥与密码在后端加密存储并掩码返回，Viewer 不可揭示。"
    />
    <div class="mb-3 flex gap-2">
      <Button v-if="canAdmin" size="small" type="primary" @click="openCreate">
        新增 SSH 沙盒
      </Button>
      <Button size="small" @click="load">刷新</Button>
    </div>

    <Table
      :data-source="rows"
      :loading="loading"
      :pagination="false"
      :row-key="(record: SandboxView) => record.id"
      size="small"
    >
      <Table.Column title="ID" data-index="id" width="60" />
      <Table.Column title="名称" data-index="name" />
      <Table.Column title="主机" width="180">
        <template #default="{ record }">
          <code class="text-xs">{{ record.host }}:{{ record.port }}</code>
        </template>
      </Table.Column>
      <Table.Column title="用户" data-index="user" width="110" />
      <Table.Column title="认证方式" width="100">
        <template #default="{ record }">
          <Tag>{{ record.auth_type }}</Tag>
        </template>
      </Table.Column>
      <Table.Column title="凭据" width="170">
        <template #default="{ record }">
          <Tag v-if="record.has_private_key" color="orange">私钥已设置</Tag>
          <Tag v-if="record.has_password" color="orange">密码已设置</Tag>
          <span
            v-if="!record.has_private_key && !record.has_password"
            class="text-xs text-gray-400"
          >
            无
          </span>
        </template>
      </Table.Column>
      <Table.Column title="工作目录">
        <template #default="{ record }">
          <code class="text-xs">{{ record.working_dir || '-' }}</code>
        </template>
      </Table.Column>
      <Table.Column title="网络 / 工具">
        <template #default="{ record }">
          <Tag :color="record.allow_network ? 'red' : 'green'">
            {{ record.allow_network ? '允许网络' : '禁止网络' }}
          </Tag>
          <Tag
            v-for="tool in record.allowed_tools ?? []"
            :key="tool"
            color="blue"
          >
            {{ tool }}
          </Tag>
        </template>
      </Table.Column>
      <Table.Column title="启用" width="80">
        <template #default="{ record }">
          <Tag :color="record.enabled ? 'green' : 'default'">
            {{ record.enabled ? '启用' : '停用' }}
          </Tag>
        </template>
      </Table.Column>
      <Table.Column title="更新时间" width="165">
        <template #default="{ record }">
          {{ formatTime(record.updated_at) }}
        </template>
      </Table.Column>
      <Table.Column v-if="canAdmin" title="操作" width="260">
        <template #default="{ record }">
          <div class="flex flex-wrap items-center gap-1">
            <Button size="small" @click="openEdit(record)">编辑</Button>
            <SensitiveRevealButton
              :action="
                (pw) => revealAgentSandboxApi(props.agentId, record.id, pw)
              "
              button-text="揭示凭据"
              description="揭示 SSH 沙盒私钥/密码需要输入当前账号密码；本次操作会写入审计日志，明文仅临时展示。"
              :title="`揭示 SSH 沙盒凭据：${record.name}`"
            />
            <Popconfirm
              title="确定删除该 SSH 沙盒目标？"
              @confirm="remove(record)"
            >
              <Button danger size="small">删除</Button>
            </Popconfirm>
          </div>
        </template>
      </Table.Column>
    </Table>

    <Modal
      v-model:open="modal.open"
      :confirm-loading="modal.saving"
      :title="modal.mode === 'create' ? '新增 SSH 沙盒目标' : `编辑 SSH 沙盒目标 #${modal.id}`"
      ok-text="保存"
      width="700px"
      @ok="submit"
    >
      <Form layout="vertical">
        <div class="grid grid-cols-2 gap-3">
          <FormItem label="名称" required>
            <Input v-model:value="modal.name" placeholder="如：prod-sandbox" />
          </FormItem>
          <FormItem label="主机（host）" required>
            <Input v-model:value="modal.host" placeholder="IP 或域名" />
          </FormItem>
          <FormItem label="端口">
            <InputNumber
              v-model:value="modal.port"
              :max="65535"
              :min="1"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="SSH 用户">
            <Input v-model:value="modal.user" placeholder="如 root / ubuntu" />
          </FormItem>
          <FormItem label="认证方式">
            <Select
              v-model:value="modal.auth_type"
              :options="AUTH_TYPE_OPTIONS"
            />
          </FormItem>
          <FormItem label="工作目录">
            <Input v-model:value="modal.working_dir" placeholder="可选，如 /home/ubuntu/work" />
          </FormItem>
        </div>

        <Alert
          class="mb-3"
          type="warning"
          show-icon
          :message="
            modal.mode === 'edit'
              ? '凭据已加密保存并以 ******** 掩码返回。编辑时私钥/密码留空表示保持原值不变；只有输入新值才会覆盖。'
              : '私钥与密码会加密保存，之后只以掩码返回；查看明文需要通过「揭示凭据」并输入当前账号密码（会记录审计日志）。'
          "
        />

        <FormItem label="SSH 私钥（PEM，可选）">
          <Textarea
            v-model:value="modal.private_key"
            :auto-size="{ maxRows: 8, minRows: 3 }"
            class="font-mono"
            :placeholder="
              modal.has_private_key
                ? '已设置（********），留空保持不变；粘贴新私钥则覆盖'
                : '-----BEGIN OPENSSH PRIVATE KEY-----'
            "
          />
        </FormItem>
        <FormItem label="SSH 密码（可选）">
          <InputPassword
            v-model:value="modal.password"
            autocomplete="new-password"
            :placeholder="
              modal.has_password
                ? '已设置（********），留空保持不变；输入新密码则覆盖'
                : '未设置密码'
            "
          />
        </FormItem>

        <div class="mb-3 grid grid-cols-2 gap-3">
          <FormItem label="允许沙盒访问网络">
            <Switch
              v-model:checked="modal.allow_network"
              checked-children="允许"
              un-checked-children="禁止"
            />
          </FormItem>
          <FormItem label="启用该沙盒目标">
            <Switch
              v-model:checked="modal.enabled"
              checked-children="启用"
              un-checked-children="停用"
            />
          </FormItem>
        </div>
        <FormItem label="允许的工具（allowed_tools，可选）">
          <Select
            v-model:value="modal.allowed_tools"
            mode="tags"
            placeholder="输入工具名后回车，可留空"
            style="width: 100%"
          />
        </FormItem>
      </Form>
    </Modal>
  </div>
</template>
