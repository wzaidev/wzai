<script setup lang="ts">
import { onMounted, ref } from 'vue';
import { Card, List, Tag, Empty, message } from 'ant-design-vue';
import { useRouter } from 'vue-router';

import { requestClient } from '#/api/request';

interface PluginPage {
  plugin: string;
  title: string;
  path: string;
  icon?: string;
  desc?: string;
  configNames?: string[];
}

const router = useRouter();
const loading = ref(false);
const plugins = ref<PluginPage[]>([]);

onMounted(async () => {
  loading.value = true;
  try {
    plugins.value = await requestClient.get('/plugins/pages');
  } catch (e: any) {
    message.error(`加载插件列表失败: ${e?.message ?? e}`);
  } finally {
    loading.value = false;
  }
});

function openConfig(p: PluginPage, name: string) {
  router.push(`/plugins/config/${p.plugin}/${name}`);
}
</script>

<template>
  <div class="p-4">
    <Card title="插件">
      <List :loading="loading" :data-source="plugins" :grid="{ gutter: 16, column: 3 }">
        <template #renderItem="{ item }">
          <List.Item>
            <Card :title="item.title" size="small">
              <p class="text-gray-500">{{ item.desc || item.plugin }}</p>
              <div class="mt-2">
                <Tag
                  v-for="name in item.configNames ?? []"
                  :key="name"
                  color="blue"
                  class="cursor-pointer"
                  @click="openConfig(item, name)"
                >
                  ⚙ {{ name }}
                </Tag>
              </div>
            </Card>
          </List.Item>
        </template>
        <template #empty><Empty description="暂无插件" /></template>
      </List>
    </Card>
  </div>
</template>
