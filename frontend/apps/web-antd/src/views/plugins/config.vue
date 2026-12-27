<script setup lang="ts">
import { computed, onMounted, reactive, ref } from 'vue';
import {
  Button,
  Card,
  Form,
  FormItem,
  Input,
  InputNumber,
  InputPassword,
  message,
  Select,
  Switch,
  Textarea,
} from 'ant-design-vue';
import { useRoute } from 'vue-router';

import { requestClient } from '#/api/request';

interface ConfigField {
  key: string;
  label: string;
  type: string;
  description?: string;
  placeholder?: string;
  required?: boolean;
  defaultValue?: any;
  options?: string[];
  source?: string;
}
interface ConfigPage {
  plugin: string;
  title: string;
  fields: ConfigField[];
  markdown: string;
  fieldOrder: string[];
}

const route = useRoute();
const plugin = computed(() => String(route.params.plugin));
const name = computed(() => String(route.params.name));

const loading = ref(false);
const saving = ref(false);
const page = ref<ConfigPage | null>(null);
const formState = reactive<Record<string, any>>({});
const usingDeclarativeForm = ref(false);
onMounted(async () => {
  loading.value = true;
  try {
    // load existing config values
    const cfg = await requestClient.get(`/config/${plugin.value}/${name.value}`);
    Object.assign(formState, cfg);
  } catch {
    // fresh config, leave blank
  } finally {
    loading.value = false;
  }
  // try to load config.md (declarative form definition)
  try {
    page.value = await requestClient.get(`/plugins/${plugin.value}/config.md`);
    usingDeclarativeForm.value = true;
    // seed defaults when empty
    for (const f of page.value?.fields ?? []) {
      const path = fieldPath(f.key);
      if (getByPath(formState, path) === undefined && f.defaultValue !== undefined) {
        setByPath(formState, path, f.defaultValue);
      }
    }
  } catch {
    // fall back to generic JSON editor
    usingDeclarativeForm.value = false;
  }
});

/**
 * "base.enabled" -> "enabled"; deeper keys keep their sub-path.
 */
function fieldPath(key: string) {
  return key.split('.').slice(1).join('.');
}

// ---------- nested path helpers ----------
function getByPath(obj: any, path: string): any {
  return path.split('.').reduce((acc, k) => (acc == null ? undefined : acc[k]), obj);
}
function setByPath(obj: any, path: string, value: any) {
  const parts = path.split('.');
  let cur = obj;
  for (let i = 0; i < parts.length - 1; i++) {
    if (typeof cur[parts[i]] !== 'object' || cur[parts[i]] === null) {
      cur[parts[i]] = {};
    }
    cur = cur[parts[i]];
  }
  cur[parts[parts.length - 1]!] = value;
}

// ---------- search / visibility ----------
const searchKey = ref('');
const fields = computed(() => {
  const list = page.value?.fields ?? [];
  const q = searchKey.value.trim().toLowerCase();
  if (!q) return list;
  return list.filter(
    (f) =>
      f.key.toLowerCase().includes(q) ||
      f.label.toLowerCase().includes(q) ||
      (f.description ?? '').toLowerCase().includes(q),
  );
});
const markdownHtml = computed(() => page.value?.markdown ?? '');

// ---------- save with per-field validation errors ----------
async function save() {
  saving.value = true;
  try {
    await requestClient.post(`/config/${plugin.value}/${name.value}`, formState);
    message.success('已保存（热生效）');
  } catch (e: any) {
    const fields = e?.response?.data?.fields;
    if (fields && typeof fields === 'object') {
      message.error(Object.values(fields).join('；'));
    } else {
      message.error(`保存失败: ${e?.message ?? e}`);
    }
  } finally {
    saving.value = false;
  }
}

// ---------- array / json editing ----------
const jsonErrors = reactive<Record<string, string>>({});

function jsonValue(f: ConfigField): string {
  const v = getByPath(formState, fieldPath(f.key));
  if (v === undefined) return '';
  return typeof v === 'string' ? v : JSON.stringify(v, null, 2);
}
function onJsonChange(f: ConfigField, raw: string) {
  const p = fieldPath(f.key);
  if (!raw.trim()) {
    delete jsonErrors[f.key];
    setByPath(formState, p, f.type === 'array' ? [] : {});
    return;
  }
  try {
    const parsed = JSON.parse(raw);
    delete jsonErrors[f.key];
    setByPath(formState, p, parsed);
  } catch (err: any) {
    jsonErrors[f.key] = `JSON 无效: ${err?.message ?? err}`;
  }
}

