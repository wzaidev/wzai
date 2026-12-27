<script setup lang="ts">
import { onMounted, ref } from 'vue';
import { Button, Card, Col, message, Popconfirm, Row, Statistic, Table } from 'ant-design-vue';

import { requestClient } from '#/api/request';

const stats = ref<Record<string, number>>({});
const keys = ref<string[]>([]);
const loading = ref(false);

async function load() {
  loading.value = true;
  try {
    const [s, k] = await Promise.all([
      requestClient.get('/cache/stats'),
      requestClient.get('/cache/keys'),
    ]);
    stats.value = s;
    keys.value = k;
  } catch (e: any) {
    message.error(`加载失败: ${e?.message ?? e}`);
  } finally {
    loading.value = false;
  }
}

async function del(key: string) {
  try {
    await requestClient.delete(`/cache/${encodeURIComponent(key)}`);
    message.success('已删除');
    await load();
  } catch (e: any) {
    message.error(`删除失败: ${e?.message ?? e}`);
  }
}

onMounted(load);
</script>

<template>
  <div class="p-4">
    <Row :gutter="16">
      <Col :span="6"><Card><Statistic title="条目" :value="stats.items ?? 0" /></Card></Col>
      <Col :span="6"><Card><Statistic title="命中" :value="stats.hits ?? 0" /></Card></Col>
      <Col :span="6"><Card><Statistic title="未命中" :value="stats.misses ?? 0" /></Card></Col>
      <Col :span="6"><Card><Statistic title="驱逐" :value="stats.evicted ?? 0" /></Card></Col>
    </Row>

    <Card title="缓存键" class="mt-4">
      <Table :data-source="keys.map((k) => ({ key: k }))" :loading="loading" :pagination="false" row-key="key">
        <template #columns>
          <Table.Column title="Key" data-index="key" />
          <Table.Column title="操作">
            <template #default="{ record }">
              <Popconfirm title="确定删除?" @confirm="del(record.key)">
                <Button size="small" danger>删除</Button>
              </Popconfirm>
            </template>
          </Table.Column>
        </template>
      </Table>
    </Card>
  </div>
</template>
