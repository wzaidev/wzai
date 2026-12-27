<script setup lang="ts">
import type { GroupSettingInput, GroupSettingView } from '#/api';

import { onMounted, reactive, ref, watch } from 'vue';

import {
  Alert,
  Button,
  Checkbox,
  Divider,
  Form,
  FormItem,
  Input,
  InputPassword,
  message,
  Modal,
  Popconfirm,
  Table,
  Tag,
  Textarea,
} from 'ant-design-vue';

import {
  apiErrorMessage,
  deleteAgentGroupApi,
  getAgentGroupApi,
  getAgentGroupsApi,
  putAgentGroupApi,
  revealAgentGroupApi,
  verifyAgentGroupAdminApi,
} from '#/api';
import SensitiveRevealButton from '#/components/SensitiveRevealButton.vue';

import {
  formatTime,
  GROUP_SETTING_KEYS_HINT,
  parseJsonObject,
  prettyJson,
} from '../../shared';

defineOptions({ name: 'AgentGroupsTab' });

const props = defineProps<{
  agentId: number;
  autoGroup?: null | { groupID: string; platform: string };
  canAdmin: boolean;
  isRoot: boolean;
}>();

interface StoredProof {
  agent_id?: number;
  group_id?: string;
  im_user_id?: string;
  platform?: string;
  platform_role?: string;
}

function readStoredProof(
  platform: string,
  groupID: string,
): null | StoredProof {
  try {
    const raw = sessionStorage.getItem('wz_group_admin_proof');
    if (!raw) return null;
    const p = JSON.parse(raw) as StoredProof;
    if (
      Number(p.agent_id) === Number(props.agentId) &&
      p.platform === platform &&
      p.group_id === groupID
    ) {
      return p;
    }
  } catch {
    // ignore malformed storage
  }
  return null;
}

const rows = ref<GroupSettingView[]>([]);
const loading = ref(false);

const editor = reactive({
  open: false,
  saving: false,
  isNew: true,
  platform: '',
  groupID: '',
  settingsText: '{}',
  provider: '',
  baseUrl: '',
  model: '',
  apiKey: '',
  clearApiKey: false,
  hasApiKey: false,
  version: 0,
  savedVersion: 0,
  platformRole: '',
  imUserID: '',
  token: '',
  verifying: false,
  verifyResult: null as null | { is_admin: boolean; reason: string },
});

let autoOpened = false;

async function load() {
  loading.value = true;
  try {
    rows.value = (await getAgentGroupsApi(props.agentId)) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载群配置失败'));
  } finally {
    loading.value = false;
  }
  await maybeAutoOpen();
}

onMounted(load);
watch(() => props.agentId, () => {
  autoOpened = false;
  load();
});
watch(
  () => props.autoGroup,
  () => {
    maybeAutoOpen();
  },
);

async function maybeAutoOpen() {
  if (autoOpened || !props.autoGroup) return;
  if (!props.autoGroup.platform && !props.autoGroup.groupID) return;
  autoOpened = true;
  const platform = props.autoGroup.platform.trim();
  const groupID = props.autoGroup.groupID.trim();
  const hit = rows.value.find(
    (r) => r.platform === platform && r.group_id === groupID,
  );
  if (hit) {
    await openEdit(hit);
  } else if (platform && groupID) {
    openCreate({ group_id: groupID, platform });
  }
}

function resetEditor() {
  Object.assign(editor, {
    open: true,
    saving: false,
    isNew: true,
    platform: '',
    groupID: '',
    settingsText: '{\n}',
    provider: '',
    baseUrl: '',
    model: '',
    apiKey: '',
    clearApiKey: false,
    hasApiKey: false,
    version: 0,
    savedVersion: 0,
    platformRole: '',
    imUserID: '',
    token: '',
    verifying: false,
    verifyResult: null,
  });
}

function openCreate(prefill?: { group_id?: string; platform?: string }) {
  resetEditor();
  editor.platform = prefill?.platform ?? '';
  editor.groupID = prefill?.group_id ?? '';
}

