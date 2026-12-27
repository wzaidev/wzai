<script setup lang="ts">
import type { AgentView } from '#/api';

import { computed, onMounted, reactive, ref } from 'vue';
import { useRouter } from 'vue-router';

import {
  Alert,
  Button,
  Card,
  Form,
  FormItem,
  Input,
  InputPassword,
  message,
  Modal,
  Popconfirm,
  Switch,
  Table,
  Tag,
  Textarea,
} from 'ant-design-vue';

import {
  apiErrorMessage,
  createAgentApi,
  deleteAgentApi,
  getAgentsApi,
  patchAgentApi,
} from '#/api';
import { useAuthStore } from '#/store';

import {
  diffConfig,
  formatTime,
  parseJsonObject,
  prettyJson,
  roleColor,
  roleLabel,
} from '../shared';

defineOptions({ name: 'ControlAgents' });

const router = useRouter();
const authStore = useAuthStore();

const rows = ref<AgentView[]>([]);
const loading = ref(false);
/** Root only: list every user's agents (backend `?all=1`) or just own ones. */
const showAll = ref(true);

const isRoot = computed(() => authStore.isRoot);

const createModal = reactive({
  open: false,
  saving: false,
  name: '',
  description: '',
  configText: '{}',
});

const editModal = reactive({
  open: false,
  saving: false,
  id: 0,
  name: '',
  description: '',
  configText: '{}',
  origConfig: {} as Record<string, any>,
  password: '',
});

async function load() {
  loading.value = true;
  try {
    const params = isRoot.value ? { all: showAll.value ? 1 : 0 } : {};
    rows.value = (await getAgentsApi(params)) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载 Agent 列表失败'));
  } finally {
    loading.value = false;
  }
}

onMounted(load);

function canAdminRow(record: AgentView) {
  return isRoot.value || record.role === 'owner' || record.role === 'admin';
}

function canOwnerRow(record: AgentView) {
  return isRoot.value || record.role === 'owner';
}

function openCreate() {
  Object.assign(createModal, {
    open: true,
    saving: false,
    name: '',
    description: '',
    configText: '{}',
  });
}

async function submitCreate() {
  const name = createModal.name.trim();
  if (!name) {
    message.warning('请输入 Agent 名称');
    return;
  }
  let config: Record<string, any>;
  try {
    config = parseJsonObject(createModal.configText, 'Agent 配置');
  } catch (e: any) {
    message.error(e?.message ?? '配置不是合法的 JSON 对象');
    return;
  }
  createModal.saving = true;
  try {
    const created = await createAgentApi({
      config,
      description: createModal.description.trim(),
      name,
    });
    message.success('Agent 已创建');
    createModal.open = false;
    await authStore.fetchUserInfo().catch(() => {});
    if (created?.id) {
      router.push(`/control/agents/${created.id}`);
    } else {
      await load();
    }
  } catch (e: any) {
    message.error(apiErrorMessage(e, '创建 Agent 失败'));
  } finally {
    createModal.saving = false;
  }
}

function openEdit(record: AgentView) {
  Object.assign(editModal, {
    open: true,
    saving: false,
    id: record.id,
    name: record.name ?? '',
    description: record.description ?? '',
    configText: prettyJson(record.config ?? {}),
    origConfig: JSON.parse(JSON.stringify(record.config ?? {})),
    password: '',
  });
}

async function submitEdit() {
  const name = editModal.name.trim();
  if (!name) {
    message.warning('请输入 Agent 名称');
    return;
  }
  let nextConfig: Record<string, any>;
  try {
    nextConfig = parseJsonObject(editModal.configText, 'Agent 配置');
  } catch (e: any) {
    message.error(e?.message ?? '配置不是合法的 JSON 对象');
    return;
  }
  const patch = diffConfig(editModal.origConfig, nextConfig);
  const payload: Record<string, any> = {
    description: editModal.description,
    name,
  };
  if (Object.keys(patch).length > 0) payload.config = patch;
  if (editModal.password.trim()) payload.password = editModal.password.trim();
  editModal.saving = true;
  try {
    await patchAgentApi(editModal.id, payload);
    message.success('Agent 已更新');
    editModal.open = false;
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '更新 Agent 失败'));
  } finally {
    editModal.saving = false;
  }
}

async function removeAgent(record: AgentView) {
  try {
    await deleteAgentApi(record.id);
    message.success('Agent 已删除');
    await authStore.fetchUserInfo().catch(() => {});
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '删除 Agent 失败'));
  }
}

function openDetail(record: AgentView) {
  router.push(`/control/agents/${record.id}`);
}
</script>

