<script setup lang="ts">
import type {
  ModelConfigView,
  ModelInfo,
  ModelProvider,
  ModelProviderPreset,
  ModelProviderTestResult,
  ModelProviderUpsertInput,
  ModelUpsertInput,
} from '#/api';

import { computed, onMounted, reactive, ref } from 'vue';

import {
  Alert,
  Button,
  Card,
  Checkbox,
  CheckboxGroup,
  Collapse,
  CollapsePanel,
  Empty,
  Form,
  FormItem,
  Input,
  InputNumber,
  message,
  Modal,
  Popconfirm,
  Select,
  Space,
  Switch,
  TabPane,
  Table,
  Tabs,
  Tag,
  Textarea,
} from 'ant-design-vue';

import {
  apiErrorMessage,
  deleteModelApi,
  deleteModelProviderApi,
  getModelConfigApi,
  getModelPresetsApi,
  reloadModelConfigApi,
  testModelProviderApi,
  updateModelTaskApi,
  upsertModelApi,
  upsertModelProviderApi,
} from '#/api';
import { useAuthStore } from '#/store';

import { parseJsonObject, prettyJson } from '../shared';

defineOptions({ name: 'ControlModels' });

const authStore = useAuthStore();
const canManage = computed(
  () =>
    authStore.isRoot ||
    authStore.hasPerm('ai') ||
    authStore.hasPerm('config') ||
    authStore.hasPerm('admin') ||
    authStore.hasPerm('*'),
);

const CLIENT_TYPE_OPTIONS = [
  { label: 'OpenAI Chat Completions（openai）', value: 'openai' },
  { label: 'OpenAI Responses（openai_responses）', value: 'openai_responses' },
  { label: 'Anthropic Messages 原生（anthropic）', value: 'anthropic' },
  { label: 'Google Gemini 原生（gemini）', value: 'gemini' },
];

const CLIENT_TYPE_DESC: Record<string, string> = {
  openai: 'OpenAI /v1/chat/completions 兼容协议，绝大多数中转站、DeepSeek、Ollama、vLLM 都选这个。',
  openai_responses: 'OpenAI Responses API（/v1/responses），适用于支持 Responses 的官方或兼容端点。',
  anthropic: 'Anthropic Messages 原生协议（x-api-key），支持 prompt caching 与 Claude 工具调用。',
  gemini: 'Google Gemini generateContent 原生协议（?key=），支持多模态。',
};

const AUTH_TYPE_OPTIONS = [
  { label: 'Bearer（Authorization: Bearer <key>）', value: 'bearer' },
  { label: 'Header（自定义请求头）', value: 'header' },
  { label: 'Query（URL 查询参数）', value: 'query' },
  { label: 'None（无需鉴权）', value: 'none' },
];

const STRATEGY_OPTIONS = [
  { label: 'auto（按健康/延迟/成本自动）', value: 'auto' },
  { label: 'balance（负载均衡）', value: 'balance' },
  { label: 'random（随机）', value: 'random' },
  { label: 'sequential（顺序尝试）', value: 'sequential' },
  { label: 'cheapest（最便宜优先）', value: 'cheapest' },
  { label: 'fastest（最快优先）', value: 'fastest' },
  { label: 'capability（能力优先）', value: 'capability' },
];

const MODEL_TYPE_OPTIONS = [
  { label: 'llm（对话/工具）', value: 'llm' },
  { label: 'embedding（文本向量）', value: 'embedding' },
  { label: 'image_embedding（图像向量）', value: 'image_embedding' },
];

const TASK_NAMES = [
  'planner',
  'replyer',
  'utils',
  'fast_model',
  'memory',
  'vlm',
  'emoji',
  'learner',
  'web_search',
  'voice',
  'embedding',
  'image_embedding',
];

const TASK_LABELS: Record<string, string> = {
  planner: '规划器 planner',
  replyer: '回复生成 replyer',
  utils: '通用工具 utils',
  fast_model: '快速模型 fast_model',
  memory: '记忆整理 memory',
  vlm: '视觉多模态 vlm',
  emoji: '表情 emoji',
  learner: '学习 learner',
  web_search: '联网搜索 web_search',
  voice: '语音 voice',
  embedding: '文本向量 embedding',
  image_embedding: '图像向量 image_embedding',
};

const DEFAULT_BIND_TASKS = ['planner', 'replyer', 'utils', 'fast_model'];

const taskCheckboxOptions = TASK_NAMES.map((name) => ({
  label: `${TASK_LABELS[name]} (${name})`,
  value: name,
}));

const taskModelOptions = computed(() =>
  (config.value?.models ?? []).map((m) => ({
    label: `${m.name} · ${m.model_identifier} (${m.api_provider})`,
    value: m.name,
  })),
);

const config = ref<ModelConfigView | null>(null);
const presets = ref<ModelProviderPreset[]>([]);
const loading = ref(false);
const reloading = ref(false);
const activeTab = ref('providers');

const busyTest = reactive<Record<string, boolean>>({});
const testResults = reactive<
  Record<string, { count?: number; error?: string; latency?: number; ok: boolean }>
>({});

const presetOptions = computed(() =>
  presets.value.map((p) => ({
    label: `${p.label}${p.requires_key ? '' : '（无需 Key）'}`,
    value: p.id,
  })),
);
const selectedPreset = computed(
  () => presets.value.find((p) => p.id === wizard.presetId) ?? null,
);

function clientTypeLabel(type: string) {
  switch (type) {
    case 'openai_responses': {
      return 'OpenAI Responses';
    }
    case 'anthropic': {
      return 'Anthropic';
    }
    case 'gemini': {
      return 'Gemini';
    }
    case 'openai': {
      return 'OpenAI Chat';
    }
    default: {
      return type || 'openai';
    }
  }
}

function clientTypeColor(type: string) {
  switch (type) {
    case 'openai_responses': {
      return 'purple';
    }
    case 'anthropic': {
      return 'orange';
    }
    case 'gemini': {
      return 'blue';
    }
    default: {
      return 'green';
    }
  }
}

async function loadConfig() {
  loading.value = true;
  try {
    const res = await getModelConfigApi();
    config.value = res;
    if (res?.reload_error) {
      message.warning(`配置已保存，但热重载失败：${res.reload_error}`);
    }
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载模型配置失败'));
  } finally {
    loading.value = false;
  }
}

async function loadPresets() {
  try {
    presets.value = (await getModelPresetsApi()) ?? [];
  } catch {
    presets.value = [];
  }
}

async function refreshAll() {
  await Promise.all([loadConfig(), loadPresets()]);
}

async function reloadConfig() {
  if (!canManage.value) return;
  reloading.value = true;
  try {
    const res = await reloadModelConfigApi();
    config.value = res;
    if (res?.reload_error) {
      message.warning(`已从磁盘读取，但热重载失败：${res.reload_error}`);
    } else {
      message.success('已重新读取 model_config.toml 并热重载');
    }
  } catch (e: any) {
    message.error(apiErrorMessage(e, '重新加载模型配置失败'));
  } finally {
    reloading.value = false;
  }
}