function fillEditor(v: GroupSettingView) {
  Object.assign(editor, {
    open: true,
    saving: false,
    isNew: false,
    platform: v.platform,
    groupID: v.group_id,
    settingsText: prettyJson(v.settings ?? {}),
    provider: v.model?.provider ?? '',
    baseUrl: v.model?.base_url ?? '',
    model: v.model?.model ?? '',
    apiKey: '',
    clearApiKey: false,
    hasApiKey: Boolean(v.model?.has_api_key),
    version: v.version ?? 0,
    savedVersion: 0,
    verifying: false,
    verifyResult: null,
  });
}

async function openEdit(row: GroupSettingView) {
  const proof = readStoredProof(row.platform, row.group_id);
  let detail: GroupSettingView = row;
  try {
    detail = await getAgentGroupApi(props.agentId, row.platform, row.group_id, {
      im_user_id: proof?.im_user_id,
      platform_role: proof?.platform_role,
    });
  } catch {
    // fall back to the list row (already masked)
  }
  fillEditor(detail);
  if (proof) {
    editor.platformRole = proof.platform_role ?? '';
    editor.imUserID = proof.im_user_id ?? '';
  }
}

async function openRow(row: GroupSettingView) {
  await openEdit(row);
}

async function save() {
  const platform = editor.platform.trim();
  const groupID = editor.groupID.trim();
  if (!platform || !groupID) {
    message.warning('请填写平台与群 ID');
    return;
  }
  let settings: Record<string, any>;
  try {
    settings = parseJsonObject(editor.settingsText, '群设置');
  } catch (e: any) {
    message.error(e?.message ?? '群设置不是合法的 JSON 对象');
    return;
  }
  const model = {
    base_url: editor.baseUrl.trim(),
    clear_api_key: editor.clearApiKey,
    model: editor.model.trim(),
    provider: editor.provider.trim(),
    api_key: editor.apiKey.trim(),
  };
  const body: Record<string, any> = { model, settings };
  if (editor.platformRole.trim()) body.platform_role = editor.platformRole.trim();
  if (editor.imUserID.trim()) body.im_user_id = editor.imUserID.trim();
  if (editor.token.trim()) body.token = editor.token.trim();

  editor.saving = true;
  try {
    const res = await putAgentGroupApi(
      props.agentId,
      platform,
      groupID,
      body as GroupSettingInput,
    );
    const version = res?.version ?? editor.version + 1;
    editor.isNew = false;
    editor.version = version;
    editor.savedVersion = version;
    editor.hasApiKey = Boolean(res?.model?.has_api_key);
    editor.apiKey = '';
    editor.clearApiKey = false;
    editor.token = '';
    if (res?.settings) editor.settingsText = prettyJson(res.settings);
    if (res?.model) {
      editor.provider = res.model.provider ?? '';
      editor.baseUrl = res.model.base_url ?? '';
      editor.model = res.model.model ?? '';
    }
    message.success(`群配置已保存（版本 v${version}）`);
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '保存群配置失败'));
  } finally {
    editor.saving = false;
  }
}

async function verifyAdmin() {
  const platform = editor.platform.trim();
  const groupID = editor.groupID.trim();
  if (!platform || !groupID) {
    message.warning('请先填写平台与群 ID');
    return;
  }
  editor.verifying = true;
  editor.verifyResult = null;
  try {
    const res = await verifyAgentGroupAdminApi(props.agentId, platform, groupID, {
      im_user_id: editor.imUserID.trim() || undefined,
      platform_role: editor.platformRole.trim() || undefined,
    });
    editor.verifyResult = {
      is_admin: Boolean(res?.is_admin),
      reason: res?.reason ?? '',
    };
    if (res?.is_admin) message.success('校验通过：是群管理员');
    else message.warning(`校验未通过${res?.reason ? `：${res.reason}` : ''}`);
  } catch (e: any) {
    message.error(apiErrorMessage(e, '校验群管理员身份失败'));
  } finally {
    editor.verifying = false;
  }
}

