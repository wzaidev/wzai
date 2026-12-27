<script setup lang="ts">
import type { BotView } from '#/api';

import { onMounted, reactive, ref, watch } from 'vue';

import {
  Alert,
  Button,
  Form,
  FormItem,
  Input,
  message,
  Modal,
  Popconfirm,
  Switch,
  Table,
  Tag,
  Textarea,
} from 'ant-design-vue';

import {
  addAgentBotApi,
  apiErrorMessage,
  deleteAgentBotApi,
  getAgentBotsApi,
  updateAgentBotApi,
} from '#/api';

import { diffConfig, formatTime, parseJsonObject, prettyJson } from '../../shared';

defineOptions({ name: 'AgentBotsTab' });

const props = defineProps<{
  agentId: number;
  canAdmin: boolean;
}>();

const rows = ref<BotView[]>([]);
const loading = ref(false);

const modal = reactive({
  open: false,
  saving: false,
  mode: 'create' as 'create' | 'edit',
  id: 0,
  adapter: '',
  platform: '',
  bot_id: '',
  enabled: true,
  configText: '{}',
  origConfig: {} as Record<string, any>,
});

async function load() {
  loading.value = true;
  try {
    rows.value = (await getAgentBotsApi(props.agentId)) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载机器人绑定失败'));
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
    adapter: '',
    platform: '',
    bot_id: '',
    enabled: true,
    configText: '{}',
    origConfig: {},
  });
}

function openEdit(record: BotView) {
  Object.assign(modal, {
    open: true,
    saving: false,
    mode: 'edit',
    id: record.id,
    adapter: record.adapter,
    platform: record.platform,
    bot_id: record.bot_id,
    enabled: Boolean(record.enabled),
    configText: prettyJson(record.config ?? {}),
    origConfig: JSON.parse(JSON.stringify(record.config ?? {})),
  });
}

async function submit() {
  let config: Record<string, any>;
  try {
    config = parseJsonObject(modal.configText, '机器人配置');
  } catch (e: any) {
    message.error(e?.message ?? '配置不是合法的 JSON 对象');
    return;
  }
  if (modal.mode === 'create') {
    const adapter = modal.adapter.trim();
    const platform = modal.platform.trim();
    const botID = modal.bot_id.trim();
    if (!adapter || !platform || !botID) {
      message.warning('请填写 adapter、platform 与 bot_id');
      return;
    }
    modal.saving = true;
    try {
      await addAgentBotApi(props.agentId, {
        adapter,
        bot_id: botID,
        config,
        enabled: modal.enabled,
        platform,
      });
      message.success('机器人已绑定');
      modal.open = false;
      await load();
    } catch (e: any) {
      message.error(apiErrorMessage(e, '绑定机器人失败'));
    } finally {
      modal.saving = false;
    }
    return;
  }

  const patch = diffConfig(modal.origConfig, config);
  const payload: { config?: Record<string, any>; enabled?: boolean } = {
    enabled: modal.enabled,
  };
  if (Object.keys(patch).length > 0) payload.config = patch;
  modal.saving = true;
  try {
    await updateAgentBotApi(props.agentId, modal.id, payload);
    message.success('机器人绑定已更新');
    modal.open = false;
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '更新机器人绑定失败'));
  } finally {
    modal.saving = false;
  }
}

async function remove(record: BotView) {
  try {
    await deleteAgentBotApi(props.agentId, record.id);
    message.success('机器人已解绑');
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '解绑机器人失败'));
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
      message="Viewer 只读：机器人绑定由 Agent Admin / Owner / root 管理。配置中的敏感字段已掩码显示。"
    />
    <div class="mb-3 flex gap-2">
      <Button v-if="canAdmin" size="small" type="primary" @click="openCreate">
        绑定机器人
      </Button>
      <Button size="small" @click="load">刷新</Button>
    </div>

    <Table
      :data-source="rows"
      :loading="loading"
      :pagination="false"
      :row-key="(record: BotView) => record.id"
      size="small"
    >
      <Table.Column title="ID" data-index="id" width="70" />
      <Table.Column title="Adapter" data-index="adapter" />
      <Table.Column title="Platform" data-index="platform" />
      <Table.Column title="Bot ID" data-index="bot_id" />
      <Table.Column title="配置（敏感项已掩码）">
        <template #default="{ record }">
          <code class="text-xs break-all">{{ JSON.stringify(record.config ?? {}) }}</code>
        </template>
      </Table.Column>
      <Table.Column title="启用" width="90">
        <template #default="{ record }">
          <Tag :color="record.enabled ? 'green' : 'default'">
            {{ record.enabled ? '启用' : '停用' }}
          </Tag>
        </template>
      </Table.Column>
      <Table.Column title="更新时间" width="170">
        <template #default="{ record }">
          {{ formatTime(record.updated_at) }}
        </template>
      </Table.Column>
      <Table.Column v-if="canAdmin" title="操作" width="170">
        <template #default="{ record }">
          <Button class="mr-2" size="small" @click="openEdit(record)">编辑</Button>
          <Popconfirm
            title="确定解绑该机器人？"
            @confirm="remove(record)"
          >
            <Button danger size="small">解绑</Button>
          </Popconfirm>
        </template>
      </Table.Column>
    </Table>

    <Modal
      v-model:open="modal.open"
      :confirm-loading="modal.saving"
      :title="modal.mode === 'create' ? '绑定机器人' : '编辑机器人绑定'"
      ok-text="保存"
      width="620px"
      @ok="submit"
    >
      <Form layout="vertical">
        <FormItem label="Adapter" required>
          <Input
            v-model:value="modal.adapter"
            :disabled="modal.mode === 'edit'"
            placeholder="如 qq / telegram / wechat"
          />
        </FormItem>
        <FormItem label="Platform" required>
          <Input
            v-model:value="modal.platform"
            :disabled="modal.mode === 'edit'"
            placeholder="如 qq / telegram"
          />
        </FormItem>
        <FormItem label="Bot ID" required>
          <Input
            v-model:value="modal.bot_id"
            :disabled="modal.mode === 'edit'"
            placeholder="机器人账号 ID（同一机器人只能绑定一个 Agent）"
          />
        </FormItem>
        <FormItem label="配置（JSON 对象，可选）">
          <Textarea
            v-model:value="modal.configText"
            :auto-size="{ maxRows: 12, minRows: 5 }"
            class="font-mono"
          />
        </FormItem>
        <Alert
          class="mb-3"
          type="warning"
          show-icon
          message="敏感字段（如 token / secret / api_key）以 ******** 掩码显示；保持不变不会覆盖原值，直接填入新值即可修改；删除顶层字段会从配置中移除。"
        />
        <FormItem label="启用">
          <Switch v-model:checked="modal.enabled" />
        </FormItem>
      </Form>
    </Modal>
  </div>
</template>
