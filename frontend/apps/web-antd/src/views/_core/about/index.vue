<script lang="ts" setup>
import { onMounted, ref } from 'vue';
import { About } from '@vben/common-ui';
import { Card, Col, Row, Statistic } from 'ant-design-vue';

import { requestClient } from '#/api/request';

defineOptions({ name: 'About' });

const runtime = ref<Record<string, any>>({});

onMounted(async () => {
  try {
    runtime.value = await requestClient.get('/runtime');
  } catch {
    // ignore
  }
});

function fmtUptime(sec: number) {
  const s = Math.floor(sec);
  const mm = Math.floor(s / 60);
  const hh = Math.floor(mm / 60);
  return hh > 0 ? `${hh}h ${mm % 60}m` : `${mm}m`;
}
</script>

<template>
  <div class="p-4">
    <About
      name="wzai webui"
      title="关于 wzai"
      description="wzai 是一套高性能 Go 机器人框架，内置 webui 管理面板，支持插件编译进主体和外部 .dll/.so 动态加载，提供统一的事件总线、配置热更新、缓存与文件管理。"
    />
    <Card title="运行时信息" class="mt-4">
      <Row :gutter="16">
        <Col :span="6">
          <Statistic title="运行时长" :value="fmtUptime(runtime.uptime_sec ?? 0)" />
        </Col>
        <Col :span="6">
          <Statistic title="WebUI 版本" :value="runtime.webui ?? '1.0.0'" />
        </Col>
        <Col :span="6">
          <Statistic title="框架" value="wzai (Go)" />
        </Col>
        <Col :span="6">
          <Statistic title="前端" value="Vben Admin 5" />
        </Col>
      </Row>
    </Card>
  </div>
</template>