/** Resolve the Textarea event into its string value (Vue wraps it). */
function eventValue(e: any): string {
  const target = e?.target ?? e;
  return typeof target?.value === 'string' ? target.value : '';
}

function onJsonFieldChange(f: ConfigField, e: any) {
  onJsonChange(f, eventValue(e));
}

function jsonPlaceholder(f: ConfigField): string {
  return f.type === 'array' ? '["a", "b"]' : '{"key": "value"}';
}

/** Generic editor: a top-level object field edited as raw JSON. */
function onRawObjectChange(key: string, e: any) {
  try {
    formState[key] = JSON.parse(eventValue(e) || '{}');
  } catch {
    // keep the last valid value; the user is mid-typing
  }
}
</script>

<template>
  <div class="p-4">
    <Card :title="`配置 — ${plugin}/${name}`" :loading="loading">
      <div v-if="usingDeclarativeForm && markdownHtml" class="mb-4 text-gray-500 whitespace-pre-wrap">
        {{ markdownHtml }}
      </div>

      <div v-if="usingDeclarativeForm" class="mb-3 max-w-xs">
        <Input v-model:value="searchKey" placeholder="搜索字段（key / 标签 / 描述）" allow-clear />
      </div>

      <Form v-if="usingDeclarativeForm" layout="vertical">
        <FormItem
          v-for="f in fields"
          :key="f.key"
          :label="f.label"
          :required="f.required"
          :extra="f.description"
          :validate-status="jsonErrors[f.key] ? 'error' : ''"
          :help="jsonErrors[f.key]"
        >
          <Switch
            v-if="f.type === 'switch'"
            v-model:checked="formState[fieldPath(f.key)]"
          />
          <InputNumber
            v-else-if="f.type === 'number'"
            v-model:value="formState[fieldPath(f.key)]"
            class="w-full"
          />
          <Textarea
            v-else-if="f.type === 'textarea'"
            v-model:value="formState[fieldPath(f.key)]"
            :rows="4"
            :placeholder="f.placeholder"
          />
          <InputPassword
            v-else-if="f.type === 'secret'"
            v-model:value="formState[fieldPath(f.key)]"
            :placeholder="f.placeholder"
          />
          <Select
            v-else-if="f.type === 'select'"
            v-model:value="formState[fieldPath(f.key)]"
            :options="f.options?.map((o) => ({ label: o, value: o }))"
          />
          <Select
            v-else-if="f.type === 'multi-select'"
            v-model:value="formState[fieldPath(f.key)]"
            mode="multiple"
            :options="f.options?.map((o) => ({ label: o, value: o }))"
          />
          <Textarea
            v-else-if="f.type === 'json' || f.type === 'array'"
            :value="jsonValue(f)"
            :rows="4"
            :placeholder="jsonPlaceholder(f)"
            class="font-mono"
            @change="onJsonFieldChange(f, $event)"
          />
          <Input
            v-else
            v-model:value="formState[fieldPath(f.key)]"
            :placeholder="f.placeholder"
          />
        </FormItem>
        <FormItem>
          <div class="flex gap-2">
            <Button type="primary" :loading="saving" @click="save">保存</Button>
            <Button @click="() => (searchKey = '')">重置搜索</Button>
          </div>
        </FormItem>
      </Form>

      <Form v-else layout="vertical">
        <FormItem v-for="(value, key) in formState" :key="key" :label="String(key)">
          <Switch v-if="typeof value === 'boolean'" v-model:checked="formState[key]" />
          <InputNumber
            v-else-if="typeof value === 'number'"
            v-model:value="formState[key]"
            class="w-full"
          />
          <Textarea
            v-else-if="typeof value === 'object' && value !== null"
            :value="JSON.stringify(value, null, 2)"
            :rows="4"
            class="font-mono"
            @change="onRawObjectChange(key, $event)"
          />
          <Input v-else v-model:value="formState[key]" />
        </FormItem>
        <FormItem>
          <Button type="primary" :loading="saving" @click="save">保存</Button>
        </FormItem>
      </Form>
    </Card>
  </div>
</template>