async function testSavedProvider(record: ModelProvider) {
  if (!canManage.value) return;
  if (busyTest[record.name]) return;
  busyTest[record.name] = true;
  try {
    const res = await testModelProviderApi({
      provider: { name: record.name },
    });
    testResults[record.name] = {
      ok: true,
      count: res?.count ?? 0,
      latency: res?.latency_ms ?? 0,
    };
    message.success(
      `${record.name} 连接成功：${res?.count ?? 0} 个模型，延迟 ${res?.latency_ms ?? 0} ms`,
    );
  } catch (e: any) {
    const msg = apiErrorMessage(e, '测试供应商失败');
    testResults[record.name] = { ok: false, error: msg };
    message.error(msg);
  } finally {
    busyTest[record.name] = false;
  }
}

async function removeProvider(record: ModelProvider) {
  if (!canManage.value) return;
  try {
    const res = await deleteModelProviderApi(record.name);
    config.value = res;
    if (res?.reload_error) {
      message.warning(`已删除，但热重载失败：${res.reload_error}`);
    } else {
      message.success(`已删除供应商 ${record.name} 及其模型`);
    }
  } catch (e: any) {
    message.error(apiErrorMessage(e, '删除供应商失败'));
  }
}

// ---------------------------------------------------------------------------
// provider wizard
// ---------------------------------------------------------------------------

interface DraftProvider {
  name: string;
  base_url: string;
  client_type: string;
  auth_type: string;
  auth_header_name: string;
  auth_header_prefix: string;
  auth_query_name: string;
  organization: string;
  project: string;
  model_list_endpoint: string;
  reasoning_parse_mode: string;
  tool_argument_parse_mode: string;
  default_headers_text: string;
  default_query_text: string;
  max_retry: number;
  timeout: number;
  retry_interval: number;
  key_cooldown: number;
  retry_max_interval: number;
  stream_idle_timeout: number;
  force_stream_mode: boolean;
  prompt_caching: boolean;
  anthropic_cache: boolean;
}

function defaultDraftProvider(): DraftProvider {
  return {
    name: '',
    base_url: '',
    client_type: 'openai',
    auth_type: 'bearer',
    auth_header_name: 'Authorization',
    auth_header_prefix: 'Bearer',
    auth_query_name: 'api_key',
    organization: '',
    project: '',
    model_list_endpoint: '/models',
    reasoning_parse_mode: 'auto',
    tool_argument_parse_mode: 'auto',
    default_headers_text: '{}',
    default_query_text: '{}',
    max_retry: 3,
    timeout: 120,
    retry_interval: 4,
    key_cooldown: 60,
    retry_max_interval: 60,
    stream_idle_timeout: 60,
    force_stream_mode: false,
    prompt_caching: false,
    anthropic_cache: false,
  };
}

const wizard = reactive({
  open: false,
  mode: 'create' as 'create' | 'edit',
  saving: false,
  originalName: '',
  editing: null as ModelProvider | null,
  presetId: '',
  provider: defaultDraftProvider(),
  advancedKeys: [] as string[],
  keysText: '',
  clearKeys: false,
  testLoading: false,
  testError: '',
  testResult: null as ModelProviderTestResult | null,
  availableModels: [] as string[],
  selectedModels: [] as string[],
  defaultModel: '',
  bindPrimaryModel: '',
  bindTaskTargets: [...DEFAULT_BIND_TASKS],
  syncModels: true,
  syncBindings: true,
});

const modelSelectOptions = computed(() => {
  const names = new Set<string>([
    ...wizard.availableModels,
    ...wizard.selectedModels,
  ]);
  return [...names].map((name) => ({ label: name, value: name }));
});

const bindPrimaryOptions = computed(() => {
  const names = new Set<string>([
    ...wizard.selectedModels,
    ...wizard.availableModels,
  ]);
  return [...names].map((name) => ({ label: name, value: name }));
});

const wizardTitle = computed(() =>
  wizard.mode === 'edit'
    ? `编辑供应商 · ${wizard.originalName}`
    : '添加模型供应商',
);

function resetWizard() {
  wizard.provider = defaultDraftProvider();
  wizard.advancedKeys = [];
  wizard.keysText = '';
  wizard.clearKeys = false;
  wizard.testLoading = false;
  wizard.testError = '';
  wizard.testResult = null;
  wizard.availableModels = [];
  wizard.selectedModels = [];
  wizard.defaultModel = '';
  wizard.bindPrimaryModel = '';
  wizard.bindTaskTargets = [...DEFAULT_BIND_TASKS];
  wizard.syncModels = true;
  wizard.syncBindings = true;
}

function applyPreset(presetId: string) {
  const preset = presets.value.find((p) => p.id === presetId);
  if (!preset) return;
  wizard.provider = {
    ...defaultDraftProvider(),
    name: preset.provider_name,
    base_url: preset.base_url,
    client_type: preset.client_type,
    auth_type: preset.auth_type,
    auth_header_name: preset.auth_header_name || 'Authorization',
    auth_header_prefix: preset.auth_header_prefix ?? '',
    auth_query_name: preset.auth_query_name || 'api_key',
    model_list_endpoint: preset.model_list_endpoint || '/models',
    prompt_caching: Boolean(preset.prompt_caching),
    anthropic_cache: Boolean(preset.anthropic_cache),
  };
  wizard.availableModels = [...(preset.suggested_models ?? [])];
  const preferred =
    preset.default_model || preset.suggested_models?.[0] || '';
  wizard.selectedModels = preferred ? [preferred] : [];
  wizard.defaultModel = preferred;
  wizard.bindPrimaryModel = preferred;
  wizard.testError = '';
  wizard.testResult = null;
}

function onPresetChange(value: any) {
  wizard.presetId = String(value || '');
  applyPreset(wizard.presetId);
}

function onClientTypeChange(value: any) {
  const type = String(value || 'openai');
  if (type === 'anthropic') {
    wizard.provider.auth_type = 'header';
    wizard.provider.auth_header_name = 'x-api-key';
    wizard.provider.auth_header_prefix = '';
    wizard.provider.prompt_caching = true;
    wizard.provider.anthropic_cache = true;
  } else if (type === 'gemini') {
    wizard.provider.auth_type = 'query';
    wizard.provider.auth_query_name = 'key';
  }
}

function openCreateProvider() {
  if (!canManage.value) return;
  resetWizard();
  wizard.mode = 'create';
  wizard.originalName = '';
  wizard.editing = null;
  wizard.presetId = presets.value.some((p) => p.id === 'deepseek')
    ? 'deepseek'
    : (presets.value[0]?.id ?? '');
  if (wizard.presetId) {
    applyPreset(wizard.presetId);
  }
  wizard.open = true;
}

