<script setup lang="ts">
import type { AuditLogRow } from '#/api';

import { computed, onMounted, reactive, ref } from 'vue';

import {
  Alert,
  Button,
  Card,
  Form,
  FormItem,
  Input,
  InputNumber,
  message,
  Select,
  Space,
  Table,
  Tag,
} from 'ant-design-vue';

import { apiErrorMessage, getAuditLogsApi } from '#/api';
import { useAuthStore } from '#/store';

import { formatTime, prettyJson } from '../shared';

defineOptions({ name: 'ControlAudit' });

const authStore = useAuthStore();
const isRoot = computed(() => authStore.isRoot);

const LIMIT_OPTIONS = [20, 50, 100, 200].map((n) => ({
  label: `每页 ${n} 条`,
  value: n,
}));

const filters = reactive({
  action: '',
  actor_id: undefined as number | undefined,
  agent_id: undefined as number | undefined,
  limit: 50,
});

const offset = ref(0);
const rows = ref<AuditLogRow[]>([]);
const loading = ref(false);

async function load() {
  loading.value = true;
  try {
    rows.value =
      (await getAuditLogsApi({
        action: filters.action.trim() || undefined,
        actor_id: filters.actor_id ?? undefined,
        agent_id: filters.agent_id ?? undefined,
        limit: filters.limit,
        offset: offset.value,
      })) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载审计日志失败'));
  } finally {
    loading.value = false;
  }
}

onMounted(load);

function search() {
  offset.value = 0;
  void load();
}

function reset() {
  Object.assign(filters, { action: '', actor_id: undefined, agent_id: undefined });
  offset.value = 0;
  void load();
}

function prevPage() {
  if (offset.value <= 0) return;
  offset.value = Math.max(0, offset.value - filters.limit);
  void load();
}

function nextPage() {
  if (rows.value.length < filters.limit) return;
  offset.value += filters.limit;
  void load();
}

function detailSummary(detail: string) {
  if (!detail) return '-';
  const text = String(detail);
  return text.length > 80 ? `${text.slice(0, 80)}…` : text;
}

function actionColor(action: string) {
  if (action.includes('reveal')) return 'red';
  if (action.includes('delete') || action.includes('disable')) return 'volcano';
  if (action.includes('create') || action.includes('register')) return 'green';
  if (action.includes('update') || action.includes('settings')) return 'blue';
  return 'default';
}
</script>

<template>
  <div class="p-4">
    <Card :bordered="false" title="审计日志">
      <template #extra>
        <Button size="small" :loading="loading" @click="load">刷新</Button>
      </template>

      <Alert
        class="mb-3"
        type="info"
        show-icon
        :message="
          isRoot
            ? 'root 可查看全部审计日志，并按动作、操作者 ID、Agent ID 筛选；点击行首箭头可展开完整详情（JSON）。'
            : '普通用户仅能看到本人操作以及自己作为 Owner / Admin 管理的 Agent 相关审计记录；筛选无权访问的 Agent 会返回 403。'
        "
      />

      <Form class="mb-3" layout="inline" @submit.prevent="search">
        <FormItem label="动作（action）">
          <Input
            v-model:value="filters.action"
            allow-clear
            placeholder="如 user.update / agent.config.reveal"
            style="width: 240px"
            @press-enter="search"
          />
        </FormItem>
        <FormItem label="操作者 ID（actor_id）">
          <InputNumber
            v-model:value="filters.actor_id"
            :min="1"
            placeholder="可选"
            style="width: 120px"
          />
        </FormItem>
        <FormItem label="Agent ID（agent_id）">
          <InputNumber
            v-model:value="filters.agent_id"
            :min="1"
            placeholder="可选"
            style="width: 120px"
          />
        </FormItem>
        <FormItem label="每页">
          <Select
            v-model:value="filters.limit"
            :options="LIMIT_OPTIONS"
            style="width: 120px"
            @change="search"
          />
        </FormItem>
        <FormItem>
          <Space>
            <Button :loading="loading" type="primary" @click="search">查询</Button>
            <Button @click="reset">重置</Button>
          </Space>
        </FormItem>
      </Form>

      <Table
        :data-source="rows"
        :loading="loading"
        :pagination="false"
        :row-key="(record: AuditLogRow) => record.id"
        :scroll="{ x: 1100 }"
        size="small"
      >
        <Table.Column title="时间" width="170">
          <template #default="{ record }">
            {{ formatTime(record.created_at) }}
          </template>
        </Table.Column>
        <Table.Column title="操作者" width="150">
          <template #default="{ record }">
            <span>{{ record.actor || '-' }}</span>
            <span v-if="record.actor_id" class="ml-1 text-xs text-gray-400">
              #{{ record.actor_id }}
            </span>
          </template>
        </Table.Column>
        <Table.Column title="动作" width="210">
          <template #default="{ record }">
            <Tag :color="actionColor(record.action)">{{ record.action }}</Tag>
          </template>
        </Table.Column>
        <Table.Column title="Agent ID" width="90">
          <template #default="{ record }">
            {{ record.agent_id || '-' }}
          </template>
        </Table.Column>
        <Table.Column title="对象" width="210">
          <template #default="{ record }">
            <code class="text-xs">
              {{ record.target_type || '-' }}:{{ record.target_id || '-' }}
            </code>
          </template>
        </Table.Column>
        <Table.Column title="IP" width="120" data-index="ip" />
        <Table.Column title="详情" ellipsis>
          <template #default="{ record }">
            {{ detailSummary(record.detail) }}
          </template>
        </Table.Column>
        <template #expandedRowRender="{ record }">
          <pre
            class="max-h-72 overflow-auto rounded bg-gray-50 p-3 text-xs leading-5 dark:bg-gray-900"
            >{{ prettyJson(record.detail) }}</pre
          >
        </template>
      </Table>

      <div class="mt-3 flex flex-wrap items-center justify-between gap-2">
        <span class="text-xs text-gray-500">
          从第 {{ offset + 1 }} 条开始，本页 {{ rows.length }} 条（每页 {{ filters.limit }} 条）
        </span>
        <Space>
          <Button :disabled="offset <= 0 || loading" size="small" @click="prevPage">
            上一页
          </Button>
          <Button
            :disabled="rows.length < filters.limit || loading"
            size="small"
            @click="nextPage"
          >
            下一页
          </Button>
        </Space>
      </div>
    </Card>
  </div>
</template>
