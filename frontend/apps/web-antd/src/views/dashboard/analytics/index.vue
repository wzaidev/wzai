<script lang="ts" setup>
import type { AnalysisOverviewItem } from '@vben/common-ui';
import type { TabOption } from '@vben/types';

import { onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';

import {
  AnalysisChartCard,
  AnalysisChartsTabs,
  AnalysisOverview,
} from '@vben/common-ui';
import { SvgBellIcon, SvgCakeIcon, SvgCardIcon, SvgDownloadIcon } from '@vben/icons';
import { Table, Tag } from 'ant-design-vue';

import { requestClient } from '#/api/request';

const router = useRouter();

const overviewItems = ref<AnalysisOverviewItem[]>([
  { icon: SvgCardIcon, title: '在线机器人', totalTitle: '已注册适配器', totalValue: 0, value: 0 },
  { icon: SvgCakeIcon, title: '已加载插件', totalTitle: '外部插件', totalValue: 0, value: 0 },
  { icon: SvgDownloadIcon, title: '事件路由', totalTitle: '处理器总数', totalValue: 0, value: 0 },
  { icon: SvgBellIcon, title: '缓存条目', totalTitle: '命中', totalValue: 0, value: 0 },
]);

const chartTabs: TabOption[] = [
  { label: '机器人', value: 'bots' },
  { label: '插件', value: 'plugins' },
];

const bots = ref<any[]>([]);
const plugins = ref<any[]>([]);
const cacheStats = ref<Record<string, any>>({});

onMounted(async () => {
  try {
    const [b, p, bu, cu] = await Promise.all([
      requestClient.get('/bots'),
      requestClient.get('/plugins'),
      requestClient.get('/bus/stats'),
      requestClient.get('/cache/stats'),
    ]);
    bots.value = b;
    plugins.value = p;
    cacheStats.value = cu;

    overviewItems.value = [
      {
        icon: SvgCardIcon,
        title: '在线机器人',
        totalTitle: '已注册适配器',
        totalValue: (b as any[]).length,
        value: (b as any[]).filter((x) => x.online).length,
      },
      {
        icon: SvgCakeIcon,
        title: '已加载插件',
        totalTitle: '外部插件',
        totalValue: (p as any[]).length,
        value: (p as any[]).filter((x) => x.external).length,
      },
      {
        icon: SvgDownloadIcon,
        title: '事件路由',
        totalTitle: '处理器总数',
        totalValue: bu.handlerCount ?? 0,
        value: bu.routeCount ?? 0,
      },
      {
        icon: SvgBellIcon,
        title: '缓存条目',
        totalTitle: '命中',
        totalValue: cu.hits ?? 0,
        value: cu.items ?? 0,
      },
    ];
  } catch (e) {
    console.error('analytics load failed', e);
  }
});
</script>

<template>
  <div class="p-5">
    <AnalysisOverview :items="overviewItems" />
    <AnalysisChartsTabs :tabs="chartTabs" class="mt-5">
      <template #bots>
        <Table :data-source="bots" :pagination="false" size="small" row-key="id">
          <template #columns>
            <Table.Column title="ID" data-index="id" />
            <Table.Column title="适配器" data-index="adapter" />
            <Table.Column title="昵称" data-index="nickname" />
            <Table.Column title="状态">
              <template #default="{ record }">
                <Tag :color="record.online ? 'green' : 'red'">{{ record.online ? '在线' : '离线' }}</Tag>
              </template>
            </Table.Column>
          </template>
        </Table>
      </template>
      <template #plugins>
        <Table :data-source="plugins" :pagination="false" size="small" row-key="name">
          <template #columns>
            <Table.Column title="名称" data-index="name" />
            <Table.Column title="版本" data-index="version" />
            <Table.Column title="类型">
              <template #default="{ record }">
                <Tag :color="record.external ? 'orange' : 'blue'">{{ record.external ? '外部' : '内置' }}</Tag>
              </template>
            </Table.Column>
            <Table.Column title="优先级" data-index="priority" />
          </template>
        </Table>
      </template>
    </AnalysisChartsTabs>

    <div class="mt-5 w-full md:flex">
      <AnalysisChartCard class="mt-5 md:mt-0 md:mr-4 md:w-1/3" title="缓存统计">
        <pre class="text-xs">{{ JSON.stringify(cacheStats, null, 2) }}</pre>
      </AnalysisChartCard>
      <AnalysisChartCard class="mt-5 md:mt-0 md:mr-4 md:w-1/3" title="快捷入口">
        <div class="flex flex-col gap-2">
          <a class="cursor-pointer text-blue-500" @click="router.push('/system/overview')">运行概览</a>
          <a class="cursor-pointer text-blue-500" @click="router.push('/system/plugins')">插件管理</a>
          <a class="cursor-pointer text-blue-500" @click="router.push('/control/models')">模型与供应商</a>
          <a class="cursor-pointer text-blue-500" @click="router.push('/system/logs')">日志</a>
        </div>
      </AnalysisChartCard>
      <AnalysisChartCard class="mt-5 md:mt-0 md:w-1/3" title="系统">
        <div class="text-sm text-gray-500">
          <p>wzai webui 内置管理面板</p>
          <p>Token 通过机器人私聊推送</p>
          <p>支持插件配置热更新</p>
        </div>
      </AnalysisChartCard>
    </div>
  </div>
</template>
