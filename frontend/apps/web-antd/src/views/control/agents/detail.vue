<script setup lang="ts">
import type { AgentView } from '#/api';

import { computed, onMounted, reactive, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';

import {
  Alert,
  Button,
  Card,
  Descriptions,
  DescriptionsItem,
  Form,
  FormItem,
  Input,
  InputPassword,
  message,
  Modal,
  Popconfirm,
  Result,
  Space,
  Spin,
  TabPane,
  Tabs,
  Tag,
  Textarea,
} from 'ant-design-vue';

import {
  apiErrorMessage,
  deleteAgentApi,
  getAgentApi,
  patchAgentApi,
  revealAgentConfigApi,
} from '#/api';
import SensitiveRevealButton from '#/components/SensitiveRevealButton.vue';
import { useAuthStore } from '#/store';

import {
  diffConfig,
  formatTime,
  parseJsonObject,
  prettyJson,
  roleColor,
  roleLabel,
} from '../shared';
import BotsTab from './components/bots-tab.vue';
import GroupsTab from './components/groups-tab.vue';
import MembersTab from './components/members-tab.vue';
import SandboxesTab from './components/sandboxes-tab.vue';

defineOptions({ name: 'ControlAgentDetail' });

const route = useRoute();
const router = useRouter();
const authStore = useAuthStore();

const VALID_TABS = ['basic', 'bots', 'groups', 'members', 'sandboxes'];

function resolveTab(): string {
  const raw = typeof route.query.tab === 'string' ? route.query.tab : 'basic';
  return VALID_TABS.includes(raw) ? raw : 'basic';
}

const agentId = computed(() => Number(route.params.id));
const agent = ref<AgentView | null>(null);
const loading = ref(true);
const loadError = ref<null | {
  message: string;
  status?: number;
  title: string;
}>(null);
const activeTab = ref(resolveTab());

const isRoot = computed(() => authStore.isRoot);
const myRole = computed(
  () =>
    agent.value?.role ||
    authStore.agentRole(agentId.value) ||
    'viewer',
);
const canAdmin = computed(
  () =>
    isRoot.value || myRole.value === 'owner' || myRole.value === 'admin',
);
const canOwner = computed(() => isRoot.value || myRole.value === 'owner');

/** Group editor shortcut from IM group_admin links: ?tab=groups&platform=..&group_id=.. */
const autoGroup = computed(() => {
  const platform =
    typeof route.query.platform === 'string' ? route.query.platform : '';
  const groupID =
    typeof route.query.group_id === 'string' ? route.query.group_id : '';
  return platform && groupID ? { groupID, platform } : null;
});

async function loadAgent() {
  if (!Number.isFinite(agentId.value) || agentId.value <= 0) {
    loading.value = false;
    loadError.value = {
      message: '地址中的 Agent ID 不合法。',
      title: '无效的 Agent ID',
    };
    return;
  }
  loading.value = true;
  loadError.value = null;
  try {
    agent.value = await getAgentApi(agentId.value);
  } catch (e: any) {
    const status: number | undefined = e?.response?.status;
    agent.value = null;
    if (status === 403) {
      loadError.value = {
        message: apiErrorMessage(e, '当前账号不是该 Agent 的成员'),
        status,
        title: '无权限访问该 Agent',
      };
    } else if (status === 404) {
      loadError.value = {
        message: '该 Agent 不存在，可能已被删除。',
        status,
        title: 'Agent 不存在',
      };
    } else {
      loadError.value = {
        message: apiErrorMessage(e, '加载 Agent 失败'),
        status,
        title: '加载 Agent 失败',
      };
    }
  } finally {
    loading.value = false;
  }
}

onMounted(loadAgent);
watch(agentId, () => {
  activeTab.value = resolveTab();
  loadAgent();
});

function onTabChange(key: number | string) {
  activeTab.value = String(key);
  router.replace({ query: { ...route.query, tab: activeTab.value } });
}

async function refreshAll() {
  await loadAgent();
  await authStore.fetchUserInfo().catch(() => {});
}

const editModal = reactive({
  open: false,
  saving: false,
  name: '',
  description: '',
  configText: '{}',
  origConfig: {} as Record<string, any>,
  password: '',
});

function openEdit() {
  if (!agent.value) return;
  Object.assign(editModal, {
    open: true,
    saving: false,
    name: agent.value.name ?? '',
    description: agent.value.description ?? '',
    configText: prettyJson(agent.value.config ?? {}),
    origConfig: JSON.parse(JSON.stringify(agent.value.config ?? {})),
    password: '',
  });
}

async function submitEdit() {
  if (!agent.value) return;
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
    agent.value = await patchAgentApi(agentId.value, payload);
    message.success('Agent 已更新');
    editModal.open = false;
    await loadAgent();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '更新 Agent 失败'));
  } finally {
    editModal.saving = false;
  }
}

async function removeAgent() {
  try {
    await deleteAgentApi(agentId.value);
    message.success('Agent 已删除');
    await authStore.fetchUserInfo().catch(() => {});
    router.push('/control/agents');
  } catch (e: any) {
    message.error(apiErrorMessage(e, '删除 Agent 失败'));
  }
}

function errorStatus() {
  if (loadError.value?.status === 403) return '403';
  if (loadError.value?.status === 404) return '404';
  return 'error';
}
</script>

