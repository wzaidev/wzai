<script setup lang="ts">
import { onMounted, ref } from 'vue';
import { Button, Card, message, Popconfirm, Table, Tag } from 'ant-design-vue';

import { requestClient } from '#/api/request';

interface FileEntry {
  id: string;
  path: string;
  size: number;
  mime?: string;
  owner?: string;
  created: string;
  expires?: string;
}

const files = ref<FileEntry[]>([]);
const loading = ref(false);

async function load() {
  loading.value = true;
  try {
    files.value = await requestClient.get('/files/list');
  } catch (e: any) {
    message.error(`加载失败: ${e?.message ?? e}`);
  } finally {
    loading.value = false;
  }
}

async function del(id: string) {
  try {
    await requestClient.delete(`/files/${id}`);
    message.success('已删除');
    await load();
  } catch (e: any) {
    message.error(`删除失败: ${e?.message ?? e}`);
  }
}

function fmtSize(n: number) {
  if (n < 1024) return `${n} B`;
  if (n < 1024 * 1024) return `${(n / 1024).toFixed(1)} KB`;
  return `${(n / 1024 / 1024).toFixed(1)} MB`;
}

onMounted(load);
</script>

<template>
  <div class="p-4">
    <Card title="文件管理">
      <Table :data-source="files" :loading="loading" :pagination="false" row-key="id">
        <template #columns>
          <Table.Column title="路径" data-index="path" />
          <Table.Column title="大小" data-index="size">
            <template #default="{ record }">{{ fmtSize(record.size) }}</template>
          </Table.Column>
          <Table.Column title="所属" data-index="owner">
            <template #default="{ record }">
              <Tag>{{ record.owner || 'core' }}</Tag>
            </template>
          </Table.Column>
          <Table.Column title="创建时间" data-index="created" />
          <Table.Column title="操作">
            <template #default="{ record }">
              <Popconfirm title="确定删除?" @confirm="del(record.id)">
                <Button size="small" danger>删除</Button>
              </Popconfirm>
            </template>
          </Table.Column>
        </template>
      </Table>
    </Card>
  </div>
</template>
