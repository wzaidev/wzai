<script setup lang="ts">
import type { AdapterDetail, AdapterField } from '#/api/adapter';

import { onMounted, ref } from 'vue';
import {
  Button,
  Card,
  Form,
  FormItem,
  Input,
  InputNumber,
  InputPassword,
  message,
  Modal,
  Popconfirm,
  Select,
  Switch,
  Table,
  Tag,
  Textarea,
} from 'ant-design-vue';

import {
  getAdapterConfig,
  listAdaptersDetailed,
  updateAdapterConfig,
} from '#/api/adapter';

const adapters = ref<AdapterDetail[]>([]);
const loading = ref(false);

async function load() {
  loading.value = true;
  try {
    adapters.value = await listAdaptersDetailed();
  } catch (error: any) {
    message.error(`加载失败: ${error?.message ?? error}`);
  } finally {
    loading.value = false;
  }
}

onMounted(load);

// ---------- config modal ----------
const modalOpen = ref(false);
const current = ref<AdapterDetail | null>(null);
const adapterForm = ref<Record<string, any>>({});
const instances = ref<Record<string, any>[]>([]);
const saving = ref(false);

function noInstances(a: AdapterDetail) {
  return !!(a.schema && !a.schema.instance_fields?.length);
}

async function openConfig(a: AdapterDetail) {
  current.value = a;
  let cfg: Record<string, any> = {};
  try {
    cfg = await getAdapterConfig(a.name);
  } catch {
    // empty
  }
  adapterForm.value = {};
  for (const f of a.schema?.adapter_fields ?? []) {
    adapterForm.value[f.key] = cfg[f.key] ?? f.default;
  }
  const raw = Array.isArray(cfg.instances) ? cfg.instances : [];
  instances.value = raw.map((inst: any) => {
    const row: Record<string, any> = {};
    for (const f of a.schema?.instance_fields ?? []) {
      row[f.key] = inst[f.key] ?? f.default;
    }
    return row;
  });
  if (instances.value.length === 0 && !noInstances(a)) {
    addInstance();
  }
  modalOpen.value = true;
}

function addInstance() {
  const schema = current.value?.schema;
  const row: Record<string, any> = { ...(schema?.instance_default ?? {}) };
  for (const f of schema?.instance_fields ?? []) {
    if (row[f.key] === undefined && f.default !== undefined) {
      row[f.key] = f.default;
    }
  }
  instances.value.push(row);
}

function removeInstance(i: number) {
  instances.value.splice(i, 1);
}

function validate(): string | null {
  const schema = current.value?.schema;
  if (!schema) return null;
  for (const f of schema.adapter_fields ?? []) {
    if (f.required && isEmpty(adapterForm.value[f.key])) return `请填写「${f.label}」`;
  }
  if (!noInstances(current.value!) && (schema.instance_fields?.length ?? 0) > 0) {
    if (instances.value.length === 0) return '至少需要一个实例';
    for (const [i, inst] of instances.value.entries()) {
      for (const f of schema.instance_fields!) {
        if (f.required && isEmpty(inst[f.key])) return `实例 ${i + 1}: 请填写「${f.label}」`;
      }
    }
  }
  return null;
}

function isEmpty(v: any) {
  return v === undefined || v === null || v === '';
}

async function save() {
  const err = validate();
  if (err) {
    message.warning(err);
    return;
  }
  saving.value = true;
  try {
    const payload: Record<string, any> = { ...adapterForm.value };
    if (!noInstances(current.value!) && (current.value?.schema?.instance_fields?.length ?? 0) > 0) {
      payload.instances = instances.value;
    }
    await updateAdapterConfig(current.value!.name, payload);
    message.success('已保存并热重启适配器');
    modalOpen.value = false;
    await load();
  } catch (error: any) {
    message.error(`保存失败: ${error?.message ?? error}`);
  } finally {
    saving.value = false;
  }
}

async function disable(a: AdapterDetail) {
  try {
    await updateAdapterConfig(a.name, {});
    message.success(`已停用 ${a.name}`);
    await load();
  } catch (error: any) {
    message.error(`停用失败: ${error?.message ?? error}`);
  }
}
</script>