<template>
  <div class="p-4">
    <div v-if="loading" class="flex justify-center py-16">
      <Spin size="large" />
    </div>

    <Result
      v-else-if="loadError"
      :status="errorStatus()"
      :sub-title="loadError.message"
      :title="loadError.title"
    >
      <template #extra>
        <Space>
          <Button type="primary" @click="router.push('/control/agents')">
            返回 Agent 列表
          </Button>
          <Button @click="loadAgent">重试</Button>
        </Space>
      </template>
    </Result>

    <template v-else-if="agent">
      <Card :bordered="false" class="mb-4">
        <div class="flex flex-wrap items-start justify-between gap-3">
          <div>
            <div class="mb-1 flex flex-wrap items-center gap-2">
              <Button size="small" @click="router.push('/control/agents')">
                返回列表
              </Button>
              <h2 class="m-0 text-xl font-semibold">
                {{ agent.name }}
                <span class="ml-1 text-sm font-normal text-gray-400">
                  #{{ agent.id }}
                </span>
              </h2>
              <Tag :color="roleColor(myRole)">我的角色：{{ roleLabel(myRole) }}</Tag>
              <Tag v-if="isRoot">root</Tag>
              <Tag v-if="!canAdmin" color="default">只读</Tag>
            </div>
            <p class="m-0 text-sm text-gray-500">
              {{ agent.description || '暂无描述' }}
            </p>
          </div>
          <Space wrap>
            <Button size="small" @click="refreshAll">刷新</Button>
            <SensitiveRevealButton
              v-if="canAdmin"
              :action="(pw) => revealAgentConfigApi(agentId, pw)"
              button-text="揭示敏感配置"
              description="揭示 Agent 配置中的敏感字段需要输入当前账号密码进行二次确认；本次操作会写入审计日志，明文仅临时展示，关闭后立即清除。"
              title="揭示 Agent 敏感配置"
            />
            <Button v-if="canAdmin" size="small" type="primary" @click="openEdit">
              编辑 Agent
            </Button>
            <Popconfirm
              v-if="canOwner"
              title="确定删除该 Agent？其成员、机器人绑定、群配置与 SSH 沙盒都会一并删除，且无法恢复。"
              @confirm="removeAgent"
            >
              <Button danger size="small">删除 Agent</Button>
            </Popconfirm>
          </Space>
        </div>
      </Card>

      <Card :bordered="false">
        <Tabs :active-key="activeTab" @change="onTabChange">
          <TabPane key="basic" tab="基本信息">
            <Alert
              v-if="!canAdmin"
              class="mb-3"
              type="info"
              show-icon
              message="你当前对该 Agent 为只读访问（Viewer）：可以查看掩码后的配置，但不能修改、揭示敏感信息或管理成员 / 机器人 / 群配置 / SSH 沙盒。"
            />
            <Alert
              v-else
              class="mb-3"
              type="info"
              show-icon
              :message="`你对该 Agent 拥有 ${roleLabel(myRole)} 权限：可编辑配置、管理机器人绑定、群配置与 SSH 沙盒${canOwner ? '，并可管理成员、转移所有权与删除 Agent' : ''}。敏感项默认掩码，揭示时需要密码二次确认并记录审计。`"
            />

            <Descriptions bordered :column="2" size="small">
              <DescriptionsItem label="Agent ID">{{ agent.id }}</DescriptionsItem>
              <DescriptionsItem label="名称">{{ agent.name }}</DescriptionsItem>
              <DescriptionsItem label="描述" :span="2">
                {{ agent.description || '-' }}
              </DescriptionsItem>
              <DescriptionsItem label="我的角色">
                <Tag :color="roleColor(agent.role)">
                  {{ roleLabel(agent.role) }}
                </Tag>
              </DescriptionsItem>
              <DescriptionsItem label="Owner 用户 ID">
                {{ agent.owner_user_id }}
              </DescriptionsItem>
              <DescriptionsItem label="创建时间">
                {{ formatTime(agent.created_at) }}
              </DescriptionsItem>
              <DescriptionsItem label="更新时间">
                {{ formatTime(agent.updated_at) }}
              </DescriptionsItem>
            </Descriptions>

            <h3 class="mt-5 mb-2 text-base font-medium">
              Agent 配置（敏感项已掩码）
            </h3>
            <pre
              class="max-h-96 overflow-auto rounded bg-gray-50 p-3 text-xs leading-5 dark:bg-gray-900"
              >{{ prettyJson(agent.config ?? {}) }}</pre
            >
            <p class="mt-2 text-xs text-gray-500">
              敏感字段以 ******** 掩码显示，不会随页面长期展示明文。需要查看明文时请点击右上角「揭示敏感配置」，输入当前账号密码完成二次确认（操作会写入审计日志，关闭结果后即刻清除）。
            </p>
          </TabPane>

          <TabPane key="members" tab="成员">
            <MembersTab
              :agent-id="agentId"
              :is-root="isRoot"
              :owner-user-id="agent.owner_user_id"
              :role="myRole"
              @changed="refreshAll"
            />
          </TabPane>

          <TabPane key="bots" tab="机器人绑定">
            <BotsTab :agent-id="agentId" :can-admin="canAdmin" />
          </TabPane>

          <TabPane key="groups" tab="群配置">
            <GroupsTab
              :agent-id="agentId"
              :auto-group="autoGroup"
              :can-admin="canAdmin"
              :is-root="isRoot"
            />
          </TabPane>

          <TabPane key="sandboxes" tab="SSH 沙盒">
            <SandboxesTab :agent-id="agentId" :can-admin="canAdmin" />
          </TabPane>
        </Tabs>
      </Card>
    </template>

    <!-- 编辑 Agent -->
    <Modal
      v-model:open="editModal.open"
      :confirm-loading="editModal.saving"
      ok-text="保存"
      title="编辑 Agent"
      width="680px"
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
          message="敏感字段以 ******** 掩码显示；保持不变不会覆盖原值；删除顶层字段会通知后端移除该字段；修改敏感字段时直接填入新值即可。"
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