function openEditProvider(record: ModelProvider) {
  if (!canManage.value) return;
  resetWizard();
  wizard.mode = 'edit';
  wizard.originalName = record.name;
  wizard.editing = record;
  wizard.presetId = '';
  wizard.provider = {
    name: record.name,
    base_url: record.base_url ?? '',
    client_type: record.client_type || 'openai',
    auth_type: record.auth_type || 'bearer',
    auth_header_name: record.auth_header_name || 'Authorization',
    auth_header_prefix: record.auth_header_prefix ?? '',
    auth_query_name: record.auth_query_name || 'api_key',
    organization: record.organization ?? '',
    project: record.project ?? '',
    model_list_endpoint: record.model_list_endpoint || '/models',
    reasoning_parse_mode: record.reasoning_parse_mode || 'auto',
    tool_argument_parse_mode: record.tool_argument_parse_mode || 'auto',
    default_headers_text: prettyJson(record.default_headers ?? {}),
    default_query_text: prettyJson(record.default_query ?? {}),
    max_retry: record.max_retry || 3,
    timeout: record.timeout || 120,
    retry_interval: record.retry_interval || 4,
    key_cooldown: record.key_cooldown || 60,
    retry_max_interval: record.retry_max_interval || 60,
    stream_idle_timeout: record.stream_idle_timeout || 60,
    force_stream_mode: Boolean(record.force_stream_mode),
    prompt_caching: Boolean(record.prompt_caching),
    anthropic_cache: Boolean(record.anthropic_cache),
  };
  const providerModels = (config.value?.models ?? []).filter(
    (m) => m.api_provider === record.name,
  );
  wizard.availableModels = providerModels.map((m) => m.model_identifier);
  wizard.selectedModels = providerModels.map((m) => m.model_identifier);
  wizard.defaultModel = wizard.selectedModels[0] || '';
  wizard.bindPrimaryModel = wizard.selectedModels[0] || '';
  wizard.bindTaskTargets = [...DEFAULT_BIND_TASKS];
  wizard.syncModels = false;
  wizard.syncBindings = false;
  wizard.open = true;
}

function parseKeyLines(text: string): string[] {
  const seen = new Set<string>();
  const out: string[] = [];
  for (const line of (text ?? '').split(/\r?\n/)) {
    const key = line.trim();
    if (!key || key.includes('***') || seen.has(key)) continue;
    seen.add(key);
    out.push(key);
  }
  return out;
}

function numValue(value: any, fallback: number): number {
  const n = Number(value);
  return Number.isFinite(n) ? n : fallback;
}

function buildProviderPayload(): Record<string, any> {
  const headers = parseJsonObject(
    wizard.provider.default_headers_text,
    'default_headers',
  );
  const query = parseJsonObject(
    wizard.provider.default_query_text,
    'default_query',
  );
  return {
    name: wizard.provider.name.trim(),
    base_url: wizard.provider.base_url.trim(),
    client_type: wizard.provider.client_type,
    auth_type: wizard.provider.auth_type,
    auth_header_name: wizard.provider.auth_header_name.trim(),
    auth_header_prefix: wizard.provider.auth_header_prefix,
    auth_query_name: wizard.provider.auth_query_name.trim(),
    organization: wizard.provider.organization.trim(),
    project: wizard.provider.project.trim(),
    model_list_endpoint:
      wizard.provider.model_list_endpoint.trim() || '/models',
    reasoning_parse_mode: wizard.provider.reasoning_parse_mode,
    tool_argument_parse_mode: wizard.provider.tool_argument_parse_mode,
    default_headers: headers,
    default_query: query,
    max_retry: numValue(wizard.provider.max_retry, 3),
    timeout: numValue(wizard.provider.timeout, 120),
    retry_interval: numValue(wizard.provider.retry_interval, 4),
    key_cooldown: numValue(wizard.provider.key_cooldown, 60),
    retry_max_interval: numValue(wizard.provider.retry_max_interval, 60),
    stream_idle_timeout: numValue(wizard.provider.stream_idle_timeout, 60),
    force_stream_mode: Boolean(wizard.provider.force_stream_mode),
    prompt_caching: Boolean(wizard.provider.prompt_caching),
    anthropic_cache: Boolean(wizard.provider.anthropic_cache),
  };
}

function onSelectedModelsChange(value: any) {
  wizard.selectedModels = Array.isArray(value) ? value : [];
  if (
    !wizard.bindPrimaryModel ||
    !wizard.selectedModels.includes(wizard.bindPrimaryModel)
  ) {
    wizard.bindPrimaryModel = wizard.selectedModels[0] || '';
  }
}

async function testDraftProvider() {
  if (!canManage.value) return;
  if (!wizard.provider.name.trim()) {
    message.warning('请填写供应商名称');
    return;
  }
  let provider: Record<string, any>;
  try {
    provider = buildProviderPayload();
  } catch (e: any) {
    message.error(e?.message || '高级选项 JSON 格式错误');
    return;
  }
  const keys = parseKeyLines(wizard.keysText);
  wizard.testLoading = true;
  wizard.testError = '';
  try {
    const res = await testModelProviderApi({
      provider,
      ...(keys.length > 0 ? { api_keys: keys } : {}),
      clear_api_keys: wizard.mode === 'edit' && wizard.clearKeys,
    });
    wizard.testResult = res;
    wizard.availableModels = res?.models ?? [];
    if (wizard.mode === 'create' || wizard.selectedModels.length === 0) {
      const available = wizard.availableModels;
      let next = wizard.selectedModels.filter((m) => available.includes(m));
      if (available.length > 0 && (next.length === 0 || wizard.mode === 'create')) {
        const preferred =
          wizard.defaultModel && available.includes(wizard.defaultModel)
            ? wizard.defaultModel
            : available[0];
        if (wizard.mode === 'create' && next.length === 0 && preferred) {
          next = [preferred];
        } else if (wizard.mode === 'create' && wizard.selectedModels.length === 1) {
          const current = wizard.selectedModels[0];
          if (!current || current === wizard.defaultModel || !available.includes(current)) {
            next = preferred ? [preferred] : next;
          }
        }
      }
      if (next.length > 0) {
        wizard.selectedModels = next;
      }
      if (
        wizard.bindPrimaryModel &&
        !wizard.selectedModels.includes(wizard.bindPrimaryModel)
      ) {
        wizard.bindPrimaryModel = wizard.selectedModels[0] || '';
      }
      if (wizard.selectedModels.length > 0 && !wizard.bindPrimaryModel) {
        wizard.bindPrimaryModel = wizard.selectedModels[0]!;
      }
      if (
        wizard.defaultModel &&
        wizard.availableModels.length > 0 &&
        !wizard.availableModels.includes(wizard.defaultModel)
      ) {
        wizard.defaultModel =
          wizard.selectedModels[0] || wizard.availableModels[0] || '';
      }
    } else if (
      wizard.bindPrimaryModel &&
      !wizard.selectedModels.includes(wizard.bindPrimaryModel)
    ) {
      wizard.bindPrimaryModel = wizard.selectedModels[0] || '';
    }
    message.success(
      `测试成功：获取到 ${res?.count ?? 0} 个模型（${res?.latency_ms ?? 0} ms）`,
    );
  } catch (e: any) {
    const msg = apiErrorMessage(e, '测试供应商失败');
    wizard.testError = msg;
    wizard.testResult = null;
    message.error(msg);
  } finally {
    wizard.testLoading = false;
  }
}

