<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue';

import {
  Alert,
  Button,
  Card,
  Form,
  FormItem,
  InputNumber,
  message,
  Textarea,
} from 'ant-design-vue';

import {
  apiErrorMessage,
  getPolicyApi,
  updatePolicyApi,
} from '#/api';

import { parseJsonObject, prettyJson } from '../shared';

defineOptions({ name: 'ControlPolicies' });

const QUOTA_FIELDS = [
  { key: 'max_agents_per_user', label: '每用户最多拥有的 Agent 数' },
  { key: 'max_members_per_agent', label: '每个 Agent 最多成员数' },
  { key: 'max_bots_per_agent', label: '每个 Agent 最多绑定的机器人数' },
  { key: 'max_sandboxes_per_agent', label: '每个 Agent 最多 SSH 沙盒数' },
] as const;

type QuotaKey = (typeof QUOTA_FIELDS)[number]['key'];

function toLimit(v: any): number {
  const n = Number(v);
  return Number.isFinite(n) && n > 0 ? Math.floor(n) : 0;
}

// ---- quotas ----
const quotas = reactive<Record<QuotaKey, number>>({
  max_agents_per_user: 0,
  max_bots_per_agent: 0,
  max_members_per_agent: 0,
  max_sandboxes_per_agent: 0,
});
const rawQuotas = ref<Record<string, any>>({});
const loadingQuotas = ref(false);
const savingQuotas = ref(false);

async function loadQuotas() {
  loadingQuotas.value = true;
  try {
    const res = await getPolicyApi('quotas');
    const value = res?.value ?? {};
    rawQuotas.value = value;
    for (const f of QUOTA_FIELDS) {
      quotas[f.key] = toLimit(value[f.key]);
    }
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载配额策略失败'));
  } finally {
    loadingQuotas.value = false;
  }
}

async function saveQuotas() {
  const next: Record<string, any> = { ...rawQuotas.value };
  for (const f of QUOTA_FIELDS) {
    const n = toLimit(quotas[f.key]);
    if (n > 0) next[f.key] = n;
    else delete next[f.key];
  }
  savingQuotas.value = true;
  try {
    const res = await updatePolicyApi('quotas', next);
    const value = res?.value ?? next;
    rawQuotas.value = value;
    for (const f of QUOTA_FIELDS) {
      quotas[f.key] = toLimit(value[f.key]);
    }
    message.success('配额策略已保存');
  } catch (e: any) {
    message.error(apiErrorMessage(e, '保存配额策略失败'));
  } finally {
    savingQuotas.value = false;
  }
}

// ---- sandbox policy ----
const sandboxText = ref('{}');
const rawSandbox = ref<Record<string, any>>({});
const loadingSandbox = ref(false);
const savingSandbox = ref(false);

async function loadSandboxPolicy() {
  loadingSandbox.value = true;
  try {
    const res = await getPolicyApi('sandbox_policy');
    const value = res?.value ?? {};
    rawSandbox.value = value;
    sandboxText.value = prettyJson(value);
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载沙盒策略失败'));
  } finally {
    loadingSandbox.value = false;
  }
}

async function saveSandboxPolicy() {
  let parsed: Record<string, any>;
  try {
    parsed = parseJsonObject(sandboxText.value, '沙盒策略');
  } catch (e: any) {
    message.error(e?.message ?? '沙盒策略不是合法的 JSON 对象');
    return;
  }
  savingSandbox.value = true;
  try {
    const res = await updatePolicyApi('sandbox_policy', parsed);
    const value = res?.value ?? parsed;
    rawSandbox.value = value;
    sandboxText.value = prettyJson(value);
    message.success('沙盒策略已保存');
  } catch (e: any) {
    message.error(apiErrorMessage(e, '保存沙盒策略失败'));
  } finally {
    savingSandbox.value = false;
  }
}

onMounted(() => {
  void loadQuotas();
  void loadSandboxPolicy();
});
</script>

<template>
  <div class="p-4">
    <div class="grid grid-cols-1 gap-4">
      <Card :bordered="false" title="全局配额（quotas，仅 root）">
        <template #extra>
          <Button
            class="mr-2"
            :loading="loadingQuotas"
            size="small"
            @click="loadQuotas"
          >
            重新加载
          </Button>
          <Button
            :loading="savingQuotas"
            size="small"
            type="primary"
            @click="saveQuotas"
          >
            保存配额
          </Button>
        </template>

        <Alert
          class="mb-3"
          type="info"
          show-icon
          message="配额值为 0 表示不限制；超出配额时后端会返回 quota exceeded（403）。"
        />

        <Form layout="vertical">
          <div class="grid grid-cols-2 gap-4">
            <FormItem
              v-for="f in QUOTA_FIELDS"
              :key="f.key"
              :label="`${f.label}（${f.key}）`"
            >
              <InputNumber
                v-model:value="quotas[f.key]"
                :min="0"
                :precision="0"
                style="width: 100%"
              />
            </FormItem>
          </div>
        </Form>
        <p class="text-xs text-gray-500">
          当前原始策略：
          <code>{{ JSON.stringify(rawQuotas) }}</code>
        </p>
      </Card>

      <Card :bordered="false" title="沙盒策略（sandbox_policy，仅 root）">
        <template #extra>
          <Button
            class="mr-2"
            :loading="loadingSandbox"
            size="small"
            @click="loadSandboxPolicy"
          >
            重新加载
          </Button>
          <Button
            :loading="savingSandbox"
            size="small"
            type="primary"
            @click="saveSandboxPolicy"
          >
            保存策略
          </Button>
        </template>

        <Alert
          class="mb-3"
          type="info"
          show-icon
          message="以 JSON 对象填写全局沙盒策略（键值由部署方约定，例如默认是否允许网络、默认允许的工具等）；不会接受或保存任何敏感密钥（后端会做脱敏清洗）。"
        />

        <Form layout="vertical">
          <FormItem label="sandbox_policy（JSON 对象）">
            <Textarea
              v-model:value="sandboxText"
              :auto-size="{ maxRows: 18, minRows: 8 }"
              class="font-mono"
              placeholder='例如 {"allow_network":false,"allowed_tools":["bash","read_file"]}'
            />
          </FormItem>
        </Form>
        <p class="text-xs text-gray-500">
          当前原始策略：
          <code>{{ JSON.stringify(rawSandbox) }}</code>
        </p>
      </Card>
    </div>
  </div>
</template>
