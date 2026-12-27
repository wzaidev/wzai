<script setup lang="ts">
import { onMounted, ref } from 'vue';
import { Card, Col, message, Row, Statistic, Table } from 'ant-design-vue';

import { requestClient } from '#/api/request';

const stats = ref<Record<string, any>>({});
const loading = ref(false);

async function load() {
  loading.value = true;
  try {
    stats.value = await requestClient.get('/bus/stats');
  } catch (e: any) {
    message.error(`加载失败: ${e?.message ?? e}`);
  } finally {
    loading.value = false;
  }
}

const routeRows = ref<Array<{ route: string; count: number }>>([]);
function buildRows() {
  const r = stats.value?.routes ?? {};
  routeRows.value = Object.entries(r).map(([route, count]) => ({ route, count: count as number }));
}

onMounted(async () => {
  await load();
  buildRows();
});
</script>

<template>
  <div class="p-4">
    <Row :gutter="16" class="mb-4">
      <Col :span="8"><Card><Statistic title="路由数" :value="stats.routeCount ?? 0" /></Card></Col>
      <Col :span="8"><Card><Statistic title="处理器总数" :value="stats.handlerCount ?? 0" /></Card></Col>
      <Col :span="8"><Card><Statistic title="缓存条目" :value="0" /></Card></Col>
    </Row>

    <Card title="事件路由" :loading="loading">
      <Table :data-source="routeRows" :pagination="{ pageSize: 20 }" row-key="route" size="small">
        <template #columns>
          <Table.Column title="路由" data-index="route" />
          <Table.Column title="处理器数" data-index="count" />
        </template>
      </Table>
    </Card>
  </div>
</template>