function resolveBindableModelName(identifier: string): string {
  if (!identifier) return '';
  const providerName =
    wizard.mode === 'edit' ? wizard.originalName : wizard.provider.name.trim();
  const found = (config.value?.models ?? []).find(
    (m) =>
      m.api_provider === providerName && m.model_identifier === identifier,
  );
  return found?.name || identifier;
}

async function saveProvider() {
  if (!canManage.value) return;
  if (!wizard.provider.name.trim()) {
    message.warning('请填写供应商名称');
    return;
  }
  let provider: Record<string, any>;
  try {
    provider = buildProviderPayload();
  } catch (e: any) {
    message.error(e?.message || '高级选项 JSON 格式错误');
    return;
  }
  const keys = parseKeyLines(wizard.keysText);
  const payload: ModelProviderUpsertInput = {
    provider,
    clear_api_keys: wizard.mode === 'edit' ? wizard.clearKeys : false,
  };
  if (keys.length > 0) {
    payload.api_keys = keys;
  }

  const shouldSyncModels =
    wizard.mode === 'create' || wizard.syncModels;
  if (shouldSyncModels && wizard.selectedModels.length > 0) {
    payload.models = wizard.selectedModels.map((id) => ({
      model_identifier: id,
    }));
  }

  const shouldSyncBindings =
    wizard.mode === 'create' || wizard.syncBindings;
  if (shouldSyncBindings && wizard.selectedModels.length > 0) {
    const primaryId =
      wizard.bindPrimaryModel || wizard.selectedModels[0] || '';
    const primaryName = resolveBindableModelName(primaryId);
    const targets = wizard.bindTaskTargets || [];
    if (primaryName && targets.length > 0) {
      const bindTasks: Record<string, string[]> = {};
      for (const task of targets) {
        bindTasks[task] = [primaryName];
      }
      payload.bind_tasks = bindTasks;
      if (DEFAULT_BIND_TASKS.every((task) => targets.includes(task))) {
        payload.bind_primary_model = primaryName;
      }
    }
  }

  wizard.saving = true;
  try {
    const res = await upsertModelProviderApi(payload);
    config.value = res;
    wizard.open = false;
    if (res?.reload_error) {
      message.warning(`已保存，但热重载失败：${res.reload_error}`);
    } else {
      message.success(
        wizard.mode === 'edit'
          ? '供应商配置已保存并热重载生效'
          : '供应商已添加并热重载生效',
      );
    }
  } catch (e: any) {
    message.error(apiErrorMessage(e, '保存供应商失败'));
  } finally {
    wizard.saving = false;
  }
}

// ---------------------------------------------------------------------------
// single models
// ---------------------------------------------------------------------------

const modelModal = reactive({
  open: false,
  saving: false,
  editingName: '',
  api_provider: '',
  name: '',
  model_identifier: '',
  model_type: 'llm',
  context_length: 0,
  price_in: 0,
  cache_price_in: 0,
  price_out: 0,
  max_tokens: undefined as number | undefined,
  temperature: undefined as number | undefined,
  send_temperature: false,
  visual: false,
  force_stream_mode: false,
  extra_params_text: '{}',
});

function openCreateModel() {
  if (!canManage.value) return;
  Object.assign(modelModal, {
    open: true,
    saving: false,
    editingName: '',
    api_provider: config.value?.providers?.[0]?.name ?? '',
    name: '',
    model_identifier: '',
    model_type: 'llm',
    context_length: 0,
    price_in: 0,
    cache_price_in: 0,
    price_out: 0,
    max_tokens: undefined,
    temperature: undefined,
    send_temperature: false,
    visual: false,
    force_stream_mode: false,
    extra_params_text: '{}',
  });
}

function openEditModel(record: ModelInfo) {
  if (!canManage.value) return;
  Object.assign(modelModal, {
    open: true,
    saving: false,
    editingName: record.name,
    api_provider: record.api_provider,
    name: record.name,
    model_identifier: record.model_identifier,
    model_type: record.model_type || 'llm',
    context_length: record.context_length || 0,
    price_in: record.price_in || 0,
    cache_price_in: record.cache_price_in || 0,
    price_out: record.price_out || 0,
    max_tokens: record.max_tokens ?? undefined,
    temperature: record.temperature ?? undefined,
    send_temperature: Boolean(record.send_temperature),
    visual: Boolean(record.visual),
    force_stream_mode: Boolean(record.force_stream_mode),
    extra_params_text: prettyJson(record.extra_params ?? {}),
  });
}

async function saveModel() {
  if (!canManage.value) return;
  if (!modelModal.api_provider) {
    message.warning('请选择供应商');
    return;
  }
  if (!modelModal.model_identifier.trim()) {
    message.warning('请填写模型标识（model_identifier）');
    return;
  }
  let extraParams: Record<string, any>;
  try {
    extraParams = parseJsonObject(modelModal.extra_params_text, 'extra_params');
  } catch (e: any) {
    message.error(e?.message || 'extra_params JSON 格式错误');
    return;
  }
  const payload: ModelUpsertInput = {
    api_provider: modelModal.api_provider,
    name: modelModal.name.trim() || modelModal.model_identifier.trim(),
    model_identifier: modelModal.model_identifier.trim(),
    model_type: modelModal.model_type,
    context_length: numValue(modelModal.context_length, 0),
    price_in: numValue(modelModal.price_in, 0),
    cache_price_in: numValue(modelModal.cache_price_in, 0),
    price_out: numValue(modelModal.price_out, 0),
    max_tokens: modelModal.max_tokens ?? null,
    temperature: modelModal.temperature ?? null,
    send_temperature: modelModal.send_temperature,
    visual: modelModal.visual,
    force_stream_mode: modelModal.force_stream_mode,
    extra_params: extraParams,
  };
  modelModal.saving = true;
  try {
    const res = await upsertModelApi(payload);
    config.value = res;
    modelModal.open = false;
    if (res?.reload_error) {
      message.warning(`已保存，但热重载失败：${res.reload_error}`);
    } else {
      message.success('模型已保存并热重载生效');
    }
  } catch (e: any) {
    message.error(apiErrorMessage(e, '保存模型失败'));
  } finally {
    modelModal.saving = false;
  }
}

async function removeModel(record: ModelInfo) {
  if (!canManage.value) return;
  try {
    const res = await deleteModelApi(record.name);
    config.value = res;
    if (res?.reload_error) {
      message.warning(`已删除，但热重载失败：${res.reload_error}`);
    } else {
      message.success(`已删除模型 ${record.name}`);
    }
  } catch (e: any) {
    message.error(apiErrorMessage(e, '删除模型失败'));
  }
}

// ---------------------------------------------------------------------------
// task bindings
// ---------------------------------------------------------------------------

