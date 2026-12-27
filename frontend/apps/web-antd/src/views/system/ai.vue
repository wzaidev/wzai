<script setup lang="ts">
import { onMounted, ref } from 'vue';
import {
  Button,
  Card,
  Form,
  FormItem,
  Input,
  message,
  Modal,
  Popconfirm,
  Select,
  Table,
  Tag,
} from 'ant-design-vue';

import { requestClient } from '#/api/request';

interface AIInstance {
  id: string;
  provider: string;
  model: string;
  baseURL?: string;
  hasKey?: boolean;
  thinking?: string;
}

interface RoleBinding {
  role: string;
  instanceID: string;
}

const instances = ref<AIInstance[]>([]);
const roles = ref<RoleBinding[]>([]);
const usage = ref<Record<string, any>>({});
const loading = ref(false);
const createOpen = ref(false);
const newInst = ref<Partial<AIInstance> & { apiKey?: string }>({});
const roleAssign = ref<RoleBinding>({ role: 'main', instanceID: '' });

async function load() {
  loading.value = true;
  try {
    const [i, u] = await Promise.all([
      requestClient.get('/ai/instances'),
      requestClient.get('/ai/usage'),
    ]);
    instances.value = i;
    usage.value = u;
  } catch (e: any) {
    message.error(`加载失败: ${e?.message ?? e}`);
  } finally {
    loading.value = false;
  }
}

async function saveInst() {
  try {
    await requestClient.post('/ai/instances', newInst.value);
    message.success('实例已保存');
    createOpen.value = false;
    newInst.value = {};
    await load();
  } catch (e: any) {
    message.error(`保存失败: ${e?.message ?? e}`);
  }
}

async function removeInst(id: string) {
  try {
    await requestClient.delete(`/ai/instances/${encodeURIComponent(id)}`);
    message.success('已删除');
    await load();
  } catch (e: any) {
    message.error(`删除失败: ${e?.message ?? e}`);
  }
}

async function bindRole() {
  try {
    await requestClient.post('/ai/roles', roleAssign.value);
    message.success(`已绑定 ${roleAssign.value.role} → ${roleAssign.value.instanceID}`);
  } catch (e: any) {
    message.error(`绑定失败: ${e?.message ?? e}`);
  }
}

onMounted(load);
</script>

<template>
  <div class="p-4">
    <Card title="AI 服务">
      <template #extra>
        <Button type="primary" @click="createOpen = true">新建实例</Button>
      </template>

      <Table :data-source="instances" :loading="loading" :pagination="false" row-key="id">
        <template #columns>
          <Table.Column title="ID" data-index="id" />
          <Table.Column title="Provider" data-index="provider" />
          <Table.Column title="Model" data-index="model" />
          <Table.Column title="BaseURL" data-index="baseURL" />
          <Table.Column title="密钥" data-index="hasKey">
            <template #default="{ record }">
              <Tag :color="record.hasKey ? 'green' : 'red'">{{ record.hasKey ? '已设置' : '未设置' }}</Tag>
            </template>
          </Table.Column>
          <Table.Column title="操作">
            <template #default="{ record }">
              <Popconfirm title="确定删除?" @confirm="removeInst(record.id)">
                <Button size="small" danger>删除</Button>
              </Popconfirm>
            </template>
          </Table.Column>
        </template>
      </Table>

      <div class="mt-4">
        <h3 class="mb-2 font-bold">角色绑定</h3>
        <div class="flex items-center gap-2">
          <Select v-model:value="roleAssign.role" class="w-32">
            <Select.Option value="main">main</Select.Option>
            <Select.Option value="working">working</Select.Option>
            <Select.Option value="vision">vision</Select.Option>
          </Select>
          <Select v-model:value="roleAssign.instanceID" class="w-64" placeholder="选择实例">
            <Select.Option v-for="i in instances" :key="i.id" :value="i.id">{{ i.id }}</Select.Option>
          </Select>
          <Button @click="bindRole">绑定</Button>
        </div>
      </div>

      <div class="mt-4">
        <h3 class="mb-2 font-bold">用量统计</h3>
        <pre class="text-xs bg-gray-50 p-2 rounded">{{ JSON.stringify(usage, null, 2) }}</pre>
      </div>
    </Card>

    <Modal v-model:open="createOpen" title="新建 AI 实例" @ok="saveInst">
      <Form layout="vertical">
        <FormItem label="ID (留空自动生成)">
          <Input v-model:value="newInst.id" placeholder="e.g. openai:gpt-4o" />
        </FormItem>
        <FormItem label="Provider" required>
          <Input v-model:value="newInst.provider" placeholder="openai" />
        </FormItem>
        <FormItem label="Model" required>
          <Input v-model:value="newInst.model" placeholder="gpt-4o-mini" />
        </FormItem>
        <FormItem label="BaseURL (可选)">
          <Input v-model:value="newInst.baseURL" placeholder="https://api.openai.com/v1" />
        </FormItem>
        <FormItem label="API Key (可选， 只写一次)">
          <Input v-model:value="newInst.apiKey" type="password" placeholder="sk-..." />
        </FormItem>
      </Form>
    </Modal>
  </div>
</template>