<template>
  <div class="p-4">
    <Card title="适配器" :loading="loading">
      <template #extra>
        <Button size="small" @click="load">刷新</Button>
      </template>
      <Table :data-source="adapters" :loading="loading" :pagination="false" row-key="name">
        <template #columns>
          <Table.Column title="名称" data-index="name" />
          <Table.Column title="版本" data-index="version" />
          <Table.Column title="状态" data-index="running">
            <template #default="{ record }">
              <Tag :color="record.running ? 'green' : 'default'">
                {{ record.running ? '运行中' : '未启用' }}
              </Tag>
            </template>
          </Table.Column>
          <Table.Column title="实例">
            <template #default="{ record }">
              <template v-if="record.instances?.length">
                <Tag
                  v-for="(inst, i) in record.instances"
                  :key="i"
                  :color="inst.online ? 'green' : 'orange'"
                  class="mb-1"
                >
                  {{ inst.name || inst.url || inst.bot_id || `实例 ${i + 1}` }}
                </Tag>
              </template>
              <span v-else class="text-gray-400">—</span>
            </template>
          </Table.Column>
          <Table.Column title="操作" :width="220">
            <template #default="{ record }">
              <Button size="small" type="link" @click="openConfig(record)">配置</Button>
              <Popconfirm
                v-if="record.running"
                title="保存空配置并停止该适配器？"
                @confirm="disable(record)"
              >
                <Button size="small" type="link" danger>停用</Button>
              </Popconfirm>
            </template>
          </Table.Column>
        </template>
      </Table>
    </Card>

    <Modal
      v-model:open="modalOpen"
      :title="`配置适配器 — ${current?.name}`"
      :confirm-loading="saving"
      width="720px"
      @ok="save"
    >
      <template v-if="current">
        <Form v-if="current.schema" layout="vertical">
          <!-- adapter-level fields -->
          <FormItem
            v-for="f in current.schema.adapter_fields ?? []"
            :key="f.key"
            :label="f.label"
            :required="f.required"
            :extra="f.description"
          >
            <Switch v-if="f.type === 'switch'" v-model:checked="adapterForm[f.key]" />
            <InputNumber v-else-if="f.type === 'number'" v-model:value="adapterForm[f.key]" class="w-full" />
            <InputPassword v-else-if="f.type === 'secret'" v-model:value="adapterForm[f.key]" :placeholder="f.placeholder ?? '(留空保持不变)'" />
            <Select v-else-if="f.type === 'select'" v-model:value="adapterForm[f.key]" :options="(f.options ?? []).map((o: string) => ({ value: o, label: o }))" />
            <Textarea v-else-if="f.type === 'textarea'" v-model:value="adapterForm[f.key]" :rows="4" :placeholder="f.placeholder" />
            <Input v-else v-model:value="adapterForm[f.key]" :placeholder="f.placeholder" />
          </FormItem>

          <!-- instances -->
          <template v-if="(current.schema.instance_fields?.length ?? 0) > 0">
            <div class="mb-2 mt-4 flex items-center justify-between">
              <span class="font-medium">实例列表</span>
              <Button size="small" @click="addInstance">+ 添加实例</Button>
            </div>
            <Card v-for="(inst, i) in instances" :key="i" size="small" class="mb-3" :title="`实例 ${i + 1}`">
              <template #extra>
                <Button size="small" type="link" danger @click="removeInstance(i)">删除</Button>
              </template>
              <Form layout="vertical">
                <FormItem
                  v-for="f in current?.schema?.instance_fields ?? []"
                  :key="f.key"
                  :label="f.label"
                  :required="f.required"
                  :extra="f.description"
                >
                  <Switch v-if="f.type === 'switch'" v-model:checked="inst[f.key]" />
                  <InputNumber v-else-if="f.type === 'number'" v-model:value="inst[f.key]" class="w-full" />
                  <InputPassword v-else-if="f.type === 'secret'" v-model:value="inst[f.key]" :placeholder="f.placeholder ?? '(留空保持不变)'" />
                  <Select v-else-if="f.type === 'select'" v-model:value="inst[f.key]" :options="(f.options ?? []).map((o: string) => ({ value: o, label: o }))" />
                  <Textarea v-else-if="f.type === 'textarea'" v-model:value="inst[f.key]" :rows="3" :placeholder="f.placeholder" />
                  <Input v-else v-model:value="inst[f.key]" :placeholder="f.placeholder" />
                </FormItem>
              </Form>
            </Card>
          </template>
          <p v-else class="text-gray-400">该适配器没有实例配置，保存（启用）或停用即可。</p>
        </Form>
        <p v-else class="text-gray-500">该适配器未声明配置 schema，无法通过 WebUI 编辑。</p>
      </template>
    </Modal>
  </div>
</template>