<template>
  <div class="p-4">
    <Card :bordered="false" title="Agent 管理">
      <template #extra>
        <span v-if="isRoot" class="mr-3 text-xs text-gray-500">
          查看全部用户的 Agent
          <Switch
            v-model:checked="showAll"
            class="ml-2"
            size="small"
            @change="load"
          />
        </span>
        <Button class="mr-2" size="small" @click="load">刷新</Button>
        <Button size="small" type="primary" @click="openCreate">
          新建 Agent
        </Button>
      </template>

      <Alert
        class="mb-3"
        type="info"
        show-icon
        message="每个账号都可以创建自己的 Agent 并成为 Owner。角色权限：Viewer 只读（敏感项掩码）；Admin 可管理基本信息、成员、机器人绑定、群配置与 SSH 沙盒；Owner 还可转移所有权与删除 Agent。"
      />

      <Table
        :data-source="rows"
        :loading="loading"
        :pagination="{ pageSize: 20, showSizeChanger: true }"
        :row-key="(record: AgentView) => record.id"
        size="small"
      >
        <Table.Column title="ID" data-index="id" width="70" />
        <Table.Column title="名称" data-index="name" />
        <Table.Column title="描述" data-index="description" ellipsis />
        <Table.Column title="我的角色" width="110">
          <template #default="{ record }">
            <Tag :color="roleColor(record.role)">
              {{ roleLabel(record.role) }}
            </Tag>
          </template>
        </Table.Column>
        <Table.Column title="Owner 用户 ID" data-index="owner_user_id" width="120" />
        <Table.Column title="更新时间" width="180">
          <template #default="{ record }">
            {{ formatTime(record.updated_at) }}
          </template>
        </Table.Column>
        <Table.Column title="操作" :width="260">
          <template #default="{ record }">
            <Button
              class="mr-2"
              size="small"
              type="primary"
              @click="openDetail(record)"
            >
              进入详情
            </Button>
            <Button
              v-if="canAdminRow(record)"
              class="mr-2"
              size="small"
              @click="openEdit(record)"
            >
              编辑
            </Button>
            <Popconfirm
              v-if="canOwnerRow(record)"
              title="确定删除该 Agent？其成员、机器人绑定、群配置与 SSH 沙盒都会一并删除，且无法恢复。"
              @confirm="removeAgent(record)"
            >
              <Button danger size="small">删除</Button>
            </Popconfirm>
          </template>
        </Table.Column>
      </Table>
    </Card>

    <!-- 新建 -->
    <Modal
      v-model:open="createModal.open"
      :confirm-loading="createModal.saving"
      ok-text="创建"
      title="新建 Agent"
      @ok="submitCreate"
    >
      <Form layout="vertical">
        <FormItem label="名称" required>
          <Input v-model:value="createModal.name" placeholder="如：客服助手" />
        </FormItem>
        <FormItem label="描述">
          <Input
            v-model:value="createModal.description"
            placeholder="可选：这个 Agent 负责什么"
          />
        </FormItem>
        <FormItem label="配置（JSON 对象，可选）">
          <Textarea
            v-model:value="createModal.configText"
            :auto-size="{ maxRows: 10, minRows: 4 }"
            class="font-mono"
            placeholder='例如 {"model":"gpt-4o","personality":"友好"}'
          />
        </FormItem>
      </Form>
    </Modal>

    <!-- 编辑 -->
    <Modal
      v-model:open="editModal.open"
      :confirm-loading="editModal.saving"
      ok-text="保存"
      title="编辑 Agent"
      width="640px"
      @ok="submitEdit"
    >
      <Form layout="vertical">
        <FormItem label="名称" required>
          <Input v-model:value="editModal.name" />
        </FormItem>
        <FormItem label="描述">
          <Input v-model:value="editModal.description" />
        </FormItem>
        <FormItem label="配置（JSON 对象，顶层字段按变更合并）">
          <Textarea
            v-model:value="editModal.configText"
            :auto-size="{ maxRows: 16, minRows: 8 }"
            class="font-mono"
          />
        </FormItem>
        <Alert
          class="mb-3"
          type="warning"
          show-icon
          message="敏感字段会以 ******** 掩码显示；保持不变不会覆盖原值。删除某个顶层字段会通知后端移除；需要修改敏感字段时直接填入新值即可。"
        />
        <FormItem v-if="isRoot" label="当前账号密码（修改含敏感字段的配置时必填）">
          <InputPassword
            v-model:value="editModal.password"
            autocomplete="current-password"
            placeholder="root 修改含敏感键的配置需要密码二次确认"
          />
        </FormItem>
      </Form>
    </Modal>
  </div>
</template>
