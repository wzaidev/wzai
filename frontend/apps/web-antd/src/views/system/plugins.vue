<script setup lang="ts">
import { onMounted, ref } from 'vue';
import { Button, Card, message, Popconfirm, Table, Tag } from 'ant-design-vue';

import { requestClient } from '#/api/request';

interface PluginInfo {
  name: string;
  version: string;
  description: string;
  external: boolean;
  priority: number;
}

const loading = ref(false);
const plugins = ref<PluginInfo[]>([]);

async function load() {
  loading.value = true;
  try {
    plugins.value = await requestClient.get('/plugins');
  } catch (e: any) {
    message.error(`加载失败: ${e?.message ?? e}`);
  } finally {
    loading.value = false;
  }
}

async function reload(name: string) {
  try {
    await requestClient.post(`/plugins/${name}/reload`);
    message.success(`${name} 已重载`);
    await load();
  } catch (e: any) {
    message.error(`重载失败: ${e?.message ?? e}`);
  }
}

async function disable(name: string) {
  try {
    await requestClient.post(`/plugins/${name}/disable`);
    message.success(`${name} 已卸载`);
    await load();
  } catch (e: any) {
    message.error(`卸载失败: ${e?.message ?? e}`);
  }
}

onMounted(load);
</script>

<template>
  <div class="p-4">
    <Card title="插件管理">
      <Table :data-source="plugins" :loading="loading" :pagination="false" row-key="name">
        <template #columns>
          <Table.Column title="名称" data-index="name" />
          <Table.Column title="版本" data-index="version" />
          <Table.Column title="描述" data-index="description" />
          <Table.Column title="类型">
            <template #default="{ record }">
              <Tag :color="record.external ? 'orange' : 'blue'">{{ record.external ? '外部' : '内置' }}</Tag>
            </template>
          </Table.Column>
          <Table.Column title="优先级" data-index="priority" />
          <Table.Column title="操作">
            <template #default="{ record }">
              <Button v-if="record.external" size="small" class="mr-2" @click="reload(record.name)">重载</Button>
              <Popconfirm title="确定卸载该插件?" @confirm="disable(record.name)">
                <Button size="small" danger>卸载</Button>
              </Popconfirm>
            </template>
          </Table.Column>
        </template>
      </Table>
    </Card>
  </div>
</template>
