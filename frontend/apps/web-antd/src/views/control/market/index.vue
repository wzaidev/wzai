<script setup lang="ts">
import type {
  PluginMarketCatalogPlugin,
  PluginMarketInstalled,
  PluginMarketSource,
  PluginMarketSourceError,
} from '#/api';

import { computed, onMounted, reactive, ref } from 'vue';

import {
  Alert,
  Button,
  Card,
  Empty,
  Input,
  message,
  Popconfirm,
  Space,
  Spin,
  Table,
  Tag,
} from 'ant-design-vue';

import {
  addPluginMarketSourceApi,
  apiErrorMessage,
  deletePluginMarketSourceApi,
  getPluginMarketCatalogApi,
  getPluginMarketInstalledApi,
  getPluginMarketSourcesApi,
  installPluginMarketPluginApi,
  uninstallPluginMarketPluginApi,
  updatePluginMarketPluginApi,
} from '#/api';
import { useAuthStore } from '#/store';

import { formatTime } from '../shared';

defineOptions({ name: 'ControlMarket' });

const SENSITIVE_PERMISSIONS = new Set(['terminal', 'network', 'filesystem']);

const authStore = useAuthStore();
const canManage = computed(
  () =>
    authStore.isRoot ||
    authStore.hasPerm('admin') ||
    authStore.hasPerm('*'),
);

const loadingSources = ref(false);
const loadingCatalog = ref(false);
const loadingInstalled = ref(false);
const refreshing = ref(false);
const addingSource = ref(false);

const sources = ref<PluginMarketSource[]>([]);
const catalog = ref<PluginMarketCatalogPlugin[]>([]);
const sourceErrors = ref<PluginMarketSourceError[]>([]);
const platform = ref('');
const installed = ref<PluginMarketInstalled[]>([]);

const newSourceUrl = ref('');
const newSourceName = ref('');
const busy = reactive<Record<string, boolean>>({});

const pendingInstalled = computed(() =>
  installed.value.filter((p) => p.permission_pending),
);

function pluginKey(row: PluginMarketCatalogPlugin) {
  return `${row.source_id}:${row.id}`;
}

function permColor(perm: string) {
  return SENSITIVE_PERMISSIONS.has(perm) ? 'orange' : 'default';
}

function permissionStatusMeta(status?: string) {
  switch (status) {
    case 'denied': {
      return { color: 'red', label: '已拒绝' };
    }
    case 'disabled': {
      return { color: 'default', label: '已禁用' };
    }
    case 'error': {
      return { color: 'volcano', label: '错误' };
    }
    case 'granted': {
      return { color: 'green', label: '已授权' };
    }
    case 'pending': {
      return { color: 'orange', label: '待批准' };
    }
    default: {
      return { color: 'default', label: status || '未扫描' };
    }
  }
}

async function loadSources() {
  loadingSources.value = true;
  try {
    sources.value = (await getPluginMarketSourcesApi()) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载索引源失败'));
  } finally {
    loadingSources.value = false;
  }
}

async function loadCatalog(refresh = false) {
  if (refresh) {
    refreshing.value = true;
  } else {
    loadingCatalog.value = true;
  }
  try {
    const res = await getPluginMarketCatalogApi(refresh);
    catalog.value = res?.plugins ?? [];
    sourceErrors.value = res?.source_errors ?? [];
    platform.value = res?.platform ?? '';
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载插件目录失败'));
  } finally {
    loadingCatalog.value = false;
    refreshing.value = false;
  }
}

async function loadInstalled() {
  loadingInstalled.value = true;
  try {
    installed.value = (await getPluginMarketInstalledApi()) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载已安装插件失败'));
  } finally {
    loadingInstalled.value = false;
  }
}

async function refreshAll() {
  if (refreshing.value) return;
  await Promise.all([
    loadSources(),
    loadCatalog(true),
    loadInstalled(),
  ]);
}

async function addSource() {
  const url = newSourceUrl.value.trim();
  if (!url) {
    message.warning('请输入索引源 URL');
    return;
  }
  if (addingSource.value) return;
  addingSource.value = true;
  try {
    const name = newSourceName.value.trim();
    const created = await addPluginMarketSourceApi({
      url,
      ...(name ? { name } : {}),
    });
    message.success(`已添加索引源：${created.name}`);
    newSourceUrl.value = '';
    newSourceName.value = '';
    await Promise.all([loadSources(), loadCatalog(true)]);
  } catch (e: any) {
    message.error(apiErrorMessage(e, '添加索引源失败'));
  } finally {
    addingSource.value = false;
  }
}

