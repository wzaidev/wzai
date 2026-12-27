<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref } from 'vue';
import { Card, Col, Row, Statistic, Table, Tag, message } from 'ant-design-vue';

import { requestClient } from '#/api/request';

interface BotInfo {
  id: string;
  adapter: string;
  nickname: string;
  online: boolean;
}
interface PluginInfo {
  name: string;
  version: string;
  description: string;
  external: boolean;
  priority: number;
}
interface AdapterDetail {
  name: string;
  running: boolean;
  instances?: Array<{
    name?: string;
    bot_id?: string;
    nickname?: string;
    protocol?: string;
    url?: string;
    online?: boolean;
  }>;
}

const loading = ref(false);
const uptime = ref(0);
const bots = ref<BotInfo[]>([]);
const plugins = ref<PluginInfo[]>([]);
const adapters = ref<AdapterDetail[]>([]);
const bus = ref<Record<string, any>>({});
const ai = ref<Record<string, any> | null>(null);
let timer: ReturnType<typeof setInterval> | null = null;

async function load() {
  try {
    const data = await requestClient.get('/overview');
    uptime.value = data.uptime_sec ?? 0;
    bots.value = data.bots ?? [];
    plugins.value = data.plugins ?? [];
    adapters.value = data.adapters ?? [];
    bus.value = data.bus ?? {};
    ai.value = data.ai ?? null;
  } catch (e: any) {
    // Only surface on first load; silent on background refresh.
    if (!uptime.value) message.error(`加载概览失败: ${e?.message ?? e}`);
  }
}

onMounted(async () => {
  loading.value = true;
  await load();
  loading.value = false;
  timer = setInterval(load, 15_000);
});
onUnmounted(() => {
  if (timer) clearInterval(timer);
});

function formatUptime(sec: any) {
  const s = Number(sec);
  if (!Number.isFinite(s)) return '0m';
  const d = Math.floor(s / 86_400);
  const h = Math.floor((s % 86_400) / 3600);
  const m = Math.floor((s % 3600) / 60);
  return d > 0 ? `${d}d ${h}h ${m}m` : h > 0 ? `${h}h ${m}m` : `${m}m`;
}

const onlineBots = computed(() => bots.value.filter((b) => b.online).length);
const busRoutes = computed(() => (bus.value?.routeCount as number) ?? 0);
const busHandlers = computed(() => (bus.value?.handlerCount as number) ?? 0);
const busCommands = computed(() => (bus.value?.commands as number) ?? 0);
</script>

<template>
  <div class="p-4">
    <Row :gutter="16">
      <Col :span="6">
        <Card :loading="loading"><Statistic title="运行时长" :value="formatUptime(uptime)" /></Card>
      </Col>
      <Col :span="6">
        <Card :loading="loading">
          <Statistic title="在线机器人" :value="`${onlineBots} / ${bots.length}`" />
        </Card>
      </Col>
      <Col :span="6">
        <Card :loading="loading"><Statistic title="已加载插件" :value="plugins.length" /></Card>
      </Col>
      <Col :span="6">
        <Card :loading="loading">
          <Statistic title="路由 / 处理器 / 命令" :value="`${busRoutes} / ${busHandlers} / ${busCommands}`" />
        </Card>
      </Col>
    </Row>

    <Card title="机器人" class="mt-4" size="small">
      <Table :data-source="bots" :pagination="false" size="small" row-key="id">
        <template #columns>
          <Table.Column title="ID" data-index="id" />
          <Table.Column title="适配器" data-index="adapter" />
          <Table.Column title="昵称" data-index="nickname" />
          <Table.Column title="状态" data-index="online">
            <template #default="{ record }">
              <Tag :color="record.online ? 'green' : 'red'">{{ record.online ? '在线' : '离线' }}</Tag>
            </template>
          </Table.Column>
        </template>
      </Table>
    </Card>

    <Card title="适配器实例" class="mt-4" size="small">
      <Table :data-source="adapters" :pagination="false" size="small" row-key="name">
        <template #columns>
          <Table.Column title="适配器" data-index="name" />
          <Table.Column title="状态" key="running" data-index="running">
            <template #default="{ record }">
              <Tag :color="record.running ? 'green' : 'default'">
                {{ record.running ? '运行中' : '已停止' }}
              </Tag>
            </template>
          </Table.Column>
          <Table.Column title="实例">
            <template #default="{ record }">
              <span v-if="!record.instances?.length" class="text-gray-400">—</span>
              <Tag
                v-for="inst in record.instances ?? []"
                :key="inst.name"
                :color="inst.online ? 'green' : 'red'"
                class="mr-1"
              >
                {{ inst.name || inst.bot_id }}{{ inst.protocol ? ` (${inst.protocol})` : '' }}
              </Tag>
            </template>
          </Table.Column>
        </template>
      </Table>
    </Card>

    <Card title="插件" class="mt-4" size="small">
      <Table :data-source="plugins" :pagination="false" size="small" row-key="name">
        <template #columns>
          <Table.Column title="名称" data-index="name" />
          <Table.Column title="版本" data-index="version" />
          <Table.Column title="优先级" data-index="priority" />
          <Table.Column title="类型">
            <template #default="{ record }">
              <Tag :color="record.external ? 'orange' : 'blue'">{{ record.external ? '外部' : '内置' }}</Tag>
            </template>
          </Table.Column>
          <Table.Column title="描述" data-index="description" ellipsis />
        </template>
      </Table>
    </Card>

    <Card v-if="ai" title="AI 用量（今日）" class="mt-4" size="small">
      <pre class="max-h-40 overflow-auto text-xs whitespace-pre-wrap">{{ JSON.stringify(ai, null, 2) }}</pre>
    </Card>
  </div>
</template>