async function removeGroup(row: GroupSettingView) {
  try {
    await deleteAgentGroupApi(props.agentId, row.platform, row.group_id);
    message.success('群配置已删除');
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '删除群配置失败'));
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
      message="你不是该 Agent 的 Admin / Owner / root。可只读查看群配置；如需修改，编辑时请填写「群管理员证明」（平台角色 + 已绑定 IM 用户 ID），或使用 IM 群管理链接兑换得到的一次性令牌。"
    />
    <Alert
      v-else
      class="mb-3"
      type="info"
      show-icon
      message="群配置按 (platform, group_id) 覆盖 Agent 默认设置，白名单内的 settings 与群级模型（provider / base_url / model / api_key）支持加密与掩码；每次保存版本号 +1。"
    />
    <div class="mb-3 flex gap-2">
      <Button size="small" type="primary" @click="openCreate()">
        新增群配置
      </Button>
      <Button size="small" @click="load">刷新</Button>
    </div>

    <Table
      :data-source="rows"
      :loading="loading"
      :pagination="false"
      :row-key="(record: GroupSettingView) => `${record.platform}:${record.group_id}`"
      size="small"
    >
      <Table.Column title="平台" data-index="platform" width="120" />
      <Table.Column title="群 ID" data-index="group_id" width="150" />
      <Table.Column title="版本" width="90">
        <template #default="{ record }">
          <Tag color="blue">v{{ record.version }}</Tag>
        </template>
      </Table.Column>
      <Table.Column title="设置（settings）">
        <template #default="{ record }">
          <code class="text-xs break-all">{{ JSON.stringify(record.settings ?? {}) }}</code>
        </template>
      </Table.Column>
      <Table.Column title="群级模型">
        <template #default="{ record }">
          <div v-if="record.model && (record.model.provider || record.model.model || record.model.base_url || record.model.has_api_key)" class="text-xs">
            <div>
              {{ record.model.provider || '-' }} / {{ record.model.model || '-' }}
            </div>
            <div class="text-gray-500">{{ record.model.base_url || '-' }}</div>
            <Tag :color="record.model.has_api_key ? 'orange' : 'default'" class="mt-1">
              API Key: {{ record.model.has_api_key ? record.model.api_key || '********' : '未设置' }}
            </Tag>
          </div>
          <span v-else class="text-xs text-gray-400">未配置</span>
        </template>
      </Table.Column>
      <Table.Column title="更新时间" width="170">
        <template #default="{ record }">
          {{ formatTime(record.updated_at) }}
        </template>
      </Table.Column>
      <Table.Column title="操作" width="160">
        <template #default="{ record }">
          <Button class="mr-2" size="small" @click="openRow(record)">
            {{ canAdmin ? '编辑' : '查看/编辑' }}
          </Button>
          <Popconfirm
            v-if="canAdmin"
            title="确定删除该群配置？删除后该群将回退使用 Agent 默认设置。"
            @confirm="removeGroup(record)"
          >
            <Button danger size="small">删除</Button>
          </Popconfirm>
        </template>
      </Table.Column>
    </Table>

    <Modal
      v-model:open="editor.open"
      :confirm-loading="editor.saving"
      :title="
        editor.isNew
          ? '新增群配置'
          : `编辑群配置 ${editor.platform}:${editor.groupID}（当前 v${editor.version}）`
      "
      ok-text="保存"
      width="780px"
      @ok="save"
    >
      <Alert
        v-if="editor.savedVersion"
        class="mb-3"
        show-icon
        type="success"
        :message="`群配置已保存，当前版本：v${editor.savedVersion}（版本号已递增，Agent 侧可按版本热更新）`"
      />

      <Form layout="vertical">
        <div class="grid grid-cols-2 gap-3">
          <FormItem label="平台（platform）" required>
            <Input
              v-model:value="editor.platform"
              :disabled="!editor.isNew"
              placeholder="如 qq / telegram / wechat"
            />
          </FormItem>
          <FormItem label="群 ID（group_id）" required>
            <Input
              v-model:value="editor.groupID"
              :disabled="!editor.isNew"
              placeholder="平台内的群唯一标识"
            />
          </FormItem>
        </div>

        <FormItem label="群级设置 settings（白名单 JSON 对象）">
          <Textarea
            v-model:value="editor.settingsText"
            :auto-size="{ maxRows: 12, minRows: 5 }"
            class="font-mono"
            placeholder='例如 {"personality":"群里的助手","trigger_probability":0.3,"enabled":true}'
          />
        </FormItem>
        <p class="-mt-2 mb-3 text-xs text-gray-500">
          允许的键：{{ GROUP_SETTING_KEYS_HINT }}
        </p>

        <Divider orientation="left" plain>群级模型（可选）</Divider>
        <div class="grid grid-cols-2 gap-3">
          <FormItem label="Provider">
            <Input v-model:value="editor.provider" placeholder="如 openai / deepseek" />
          </FormItem>
          <FormItem label="Model">
            <Input v-model:value="editor.model" placeholder="如 gpt-4o-mini" />
          </FormItem>
          <FormItem label="Base URL">
            <Input v-model:value="editor.baseUrl" placeholder="如 https://api.openai.com/v1" />
          </FormItem>
          <FormItem label="API Key">
            <InputPassword
              v-model:value="editor.apiKey"
              autocomplete="off"
              :placeholder="
                editor.hasApiKey
                  ? '已设置（********），留空保持不变；输入新值则覆盖'
                  : '未设置，填写后加密保存'
              "
            />
          </FormItem>
        </div>
        <div class="mb-3 flex flex-wrap items-center gap-4">
          <Checkbox v-model:checked="editor.clearApiKey">
            清除已保存的 API Key
          </Checkbox>
          <SensitiveRevealButton
            v-if="!editor.isNew && editor.hasApiKey"
            :action="
              (pw) =>
                revealAgentGroupApi(
                  props.agentId,
                  editor.platform,
                  editor.groupID,
                  pw,
                )
            "
            button-text="揭示群级 API Key"
            description="揭示群级模型 API Key 需要输入当前账号密码；本次操作会写入审计日志，明文仅临时展示。"
            title="揭示群级模型 API Key"
          />
          <span v-if="!editor.isNew && editor.hasApiKey && !editor.apiKey" class="text-xs text-gray-500">
            已保存的 API Key 不会回显，仅显示掩码。
          </span>
        </div>

        <Divider orientation="left" plain>
          群管理员证明（Agent Admin / Owner / root 保存时不需要）
        </Divider>
        <Alert
          v-if="!canAdmin"
          class="mb-3"
          type="warning"
          show-icon
          message="你当前不是该 Agent 的管理员。保存需要填写：平台角色（owner / admin / administrator / group_owner / group_admin）且 IM 用户 ID 对应账号已绑定到当前用户；或填写有效的 group_admin 一次性令牌。"
        />
        <div class="grid grid-cols-3 gap-3">
          <FormItem label="platform_role">
            <Input
              v-model:value="editor.platformRole"
              placeholder="owner / admin / administrator"
            />
          </FormItem>
          <FormItem label="im_user_id">
            <Input
              v-model:value="editor.imUserID"
              placeholder="已绑定到当前账号的 IM 用户 ID"
            />
          </FormItem>
          <FormItem label="group_admin_token">
            <Input
              v-model:value="editor.token"
              placeholder="一次性令牌（可选）"
            />
          </FormItem>
        </div>
        <div class="mb-3 flex flex-wrap items-center gap-3">
          <Button
            :loading="editor.verifying"
            size="small"
            @click="verifyAdmin"
          >
            校验群管理员身份
          </Button>
          <Alert
            v-if="editor.verifyResult"
            :message="
              editor.verifyResult.is_admin
                ? `校验结果：是群管理员${editor.verifyResult.reason ? `（${editor.verifyResult.reason}）` : ''}`
                : `校验结果：不是群管理员${editor.verifyResult.reason ? `（${editor.verifyResult.reason}）` : ''}`
            "
            :type="editor.verifyResult.is_admin ? 'success' : 'error'"
            banner
          />
        </div>
      </Form>
    </Modal>
  </div>
</template>