async function removeSource(id: string) {
  try {
    await deletePluginMarketSourceApi(id);
    message.success('已删除索引源');
    await Promise.all([loadSources(), loadCatalog(true)]);
  } catch (e: any) {
    message.error(apiErrorMessage(e, '删除索引源失败'));
  }
}

async function installPlugin(
  row: PluginMarketCatalogPlugin,
  update = false,
) {
  const key = pluginKey(row);
  if (busy[key]) return;
  busy[key] = true;
  try {
    const payload = { id: row.id, source_id: row.source_id };
    const res = update
      ? await updatePluginMarketPluginApi(payload)
      : await installPluginMarketPluginApi(payload);
    if (res?.permission_pending) {
      message.warning(
        res.message ||
          `已安装 ${row.name}，待批准权限：${(res.missing_permissions ?? []).join(', ')}`,
      );
    } else if (res?.reload_required) {
      message.warning(res.message || '已安装，需要重载或重启后生效');
    } else {
      message.success(update ? `已更新 ${row.name}` : `已安装 ${row.name}`);
    }
    await Promise.all([loadCatalog(false), loadInstalled()]);
  } catch (e: any) {
    message.error(
      apiErrorMessage(e, update ? '更新插件失败' : '安装插件失败'),
    );
  } finally {
    busy[key] = false;
  }
}

async function uninstallPlugin(id: string) {
  const key = `uninstall:${id}`;
  if (busy[key]) return;
  busy[key] = true;
  try {
    const res = await uninstallPluginMarketPluginApi(id);
    if (res?.reload_required) {
      message.warning(res.message || '插件文件已删除，请重启后完全生效');
    } else {
      message.success(`已卸载 ${id}`);
    }
    await Promise.all([loadCatalog(false), loadInstalled()]);
  } catch (e: any) {
    message.error(apiErrorMessage(e, '卸载插件失败'));
  } finally {
    busy[key] = false;
  }
}

onMounted(async () => {
  if (!authStore.me) {
    try {
      await authStore.fetchUserInfo();
    } catch {
      // ignore: page loads still surface API errors
    }
  }
  await Promise.all([
    loadSources(),
    loadCatalog(false),
    loadInstalled(),
  ]);
});
</script>

