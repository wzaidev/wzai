<script lang="ts" setup>
import type {
  WorkbenchProjectItem,
  WorkbenchQuickNavItem,
  WorkbenchTodoItem,
  WorkbenchTrendItem,
} from '@vben/common-ui';

import { onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';

import {
  WorkbenchHeader,
  WorkbenchProject,
  WorkbenchQuickNav,
  WorkbenchTodo,
  WorkbenchTrends,
} from '@vben/common-ui';
import { preferences } from '@vben/preferences';
import { useUserStore } from '@vben/stores';

import { requestClient } from '#/api/request';

const userStore = useUserStore();
const router = useRouter();

const projectItems = ref<WorkbenchProjectItem[]>([]);
const trendItems = ref<WorkbenchTrendItem[]>([]);
const todoItems = ref<WorkbenchTodoItem[]>([]);

const quickNavItems: WorkbenchQuickNavItem[] = [
  { color: '#1fdaca', icon: 'ion:home-outline', title: '运行概览', url: '/system/overview' },
  { color: '#bf0c2c', icon: 'ion:grid-outline', title: '插件管理', url: '/system/plugins' },
  { color: '#e18525', icon: 'ion:layers-outline', title: '适配器', url: '/system/adapters' },
  { color: '#3fb27f', icon: 'ion:settings-outline', title: '配置中心', url: '/system/config' },
  { color: '#4daf1bc9', icon: 'ion:key-outline', title: '缓存', url: '/system/cache' },
  { color: '#00d8ff', icon: 'ion:bar-chart-outline', title: '日志', url: '/system/logs' },
];

function navTo(item: WorkbenchQuickNavItem | WorkbenchProjectItem | WorkbenchTodoItem) {
  if (item.url?.startsWith('/')) {
    router.push(item.url);
  }
}

function fmt(n: number) {
  const s = Math.floor(n);
  const mm = Math.floor(s / 60);
  const hh = Math.floor(mm / 60);
  if (hh > 0) return `${hh}h ${mm % 60}m`;
  if (mm > 0) return `${mm}m`;
  return `${s}s`;
}

onMounted(async () => {
  try {
    const [plugins, bots, runtime] = await Promise.all([
      requestClient.get('/plugins'),
      requestClient.get('/bots'),
      requestClient.get('/runtime'),
    ]);

    const safePlugins = Array.isArray(plugins) ? plugins : [];
    const safeBots = Array.isArray(bots) ? bots : [];

    projectItems.value = safePlugins.map((p: any) => ({
      color: p.external ? '#f59e0b' : '#3b82f6',
      content: p.description || `${p.name}@${p.version}`,
      date: '',
      group: p.external ? '外部' : '内置',
      icon: 'lucide:puzzle',
      title: p.name,
      url: '/plugins/' + p.name,
    }));

    const uptimeSec = (runtime?.uptime_sec ?? 0) as number;

    trendItems.value = [
      {
        avatar: 'lucide:bot',
        content: `在线机器人 ${safeBots.length} 个`,
        date: '',
        title: '机器人状态',
      },
      {
        avatar: 'lucide:bolt',
        content: `运行 ${Math.floor(uptimeSec / 60)} 分钟`,
        date: '',
        title: '运行时长',
      },
      {
        avatar: 'lucide:layers',
        content: `${safePlugins.length} 个插件已加载`,
        date: '',
        title: '插件',
      },
    ];

    todoItems.value = [
      {
        title: '配置 AI provider',
        content: '在 AI 服务里添加一个 OpenAI 兼容 provider 并绑定 main 角色',
        completed: safePlugins.some((p) => p.name === 'chat'),
        date: '',
        url: '/system/ai',
      },
      {
        title: '启用外部插件',
        content: '把 .dll/.so 放入 plugins_ext/ 即可热加载',
        completed: safePlugins.some((p) => p.external),
        date: '',
        url: '/system/plugins',
      },
    ];
  } catch (e) {
    console.error('workspace load failed', e);
  }
});
</script>

<template>
  <div class="p-5">
    <WorkbenchHeader
      :avatar="userStore.userInfo?.avatar || preferences.app.defaultAvatar"
      :title="`wzai 机器人框架`"
      description="系统概览与快捷操作"
    />

    <div class="lg:flex">
      <div class="w-full lg:w-2/3 lg:mr-4">
        <WorkbenchProject :items="projectItems" title="插件" @click="navTo" />
        <WorkbenchTrends :items="trendItems" class="mt-5" title="运行状态" />
      </div>
      <div class="mt-5 w-full lg:mt-0 lg:w-1/3">
        <WorkbenchQuickNav
          :items="quickNavItems"
          title="快捷操作"
          @click="navTo"
        />
        <WorkbenchTodo :items="todoItems" class="mt-5" title="建议项" @click="navTo" />
      </div>
    </div>
  </div>
</template>