const taskModal = reactive({
  open: false,
  saving: false,
  task: 'planner',
  model_list: [] as string[],
  max_tokens: 8192,
  temperature: 0.7,
  selection_strategy: 'balance',
  hard_timeout: 180,
  first_token_timeout: 0,
});

function openEditTask(task: string) {
  if (!canManage.value) return;
  const tc = config.value?.tasks?.[task];
  if (!tc) return;
  Object.assign(taskModal, {
    open: true,
    saving: false,
    task,
    model_list: [...(tc.model_list ?? [])],
    max_tokens: tc.max_tokens || 8192,
    temperature: numValue(tc.temperature, 0),
    selection_strategy: tc.selection_strategy || 'balance',
    hard_timeout: numValue(tc.hard_timeout, 180),
    first_token_timeout: numValue(tc.first_token_timeout, 0),
  });
}

async function saveTask() {
  if (!canManage.value) return;
  taskModal.saving = true;
  try {
    const res = await updateModelTaskApi(taskModal.task, {
      model_list: taskModal.model_list,
      max_tokens: numValue(taskModal.max_tokens, 8192),
      temperature: numValue(taskModal.temperature, 0),
      selection_strategy: taskModal.selection_strategy,
      hard_timeout: numValue(taskModal.hard_timeout, 180),
      first_token_timeout: numValue(taskModal.first_token_timeout, 0),
    });
    config.value = res;
    taskModal.open = false;
    if (res?.reload_error) {
      message.warning(`已保存，但热重载失败：${res.reload_error}`);
    } else {
      message.success(`任务 ${taskModal.task} 已更新并热重载生效`);
    }
  } catch (e: any) {
    message.error(apiErrorMessage(e, '保存任务绑定失败'));
  } finally {
    taskModal.saving = false;
  }
}

onMounted(async () => {
  if (!authStore.me) {
    try {
      await authStore.fetchUserInfo();
    } catch {
      // ignore: API calls below will surface auth errors
    }
  }
  await refreshAll();
});
</script>

