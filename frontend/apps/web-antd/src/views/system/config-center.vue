<script setup lang="ts">
import { computed, onMounted, ref } from 'vue';
import { Button, Card, Empty, Input, message, Modal, Table, Tag } from 'ant-design-vue';
import { useRouter } from 'vue-router';

import { requestClient } from '#/api/request';

interface PluginConfigs {
  plugin: string;
  configs: string[];
}
interface PluginInfo {
  name: string;
  version: string;
  description: string;
  external: boolean;
}

const router = useRouter();
const loading = ref(false);
const configs = ref<PluginConfigs[]>([]);
const plugins = ref<PluginInfo[]>([]);
const search = ref('');
const showCreate = ref(false);
const newPlugin = ref('');
const newName = ref('');
const creating = ref(false);

async function load() {
  loading.value = true;
  try {
    const [cfgs, pl] = await Promise.all([
      requestClient.get('/plugins/configs'),
      requestClient.get('/plugins'),
    ]);
    configs.value = cfgs ?? [];
    plugins.value = pl ?? [];
  } catch (e: any) {
    message.error(`加载失败: ${e?.message ?? e}`);
  } finally {
    loading.value = false;
  }
}

onMounted(load);

const rows = computed(() => {
  const q = search.value.trim().toLowerCase();
  const out: Array<{ key: string; plugin: string; name: string; registered: boolean }> = [];
  for (const c of configs.value) {
    for (const name of c.configs) {
      if (q && !`${c.plugin}/${name}`.toLowerCase().includes(q)) continue;
      out.push({ key: `${c.plugin}/${name}`, plugin: c.plugin, name, registered: true });
    }
  }
  return out;
});

/** Plugins that have no config file yet — offer a one-click create. */
const pluginsWithoutConfig = computed(() => {
  const have = new Set(configs.value.map((c) => c.plugin));
  return plugins.value.filter((p) => !have.has(p.name));
});

function open(plugin: string, name: string) {
  router.push(`/plugins/config/${plugin}/${name}`);
}

function openCreate(plugin = '') {
  newPlugin.value = plugin;
  newName.value = '';
  showCreate.value = true;
}

async function create() {
  if (!newPlugin.value || !newName.value) {
    message.warning('插件名与配置名都不能为空');
    return;
  }
  creating.value = true;
  try {
    await requestClient.post(`/config/${newPlugin.value}/${newName.value}/register`, {
      defaults: {},
    });
    message.success('已创建');
    showCreate.value = false;
    await load();
    open(newPlugin.value, newName.value);
  } catch (e: any) {
    message.error(`创建失败: ${e?.message ?? e}`);
  } finally {
    creating.value = false;
  }
}

const columns = [
  { title: '插件', dataIndex: 'plugin', key: 'plugin', width: 200 },
  { title: '配置', dataIndex: 'name', key: 'name', width: 200 },
  { title: '状态', key: 'state', width: 120 },
  { title: '操作', key: 'actions', width: 160 },
];
</script>

<template>
  <div class="p-4">
    <Card title="插件配置">
      <template #extra>
        <Button type="primary" @click="openCreate()">新建配置</Button>
      </template>

      <div class="mb-3 max-w-xs">
        <Input v-model:value="search" placeholder="搜索 插件/配置 名" allow-clear />
      </div>

      <Table :data-source="rows" :columns="columns" :loading="loading" size="small" row-key="key">
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'plugin'">
            <Tag color="blue">{{ record.plugin }}</Tag>
          </template>
          <template v-else-if="column.key === 'state'">
            <Tag color="green">已注册</Tag>
          </template>
          <template v-else-if="column.key === 'actions'">
            <Button type="link" size="small" @click="open(record.plugin, record.name)">
              编辑
            </Button>
          </template>
        </template>
        <template #empty>
          <Empty description="暂无已注册的插件配置" />
        </template>
      </Table>
    </Card>

    <Card v-if="pluginsWithoutConfig.length" class="mt-4" size="small" title="还没有配置文件的插件">
      <div class="flex flex-wrap gap-2">
        <Button
          v-for="p in pluginsWithoutConfig"
          :key="p.name"
          size="small"
          @click="openCreate(p.name)"
        >
          + {{ p.name }}
        </Button>
      </div>
    </Card>

    <Modal
      v-model:open="showCreate"
      title="新建插件配置"
      :confirm-loading="creating"
      @ok="create"
    >
      <div class="mb-2">
        <Input v-model:value="newPlugin" placeholder="插件名（如 chat）" />
      </div>
      <Input v-model:value="newName" placeholder="配置名（如 base / settings）" />
    </Modal>
  </div>
</template>