<template>
  <div class="p-4">
    <Alert
      class="mb-3"
      type="info"
      show-icon
      message="插件市场从外置索引源（JSON，schema 1）获取目录。安装时会校验当前平台、文件扩展名、大小限制与 SHA-256，并写入 plugins_ext/；受管插件仍需在“外置插件权限”页批准敏感权限。"
    />
    <Alert
      v-if="!canManage"
      class="mb-3"
      type="warning"
      show-icon
      message="当前账号为只读视图：仅 root 或具备 admin 权限的管理员可以添加/删除索引源、安装、更新和卸载插件。"
    />

    <Card title="插件市场" class="mb-4">
      <template #extra>
        <Space>
          <Tag v-if="platform">当前平台：{{ platform }}</Tag>
          <Button size="small" :loading="loadingSources || loadingCatalog" @click="refreshAll">
            刷新
          </Button>
        </Space>
      </template>

      <div class="mb-4">
        <div class="mb-2 text-base font-medium">索引源</div>
        <Space v-if="canManage" class="mb-3" wrap>
          <Input
            v-model:value="newSourceName"
            allow-clear
            placeholder="名称（可选）"
            style="width: 180px"
          />
          <Input
            v-model:value="newSourceUrl"
            allow-clear
            placeholder="索引 URL（仅 http/https）"
            style="width: 380px"
            @press-enter="addSource"
          />
          <Button type="primary" :loading="addingSource" @click="addSource">
            添加索引源
          </Button>
          <Button :loading="refreshing" @click="loadCatalog(true)">
            刷新目录
          </Button>
        </Space>
        <Table
          :data-source="sources"
          :loading="loadingSources"
          :pagination="false"
          :row-key="(record: PluginMarketSource) => record.id"
          :scroll="{ x: 900 }"
          size="small"
        >
          <Table.Column title="名称" width="220">
            <template #default="{ record }">
              <div class="font-medium">{{ record.name }}</div>
              <div class="mt-1 flex flex-wrap gap-1">
                <Tag>{{ record.id }}</Tag>
                <Tag v-if="record.default" color="blue">官方默认</Tag>
                <Tag :color="record.enabled ? 'green' : 'default'">
                  {{ record.enabled ? '已启用' : '已停用' }}
                </Tag>
              </div>
            </template>
          </Table.Column>
          <Table.Column title="索引 URL" width="420">
            <template #default="{ record }">
              <span class="break-all text-xs">{{ record.url }}</span>
            </template>
          </Table.Column>
          <Table.Column title="添加时间" width="160">
            <template #default="{ record }">
              <span class="text-xs text-gray-500">{{ formatTime(record.added_at) }}</span>
            </template>
          </Table.Column>
          <Table.Column title="操作" width="120">
            <template #default="{ record }">
              <Popconfirm
                v-if="canManage"
                title="确定删除该索引源？已安装的插件不会被删除。"
                @confirm="removeSource(record.id)"
              >
                <Button size="small" danger>删除</Button>
              </Popconfirm>
              <span v-else class="text-gray-400">只读</span>
            </template>
          </Table.Column>
        </Table>
      </div>

      <div v-if="sourceErrors.length > 0" class="mb-4">
        <Alert
          type="warning"
          show-icon
          message="部分索引源加载失败"
        >
          <template #description>
            <div
              v-for="err in sourceErrors"
              :key="err.source_id"
              class="mt-1 text-xs"
            >
              <span class="font-medium">{{ err.source_name || err.source_id }}</span>
              ：{{ err.error }}
            </div>
          </template>
        </Alert>
      </div>

      <div>
        <div class="mb-2 text-base font-medium">可用插件目录</div>
        <Spin :spinning="loadingCatalog">
          <Empty v-if="catalog.length === 0" description="暂无可用插件" />
          <div v-else class="grid gap-3 md:grid-cols-2 xl:grid-cols-3">
            <Card
              v-for="row in catalog"
              :key="pluginKey(row)"
              size="small"
            >
              <template #title>
                <div class="flex flex-wrap items-center gap-2">
                  <span>{{ row.name }}</span>
                  <Tag :color="row.kind === 'adapter' ? 'blue' : 'purple'">
                    {{ row.kind === 'adapter' ? '适配器' : '插件' }}
                  </Tag>
                  <span class="text-xs font-normal text-gray-400">
                    v{{ row.version }}
                  </span>
                </div>
              </template>
              <template #extra>
                <Tag v-if="row.update_available" color="orange">可更新</Tag>
                <Tag v-else-if="row.installed" color="green">已安装</Tag>
              </template>

              <div class="space-y-2 text-sm">
                <div class="min-h-10 text-gray-500">
                  {{ row.description || '暂无描述' }}
                </div>
                <div class="flex flex-wrap gap-1">
                  <Tag v-if="row.license">{{ row.license }}</Tag>
                  <Tag v-for="tag in row.tags" :key="tag">{{ tag }}</Tag>
                </div>
                <div class="flex flex-wrap gap-1">
                  <span class="text-xs text-gray-500">权限：</span>
                  <Tag
                    v-for="perm in row.permissions"
                    :key="perm"
                    :color="permColor(perm)"
                  >
                    {{ perm }}
                  </Tag>
                  <span
                    v-if="row.permissions.length === 0"
                    class="text-xs text-gray-400"
                  >
                    无声明
                  </span>
                </div>
                <div class="flex flex-wrap items-center gap-1 text-xs text-gray-500">
                  <span>来源：{{ row.source_name }}</span>
                  <span v-if="row.installed">
                    · 已装 v{{ row.installed_version || '?' }}
                  </span>
                </div>
                <div>
                  <Tag :color="row.asset_available ? 'green' : 'red'">
                    {{
                      row.asset_available
                        ? `当前平台可用 (${row.platform})`
                        : `当前平台无可用资产 (${row.platform})`
                    }}
                  </Tag>
                </div>
              </div>

              <div class="mt-3 border-t border-gray-200 pt-2 dark:border-gray-700">
                <Space v-if="canManage">
                  <Button
                    v-if="!row.installed"
                    size="small"
                    type="primary"
                    :disabled="!row.asset_available"
                    :loading="!!busy[pluginKey(row)]"
                    @click="installPlugin(row, false)"
                  >
                    安装
                  </Button>
                  <Button
                    v-if="row.installed && row.update_available"
                    size="small"
                    type="primary"
                    :disabled="!row.asset_available"
                    :loading="!!busy[pluginKey(row)]"
                    @click="installPlugin(row, true)"
                  >
                    更新到 v{{ row.version }}
                  </Button>
                  <Button
                    v-if="row.installed && !row.update_available"
                    size="small"
                    :loading="!!busy[pluginKey(row)]"
                    @click="installPlugin(row, false)"
                  >
                    重新安装
                  </Button>
                  <Popconfirm
                    v-if="row.installed"
                    title="确定卸载该插件？会删除 plugins_ext 下的插件文件。"
                    @confirm="uninstallPlugin(row.id)"
                  >
                    <Button
                      size="small"
                      danger
                      :loading="!!busy[`uninstall:${row.id}`]"
                    >
                      卸载
                    </Button>
                  </Popconfirm>
                </Space>
                <span v-else class="text-xs text-gray-400">只读</span>
              </div>
            </Card>
          </div>
        </Spin>
      </div>
    </Card>

    <Card title="已安装插件">
      <template #extra>
        <Button size="small" :loading="loadingInstalled" @click="loadInstalled">
          刷新
        </Button>
      </template>

      <Alert
        v-if="pendingInstalled.length > 0"
        class="mb-3"
        type="warning"
        show-icon
        message="有已安装插件正在等待敏感权限批准"
      >
        <template #description>
          <div class="text-xs">
            请前往「外置插件权限」页面批准以下插件的权限：
            <span
              v-for="p in pendingInstalled"
              :key="p.id"
              class="ml-1 font-medium"
            >
              {{ p.id }}（{{ (p.missing_permissions ?? []).join(', ') || '待批准' }}）
            </span>
          </div>
        </template>
      </Alert>

      <Table
        :data-source="installed"
        :loading="loadingInstalled"
        :pagination="false"
        :row-key="(record: PluginMarketInstalled) => record.id"
        :scroll="{ x: 1100 }"
        size="small"
      >
        <Table.Column title="插件" width="220">
          <template #default="{ record }">
            <div class="font-medium">{{ record.name || record.id }}</div>
            <div class="mt-1 flex flex-wrap items-center gap-1">
              <Tag :color="record.kind === 'adapter' ? 'blue' : 'purple'">
                {{ record.kind === 'adapter' ? '适配器' : '插件' }}
              </Tag>
              <span class="text-xs text-gray-400">v{{ record.version }}</span>
              <Tag v-if="record.loaded" color="green">已加载</Tag>
            </div>
          </template>
        </Table.Column>
        <Table.Column title="来源 / 资产" width="160">
          <template #default="{ record }">
            <div class="text-xs">{{ record.source_id }}</div>
            <div class="mt-1 text-xs text-gray-400">{{ record.asset }}</div>
          </template>
        </Table.Column>
        <Table.Column title="文件" width="300">
          <template #default="{ record }">
            <div class="break-all text-xs text-gray-500">{{ record.path }}</div>
            <div class="mt-1 flex flex-wrap gap-1">
              <Tag :color="record.file_exists ? 'green' : 'red'">
                {{ record.file_exists ? '文件存在' : '文件缺失' }}
              </Tag>
              <Tag v-if="record.reload_required" color="orange">
                需重载/重启生效
              </Tag>
            </div>
          </template>
        </Table.Column>
        <Table.Column title="权限状态" width="260">
          <template #default="{ record }">
            <div class="flex flex-wrap items-center gap-1">
              <Tag :color="permissionStatusMeta(record.permission_status).color">
                {{ permissionStatusMeta(record.permission_status).label }}
              </Tag>
              <Tag v-if="record.permission_pending" color="orange">待批准</Tag>
            </div>
            <div
              v-if="(record.missing_permissions ?? []).length > 0"
              class="mt-1 text-xs text-orange-500"
            >
              缺少：{{ record.missing_permissions.join(', ') }}
            </div>
            <div
              v-if="record.message || record.error"
              class="mt-1 text-xs"
              :class="record.error ? 'text-red-500' : 'text-gray-500'"
            >
              {{ record.error || record.message }}
            </div>
          </template>
        </Table.Column>
        <Table.Column title="安装时间" width="160">
          <template #default="{ record }">
            <span class="text-xs text-gray-500">{{ formatTime(record.installed_at) }}</span>
          </template>
        </Table.Column>
        <Table.Column title="操作" width="120">
          <template #default="{ record }">
            <Popconfirm
              v-if="canManage"
              title="确定卸载该插件？"
              @confirm="uninstallPlugin(record.id)"
            >
              <Button
                size="small"
                danger
                :loading="!!busy[`uninstall:${record.id}`]"
              >
                卸载
              </Button>
            </Popconfirm>
            <span v-else class="text-gray-400">只读</span>
          </template>
        </Table.Column>
      </Table>
    </Card>
  </div>
</template>