<template>
  <div class="p-4">
    <Alert
      class="mb-3"
      type="info"
      show-icon
      message="在这里管理部署目录中的 config/model_config.toml：选择供应商预设、粘贴 API Key、测试并拉取模型、选择模型并绑定角色，保存后立即原子写入并热重载运行中的 LLM 管理器。API Key 只写不读，页面仅显示掩码与数量。"
    />
    <Alert
      v-if="!canManage"
      class="mb-3"
      type="warning"
      show-icon
      message="当前账号为只读视图：没有 ai / config / admin 权限，无法添加、测试或修改供应商与模型。"
    />

    <div class="mb-4 flex flex-wrap items-center justify-between gap-3">
      <div>
        <div class="text-xl font-semibold">模型与供应商</div>
        <div class="mt-1 break-all text-xs text-gray-500">
          配置文件：{{ config?.path || '-' }}
        </div>
      </div>
      <Space wrap>
        <Button
          v-if="canManage"
          type="primary"
          @click="openCreateProvider"
        >
          添加供应商
        </Button>
        <Button :loading="loading" @click="refreshAll">刷新</Button>
        <Popconfirm
          v-if="canManage"
          title="将重新从磁盘读取 model_config.toml 并热重载，确认？"
          @confirm="reloadConfig"
        >
          <Button :loading="reloading">重新加载配置</Button>
        </Popconfirm>
      </Space>
    </div>

    <Tabs v-model:activeKey="activeTab">
      <TabPane key="providers" tab="供应商">
        <Card>
          <Empty
            v-if="!loading && (config?.providers?.length ?? 0) === 0"
            description="暂无供应商"
          />
          <Table
            v-else
            :data-source="config?.providers ?? []"
            :loading="loading"
            :pagination="false"
            :row-key="(record: ModelProvider) => record.name"
            :scroll="{ x: 1100 }"
            size="small"
          >
            <Table.Column title="名称" width="220">
              <template #default="{ record }">
                <div class="font-medium">{{ record.name }}</div>
                <div class="mt-1 flex flex-wrap gap-1">
                  <Tag :color="clientTypeColor(record.client_type)">
                    {{ clientTypeLabel(record.client_type) }}
                  </Tag>
                  <Tag>{{ record.auth_type || 'bearer' }}</Tag>
                </div>
                <div
                  v-if="testResults[record.name]"
                  class="mt-1 text-xs"
                  :class="
                    testResults[record.name]?.ok
                      ? 'text-green-600'
                      : 'text-red-500'
                  "
                >
                  <template v-if="testResults[record.name]?.ok">
                    测试成功：{{ testResults[record.name]?.count }} 个模型 ·
                    {{ testResults[record.name]?.latency }} ms
                  </template>
                  <template v-else>
                    {{ testResults[record.name]?.error }}
                  </template>
                </div>
              </template>
            </Table.Column>
            <Table.Column title="Base URL" width="300">
              <template #default="{ record }">
                <span class="break-all text-xs">{{
                  record.base_url || '（协议默认）'
                }}</span>
              </template>
            </Table.Column>
            <Table.Column title="密钥" width="240">
              <template #default="{ record }">
                <div class="text-xs">
                  已保存 {{ record.key_count ?? 0 }} 个密钥
                  <span v-if="record.has_api_key">（启用）</span>
                  <span v-else class="text-gray-400">（未设置）</span>
                </div>
                <div class="mt-1 flex flex-wrap gap-1">
                  <Tag
                    v-for="mask in record.key_masks ?? []"
                    :key="mask"
                    class="font-mono"
                  >
                    {{ mask }}
                  </Tag>
                </div>
              </template>
            </Table.Column>
            <Table.Column title="模型数" width="90">
              <template #default="{ record }">
                <Tag color="blue">{{ record.model_count ?? 0 }}</Tag>
              </template>
            </Table.Column>
            <Table.Column title="操作" width="220">
              <template #default="{ record }">
                <Space v-if="canManage" wrap>
                  <Button
                    size="small"
                    :loading="!!busyTest[record.name]"
                    @click="testSavedProvider(record)"
                  >
                    测试
                  </Button>
                  <Button size="small" @click="openEditProvider(record)">
                    编辑
                  </Button>
                  <Popconfirm
                    title="删除供应商会同时删除其模型并解除所有任务绑定，确认？"
                    @confirm="removeProvider(record)"
                  >
                    <Button size="small" danger>删除</Button>
                  </Popconfirm>
                </Space>
                <span v-else class="text-xs text-gray-400">只读</span>
              </template>
            </Table.Column>
          </Table>
        </Card>
      </TabPane>

      <TabPane key="models" tab="模型">
        <Card>
          <template #extra>
            <Space>
              <Button
                v-if="canManage"
                type="primary"
                size="small"
                @click="openCreateModel"
              >
                添加模型
              </Button>
            </Space>
          </template>
          <Empty
            v-if="!loading && (config?.models?.length ?? 0) === 0"
            description="暂无模型"
          />
          <Table
            v-else
            :data-source="config?.models ?? []"
            :loading="loading"
            :pagination="{ pageSize: 20, showSizeChanger: false }"
            :row-key="(record: ModelInfo) => record.name"
            :scroll="{ x: 1200 }"
            size="small"
          >
            <Table.Column title="名称" width="200">
              <template #default="{ record }">
                <div class="font-medium">{{ record.name }}</div>
                <div class="text-xs text-gray-500">
                  {{ record.model_identifier }}
                </div>
              </template>
            </Table.Column>
            <Table.Column title="供应商" width="140">
              <template #default="{ record }">
                <Tag>{{ record.api_provider }}</Tag>
              </template>
            </Table.Column>
            <Table.Column title="类型" width="130">
              <template #default="{ record }">
                <Tag color="blue">{{ record.model_type }}</Tag>
                <Tag v-if="record.visual" color="purple">视觉</Tag>
              </template>
            </Table.Column>
            <Table.Column title="上下文" width="110">
              <template #default="{ record }">
                <span class="text-xs">
                  {{
                    record.context_length
                      ? `${record.context_length.toLocaleString()} tokens`
                      : '-'
                  }}
                </span>
              </template>
            </Table.Column>
            <Table.Column title="价格（入/缓存/出）" width="170">
              <template #default="{ record }">
                <span class="text-xs">
                  {{ record.price_in }} / {{ record.cache_price_in }} /
                  {{ record.price_out }}
                </span>
              </template>
            </Table.Column>
            <Table.Column title="选项" width="150">
              <template #default="{ record }">
                <Space wrap>
                  <Tag v-if="record.force_stream_mode" color="orange">
                    强制流式
                  </Tag>
                  <Tag v-if="record.send_temperature" color="green">
                    发送温度
                  </Tag>
                </Space>
              </template>
            </Table.Column>
            <Table.Column title="操作" width="140">
              <template #default="{ record }">
                <Space v-if="canManage">
                  <Button size="small" @click="openEditModel(record)">
                    编辑
                  </Button>
                  <Popconfirm
                    title="删除模型会同时解除任务中对它的引用，确认？"
                    @confirm="removeModel(record)"
                  >
                    <Button size="small" danger>删除</Button>
                  </Popconfirm>
                </Space>
                <span v-else class="text-xs text-gray-400">只读</span>
              </template>
            </Table.Column>
          </Table>
        </Card>
      </TabPane>

      <TabPane key="tasks" tab="任务与角色绑定">
        <Card>
          <Alert
            class="mb-3"
            type="info"
            show-icon
            message="选择策略：auto 按健康/延迟/成本自动；balance 轮询均衡；random 随机；sequential 顺序回退；cheapest 优先低价；fastest 优先低延迟；capability 优先能力/上下文。首 token 超时用于流式调用长时间无首字时切换候选模型（0 表示关闭）。"
          />
          <Table
            :data-source="
              TASK_NAMES.map((name) => ({
                name,
                ...(config?.tasks?.[name] ?? {
                  model_list: [],
                  max_tokens: 8192,
                  temperature: 0,
                  selection_strategy: 'balance',
                  hard_timeout: 240,
                  first_token_timeout: 0,
                }),
              }))
            "
            :loading="loading"
            :pagination="false"
            :row-key="(record: any) => record.name"
            :scroll="{ x: 1100 }"
            size="small"
          >
            <Table.Column title="任务 / 角色" width="210">
              <template #default="{ record }">
                <div class="font-medium">{{ TASK_LABELS[record.name] }}</div>
                <div class="text-xs text-gray-500">{{ record.name }}</div>
              </template>
            </Table.Column>
            <Table.Column title="绑定模型" width="300">
              <template #default="{ record }">
                <Space v-if="(record.model_list ?? []).length" wrap>
                  <Tag
                    v-for="item in record.model_list"
                    :key="item"
                    color="blue"
                  >
                    {{ item }}
                  </Tag>
                </Space>
                <span v-else class="text-xs text-gray-400">
                  未显式绑定（回退 utils / 任意 llm 模型）
                </span>
              </template>
            </Table.Column>
            <Table.Column title="策略" width="130">
              <template #default="{ record }">
                <Tag>{{ record.selection_strategy || 'balance' }}</Tag>
              </template>
            </Table.Column>
            <Table.Column title="max_tokens" width="110">
              <template #default="{ record }">
                {{ record.max_tokens }}
              </template>
            </Table.Column>
            <Table.Column title="temperature" width="110">
              <template #default="{ record }">
                {{ record.temperature }}
              </template>
            </Table.Column>
            <Table.Column title="hard_timeout(s)" width="130">
              <template #default="{ record }">
                {{ record.hard_timeout }}
              </template>
            </Table.Column>
            <Table.Column title="first_token(s)" width="120">
              <template #default="{ record }">
                {{ record.first_token_timeout }}
              </template>
            </Table.Column>
            <Table.Column title="操作" width="100">
              <template #default="{ record }">
                <Button
                  v-if="canManage"
                  size="small"
                  @click="openEditTask(record.name)"
                >
                  编辑
                </Button>
                <span v-else class="text-xs text-gray-400">只读</span>
              </template>
            </Table.Column>
          </Table>
        </Card>
      </TabPane>
    </Tabs>

    <!-- Add / edit provider wizard -->
    <Modal
      v-model:open="wizard.open"
      :confirm-loading="wizard.saving"
      :title="wizardTitle"
      ok-text="保存并生效"
      width="880px"
      @ok="saveProvider"
    >
      <Form layout="vertical">
        <FormItem v-if="wizard.mode === 'create'" label="1. 选择供应商预设">
          <Select
            v-model:value="wizard.presetId"
            :options="presetOptions"
            option-label-prop="label"
            placeholder="选择预设（自动填充 Base URL / 协议 / 鉴权）"
            show-search
            style="width: 100%"
            @change="onPresetChange"
          />
          <Alert
            v-if="selectedPreset"
            class="mt-2"
            type="info"
            show-icon
            :message="selectedPreset.description"
          >
            <template #description>
              <Space wrap>
                <Tag v-for="tag in selectedPreset.tags" :key="tag">
                  {{ tag }}
                </Tag>
                <span v-if="selectedPreset.requires_key">需要 API Key</span>
                <span v-else>无需 API Key</span>
              </Space>
            </template>
          </Alert>
        </FormItem>

        <div class="mb-2 text-sm font-medium">2. 基本信息与协议</div>
        <div class="grid grid-cols-1 gap-x-4 md:grid-cols-2">
          <FormItem label="供应商名称">
            <Input
              v-model:value="wizard.provider.name"
              placeholder="例如 DeepSeek"
            />
          </FormItem>
          <FormItem label="客户端类型（client_type）">
            <Select
              v-model:value="wizard.provider.client_type"
              :options="CLIENT_TYPE_OPTIONS"
              style="width: 100%"
              @change="onClientTypeChange"
            />
            <div class="mt-1 text-xs text-gray-500">
              {{ CLIENT_TYPE_DESC[wizard.provider.client_type] || '' }}
            </div>
          </FormItem>
          <FormItem label="Base URL">
            <Input
              v-model:value="wizard.provider.base_url"
              placeholder="https://api.example.com/v1（Anthropic/Gemini 可留空使用默认地址）"
            />
          </FormItem>
          <FormItem label="鉴权方式（auth_type）">
            <Select
              v-model:value="wizard.provider.auth_type"
              :options="AUTH_TYPE_OPTIONS"
              style="width: 100%"
            />
          </FormItem>
          <template
            v-if="
              wizard.provider.auth_type === 'header' ||
              wizard.provider.auth_type === 'bearer'
            "
          >
            <FormItem label="鉴权 Header 名称">
              <Input
                v-model:value="wizard.provider.auth_header_name"
                placeholder="Authorization 或 x-api-key"
              />
            </FormItem>
            <FormItem label="鉴权 Prefix（可选，自动加空格）">
              <Input
                v-model:value="wizard.provider.auth_header_prefix"
                placeholder="Bearer；Anthropic 留空"
              />
            </FormItem>
          </template>
          <FormItem
            v-if="wizard.provider.auth_type === 'query'"
            label="鉴权 Query 参数名"
          >
            <Input
              v-model:value="wizard.provider.auth_query_name"
              placeholder="api_key 或 key"
            />
          </FormItem>
        </div>

        <Collapse v-model:activeKey="wizard.advancedKeys" class="mb-4">
          <CollapsePanel
            key="advanced"
            header="高级选项（超时 / 重试 / 密钥冷却 / Prompt Caching / 自定义请求头等）"
          >
            <div class="grid grid-cols-1 gap-x-4 md:grid-cols-2">
              <FormItem label="超时 timeout（秒）">
                <InputNumber
                  v-model:value="wizard.provider.timeout"
                  :min="1"
                  style="width: 100%"
                />
              </FormItem>
              <FormItem label="最大重试次数 max_retry">
                <InputNumber
                  v-model:value="wizard.provider.max_retry"
                  :min="0"
                  style="width: 100%"
                />
              </FormItem>
              <FormItem label="重试间隔 retry_interval（秒）">
                <InputNumber
                  v-model:value="wizard.provider.retry_interval"
                  :min="1"
                  style="width: 100%"
                />
              </FormItem>
              <FormItem label="最大重试间隔 retry_max_interval（秒）">
                <InputNumber
                  v-model:value="wizard.provider.retry_max_interval"
                  :min="1"
                  style="width: 100%"
                />
              </FormItem>
              <FormItem label="密钥冷却 key_cooldown（秒）">
                <InputNumber
                  v-model:value="wizard.provider.key_cooldown"
                  :min="1"
                  style="width: 100%"
                />
              </FormItem>
              <FormItem label="流式空闲超时 stream_idle_timeout（秒）">
                <InputNumber
                  v-model:value="wizard.provider.stream_idle_timeout"
                  :min="1"
                  style="width: 100%"
                />
              </FormItem>
              <FormItem label="模型列表端点 model_list_endpoint">
                <Input
                  v-model:value="wizard.provider.model_list_endpoint"
                  placeholder="/models"
                />
              </FormItem>
              <FormItem label="Organization（可选）">
                <Input
                  v-model:value="wizard.provider.organization"
                  placeholder="OpenAI-Organization"
                />
              </FormItem>
              <FormItem label="Project（可选）">
                <Input
                  v-model:value="wizard.provider.project"
                  placeholder="OpenAI-Project"
                />
              </FormItem>
              <FormItem label="推理内容解析 reasoning_parse_mode">
                <Select
                  v-model:value="wizard.provider.reasoning_parse_mode"
                  :options="[
                    { label: 'auto', value: 'auto' },
                    { label: 'native', value: 'native' },
                    { label: 'think_tag', value: 'think_tag' },
                    { label: 'none', value: 'none' },
                  ]"
                  style="width: 100%"
                />
              </FormItem>
              <FormItem label="工具参数解析 tool_argument_parse_mode">
                <Select
                  v-model:value="wizard.provider.tool_argument_parse_mode"
                  :options="[
                    { label: 'auto', value: 'auto' },
                    { label: 'strict', value: 'strict' },
                    { label: 'repair', value: 'repair' },
                    { label: 'double_decode', value: 'double_decode' },
                  ]"
                  style="width: 100%"
                />
              </FormItem>
            </div>
            <div class="mb-3 grid grid-cols-1 gap-x-4 md:grid-cols-2">
              <FormItem label="default_headers（JSON 对象）">
                <Textarea
                  v-model:value="wizard.provider.default_headers_text"
                  :rows="3"
                  placeholder='{"HTTP-Referer": "https://example.com"}'
                />
              </FormItem>
              <FormItem label="default_query（JSON 对象）">
                <Textarea
                  v-model:value="wizard.provider.default_query_text"
                  :rows="3"
                  placeholder='{"api-version": "2024-06-01"}'
                />
              </FormItem>
            </div>
            <Space wrap size="large">
              <span class="flex items-center gap-2 text-sm">
                <Switch v-model:checked="wizard.provider.force_stream_mode" />
                强制流式 force_stream_mode
              </span>
              <span class="flex items-center gap-2 text-sm">
                <Switch v-model:checked="wizard.provider.prompt_caching" />
                Prompt Caching（Anthropic）
              </span>
              <span class="flex items-center gap-2 text-sm">
                <Switch v-model:checked="wizard.provider.anthropic_cache" />
                Anthropic Cache
              </span>
            </Space>
          </CollapsePanel>
        </Collapse>

        <div class="mb-2 text-sm font-medium">3. 密钥</div>
        <FormItem label="API Key（每行一个，支持一次粘贴多个）">
          <Textarea
            v-model:value="wizard.keysText"
            :placeholder="
              wizard.mode === 'edit'
                ? '留空则保留已保存密钥；填写则追加到密钥池（勾选下方“清空已保存密钥”后替换）'
                : 'sk-xxxxxxxx\nsk-yyyyyyyy（支持多 Key 自动轮换与冷却）'
            "
            :rows="4"
          />
          <div class="mt-1 text-xs text-gray-500">
            多 Key 会自动轮换并在鉴权/限流失败后按 key_cooldown 冷却；不会回显已保存的完整
            Key，掩码不会被当作真实 Key 覆盖保存。
          </div>
          <template v-if="wizard.mode === 'edit' && wizard.editing">
            <div class="mt-2 flex flex-wrap items-center gap-1">
              <span class="text-xs text-gray-500">
                已保存 {{ wizard.editing.key_count ?? 0 }} 个密钥：
              </span>
              <Tag
                v-for="mask in wizard.editing.key_masks ?? []"
                :key="mask"
                class="font-mono"
              >
                {{ mask }}
              </Tag>
              <span
                v-if="(wizard.editing.key_masks ?? []).length === 0"
                class="text-xs text-gray-400"
              >
                无
              </span>
            </div>
            <Checkbox v-model:checked="wizard.clearKeys" class="mt-2">
              清空已保存密钥（需同时填写新 Key，否则校验失败）
            </Checkbox>
          </template>
        </FormItem>

        <div class="mb-2 text-sm font-medium">4. 测试并获取模型</div>
        <Space wrap class="mb-2">
          <Button
            :loading="wizard.testLoading"
            @click="testDraftProvider"
          >
            测试并获取模型
          </Button>
          <span class="text-xs text-gray-500">
            测试不会保存配置，支持使用草稿中的新 Key；保存前可反复测试。
          </span>
        </Space>
        <Alert
          v-if="wizard.testError"
          class="mb-2"
          type="error"
          show-icon
          :message="wizard.testError"
        />
        <Alert
          v-else-if="wizard.testResult"
          class="mb-2"
          type="success"
          show-icon
          :message="`连接成功：获取到 ${wizard.testResult.count} 个模型，延迟 ${wizard.testResult.latency_ms} ms`"
        />

        <div class="mb-2 text-sm font-medium">5. 模型与角色绑定</div>
        <FormItem label="选择模型（可多选，支持手动输入模型 ID 后回车添加）">
          <Select
            v-model:value="wizard.selectedModels"
            :options="modelSelectOptions"
            mode="tags"
            placeholder="先测试并获取模型，或手动输入模型 ID"
            style="width: 100%"
            @change="onSelectedModelsChange"
          />
        </FormItem>
        <div class="grid grid-cols-1 gap-x-4 md:grid-cols-2">
          <FormItem label="默认主模型">
            <Select
              v-model:value="wizard.bindPrimaryModel"
              :options="bindPrimaryOptions"
              placeholder="选择默认主模型"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="绑定角色 / 任务（绑定到默认主模型）">
            <CheckboxGroup
              v-model:value="wizard.bindTaskTargets"
              :options="taskCheckboxOptions"
            />
            <div class="mt-1 text-xs text-gray-500">
              默认勾选 planner / replyer / utils / fast_model；可稍后在「任务与角色绑定」中细调策略、温度和超时。
            </div>
          </FormItem>
        </div>
        <div
          v-if="wizard.mode === 'edit'"
          class="mb-2 flex flex-col gap-2 rounded border border-gray-200 p-2 text-sm dark:border-gray-700"
        >
          <Checkbox v-model:checked="wizard.syncModels">
            同时更新/添加选中的模型（默认关闭，避免误改已有模型列表）
          </Checkbox>
          <Checkbox v-model:checked="wizard.syncBindings">
            同时更新下方勾选的任务绑定（默认关闭）
          </Checkbox>
        </div>
      </Form>
    </Modal>

    <!-- single model modal -->
    <Modal
      v-model:open="modelModal.open"
      :confirm-loading="modelModal.saving"
      :title="modelModal.editingName ? `编辑模型 · ${modelModal.editingName}` : '添加模型'"
      ok-text="保存并生效"
      width="720px"
      @ok="saveModel"
    >
      <Form layout="vertical">
        <div class="grid grid-cols-1 gap-x-4 md:grid-cols-2">
          <FormItem label="供应商（api_provider）">
            <Select
              v-model:value="modelModal.api_provider"
              :options="
                (config?.providers ?? []).map((p) => ({
                  label: p.name,
                  value: p.name,
                }))
              "
              placeholder="选择供应商"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="模型类型（model_type）">
            <Select
              v-model:value="modelModal.model_type"
              :options="MODEL_TYPE_OPTIONS"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="模型标识（model_identifier）">
            <Input
              v-model:value="modelModal.model_identifier"
              placeholder="例如 deepseek-chat"
            />
          </FormItem>
          <FormItem label="显示名称（name，留空默认等于标识）">
            <Input
              v-model:value="modelModal.name"
              :disabled="Boolean(modelModal.editingName)"
              placeholder="默认等于 model_identifier"
            />
          </FormItem>
          <FormItem label="上下文窗口 context_length（token）">
            <InputNumber
              v-model:value="modelModal.context_length"
              :min="0"
              :step="1000"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="最大输出 max_tokens（可空）">
            <InputNumber
              v-model:value="modelModal.max_tokens"
              :min="1"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="价格 price_in（输入 / 百万 token）">
            <InputNumber
              v-model:value="modelModal.price_in"
              :min="0"
              :step="0.01"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="缓存输入价格 cache_price_in">
            <InputNumber
              v-model:value="modelModal.cache_price_in"
              :min="0"
              :step="0.01"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="价格 price_out（输出 / 百万 token）">
            <InputNumber
              v-model:value="modelModal.price_out"
              :min="0"
              :step="0.01"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="温度 temperature（可空）">
            <InputNumber
              v-model:value="modelModal.temperature"
              :step="0.1"
              style="width: 100%"
            />
          </FormItem>
        </div>
        <Space wrap size="large" class="mb-3">
          <span class="flex items-center gap-2 text-sm">
            <Switch v-model:checked="modelModal.send_temperature" />
            send_temperature
          </span>
          <span class="flex items-center gap-2 text-sm">
            <Switch v-model:checked="modelModal.visual" />
            视觉模型 visual
          </span>
          <span class="flex items-center gap-2 text-sm">
            <Switch v-model:checked="modelModal.force_stream_mode" />
            强制流式 force_stream_mode
          </span>
        </Space>
        <FormItem label="extra_params（JSON 对象，可选）">
          <Textarea
            v-model:value="modelModal.extra_params_text"
            :rows="3"
            placeholder="{}"
          />
        </FormItem>
      </Form>
    </Modal>

    <!-- task binding modal -->
    <Modal
      v-model:open="taskModal.open"
      :confirm-loading="taskModal.saving"
      :title="`编辑任务绑定 · ${TASK_LABELS[taskModal.task] || taskModal.task}`"
      ok-text="保存并生效"
      width="640px"
      @ok="saveTask"
    >
      <Form layout="vertical">
        <FormItem label="绑定模型（可多选；为空则回退 utils / 任意 llm 模型）">
          <Select
            v-model:value="taskModal.model_list"
            :options="taskModelOptions"
            mode="multiple"
            option-label-prop="label"
            placeholder="选择模型"
            show-search
            style="width: 100%"
          />
        </FormItem>
        <div class="grid grid-cols-1 gap-x-4 md:grid-cols-2">
          <FormItem label="选择策略 selection_strategy">
            <Select
              v-model:value="taskModal.selection_strategy"
              :options="STRATEGY_OPTIONS"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="max_tokens">
            <InputNumber
              v-model:value="taskModal.max_tokens"
              :min="1"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="temperature">
            <InputNumber
              v-model:value="taskModal.temperature"
              :min="0"
              :step="0.1"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="hard_timeout（秒）">
            <InputNumber
              v-model:value="taskModal.hard_timeout"
              :min="0"
              style="width: 100%"
            />
          </FormItem>
          <FormItem label="first_token_timeout（秒，0 关闭）">
            <InputNumber
              v-model:value="taskModal.first_token_timeout"
              :min="0"
              style="width: 100%"
            />
          </FormItem>
        </div>
      </Form>
    </Modal>
  </div>
</template>
