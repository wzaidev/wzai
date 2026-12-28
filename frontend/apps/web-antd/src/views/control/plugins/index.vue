<script setup lang="ts">
import type { ExternalPluginInfo } from '#/api';

import { computed, onMounted, reactive, ref } from 'vue';

import {
  Alert,
  Button,
  Card,
  Checkbox,
  CheckboxGroup,
  message,
  Popconfirm,
  Space,
  Table,
  Tag,
} from 'ant-design-vue';

import {
  apiErrorMessage,
  getExternalPluginsApi,
  grantExternalPluginPermissionsApi,
  reloadExternalPluginsApi,
  revokeExternalPluginPermissionsApi,
} from '#/api';
import { useAuthStore } from '#/store';

import { formatTime } from '../shared';

defineOptions({ name: 'ControlPlugins' });

const SENSITIVE_PERMISSIONS = new Set(['terminal', 'network', 'filesystem']);

const STATUS_META: Record<string, { color: string; label: string }> = {
  denied: { color: 'red', label: '已拒绝' },
  disabled: { color: 'default', label: '已禁用' },
  error: { color: 'volcano', label: '错误' },
  granted: { color: 'green', label: '已授权' },
  pending: { color: 'orange', label: '待批准' },
};

const authStore = useAuthStore();
const canManage = computed(
  () => authStore.isRoot || authStore.hasPerm('admin'),
);

const loading = ref(false);
const reloading = ref(false);
const plugins = ref<ExternalPluginInfo[]>([]);
const selection = reactive<Record<string, string[]>>({});
const busy = reactive<Record<string, boolean>>({});

function statusMeta(status?: string) {
  return (
    STATUS_META[status ?? ''] ?? {
      color: 'default',
      label: status || '未知',
    }
  );
}

function sensitiveRequested(p: ExternalPluginInfo) {
  return (p.requested_permissions ?? []).filter((perm) =>
    SENSITIVE_PERMISSIONS.has(perm),
  );
}

function isGranted(p: ExternalPluginInfo, perm: string) {
  return (p.granted_permissions ?? []).includes(perm);
}

function pendingPermissions(p: ExternalPluginInfo) {
  return sensitiveRequested(p).filter((perm) => !isGranted(p, perm));
}

function missingPermissions(p: ExternalPluginInfo) {
  const missing = (p.missing_permissions ?? []).filter(
    (perm) => !isGranted(p, perm),
  );
  if (missing.length > 0) return missing;
  return pendingPermissions(p);
}

function applyList(list: ExternalPluginInfo[]) {
  plugins.value = list ?? [];
  for (const p of plugins.value) {
    selection[p.name] = missingPermissions(p);
  }
}

async function load() {
  loading.value = true;
  try {
    const list = (await getExternalPluginsApi()) ?? [];
    applyList(list);
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载外置插件状态失败'));
  } finally {
    loading.value = false;
  }
}

async function doGrant(record: ExternalPluginInfo, perms: string[]) {
  const permissions = Array.from(new Set(perms)).filter(Boolean);
  if (permissions.length === 0) {
    message.warning('请先选择要批准的权限');
    return;
  }
  if (busy[record.name]) return;
  busy[record.name] = true;
  try {
    const updated = await grantExternalPluginPermissionsApi(
      record.name,
      permissions,
    );
    if (updated?.message) {
      message.warning(updated.message);
    } else {
      message.success(
        `已批准 ${record.name} 的权限：${permissions.join(', ')}`,
      );
    }
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '批准权限失败'));
  } finally {
    busy[record.name] = false;
  }
}

function grantSelected(record: ExternalPluginInfo) {
  void doGrant(record, selection[record.name] ?? []);
}

function grantAll(record: ExternalPluginInfo) {
  void doGrant(record, pendingPermissions(record));
}

async function revokeAll(record: ExternalPluginInfo) {
  if (busy[record.name]) return;
  busy[record.name] = true;
  try {
    const updated = await revokeExternalPluginPermissionsApi(record.name, []);
    if (updated?.reload_required) {
      message.warning(
        updated.message || '已撤销权限，请重载插件或重启后生效',
      );
    } else {
      message.success(`已撤销 ${record.name} 的全部已授权权限`);
    }
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '撤销权限失败'));
  } finally {
    busy[record.name] = false;
  }
}

async function reloadAll() {
  if (reloading.value) return;
  reloading.value = true;
  try {
    const list = (await reloadExternalPluginsApi()) ?? [];
    applyList(list);
    message.success(`已重新扫描，共 ${list.length} 个外置插件`);
  } catch (e: any) {
    message.error(apiErrorMessage(e, '重载外置插件失败'));
  } finally {
    reloading.value = false;
  }
}

onMounted(async () => {
  if (!authStore.me) {
    try {
      await authStore.fetchUserInfo();
    } catch {
      // ignore: load() will surface the API error (e.g. 401)
    }
  }
  await load();
});
</script>

<template>
  <div class="p-4">
    <Card title="外置插件权限管理">
      <template #extra>
        <Space>
          <Button size="small" :loading="loading" @click="load">刷新</Button>
          <Button
            v-if="canManage"
            size="small"
            type="primary"
            :loading="reloading"
            @click="reloadAll"
          >
            重载外置插件
          </Button>
        </Space>
      </template>

      <Alert
        class="mb-3"
        type="info"
        show-icon
        message="外置插件在 plugin.register 中声明权限；terminal / network / filesystem 等敏感权限必须由管理员显式批准。批准后会自动重载已批准但尚未加载的插件；撤销权限对已加载插件需重载或重启后生效。"
      />
      <Alert
        v-if="!canManage"
        class="mb-3"
        type="warning"
        show-icon
        message="当前账号为只读视图：仅 root 或具备 admin 权限的管理员可以批准、撤销敏感权限和重载外置插件。"
      />

      <Table
        :data-source="plugins"
        :loading="loading"
        :pagination="false"
        :row-key="(record: ExternalPluginInfo) => record.name"
        :scroll="{ x: 1200 }"
        size="small"
      >
        <Table.Column title="插件" width="230">
          <template #default="{ record }">
            <div class="font-medium">{{ record.name }}</div>
            <div class="mt-1 flex flex-wrap items-center gap-1">
              <Tag :color="record.kind === 'adapter' ? 'blue' : 'purple'">
                {{ record.kind === 'adapter' ? '适配器' : '插件' }}
              </Tag>
              <span v-if="record.version" class="text-xs text-gray-400">
                v{{ record.version }}
              </span>
            </div>
            <div
              v-if="record.path"
              class="mt-1 break-all text-xs text-gray-400"
            >
              {{ record.path }}
            </div>
          </template>
        </Table.Column>

        <Table.Column title="状态" width="100">
          <template #default="{ record }">
            <Tag :color="statusMeta(record.status).color">
              {{ statusMeta(record.status).label }}
            </Tag>
          </template>
        </Table.Column>

        <Table.Column title="加载" width="90">
          <template #default="{ record }">
            <Tag :color="record.loaded ? 'green' : 'default'">
              {{ record.loaded ? '已加载' : '未加载' }}
            </Tag>
          </template>
        </Table.Column>

        <Table.Column title="申请权限 / 已授权" width="280">
          <template #default="{ record }">
            <div>
              <span class="text-gray-500">申请权限：</span>
              <template v-if="sensitiveRequested(record).length > 0">
                <Tag
                  v-for="perm in sensitiveRequested(record)"
                  :key="perm"
                  :color="
                    isGranted(record, perm)
                      ? 'green'
                      : record.status === 'pending'
                        ? 'orange'
                        : 'default'
                  "
                >
                  {{ perm }}
                </Tag>
              </template>
              <span v-else class="text-gray-400">无敏感权限</span>
            </div>
            <div
              v-if="(record.granted_permissions ?? []).length > 0"
              class="mt-1"
            >
              <span class="text-gray-500">已授权：</span>
              <Tag
                v-for="perm in record.granted_permissions"
                :key="perm"
                color="green"
              >
                {{ perm }}
              </Tag>
            </div>
            <div
              v-if="missingPermissions(record).length > 0"
              class="mt-1 text-xs text-orange-500"
            >
              待批准：{{ missingPermissions(record).join(', ') }}
            </div>
          </template>
        </Table.Column>

        <Table.Column title="说明" width="260">
          <template #default="{ record }">
            <div v-if="record.error" class="text-red-500">
              {{ record.error }}
            </div>
            <div v-else-if="record.reason" class="text-gray-500">
              {{ record.reason }}
            </div>
            <div v-else class="text-gray-400">-</div>
            <div v-if="record.approved_by" class="text-xs text-gray-400">
              批准人：{{ record.approved_by }}
              {{ formatTime(record.approved_at) }}
            </div>
            <div v-if="record.revoked_by" class="text-xs text-gray-400">
              撤销人：{{ record.revoked_by }}
              {{ formatTime(record.revoked_at) }}
            </div>
            <div v-if="record.message" class="mt-1 text-xs text-orange-500">
              {{ record.message }}
            </div>
          </template>
        </Table.Column>

        <Table.Column title="操作" :width="400">
          <template #default="{ record }">
            <div v-if="canManage" class="flex flex-col gap-2">
              <div v-if="pendingPermissions(record).length > 0">
                <CheckboxGroup
                  v-model:value="selection[record.name]"
                  class="flex flex-wrap gap-1"
                >
                  <Checkbox
                    v-for="perm in pendingPermissions(record)"
                    :key="perm"
                    :value="perm"
                  >
                    {{ perm }}
                  </Checkbox>
                </CheckboxGroup>
                <Space class="mt-1" wrap>
                  <Button
                    size="small"
                    type="primary"
                    :loading="busy[record.name]"
                    :disabled="(selection[record.name] ?? []).length === 0"
                    @click="grantSelected(record)"
                  >
                    批准所选
                  </Button>
                  <Button
                    size="small"
                    :loading="busy[record.name]"
                    @click="grantAll(record)"
                  >
                    全部批准
                  </Button>
                </Space>
              </div>
              <Space wrap>
                <Popconfirm
                  v-if="(record.granted_permissions ?? []).length > 0"
                  title="确定撤销该插件的全部已授权权限？"
                  @confirm="revokeAll(record)"
                >
                  <Button
                    size="small"
                    danger
                    :loading="busy[record.name]"
                  >
                    撤销授权
                  </Button>
                </Popconfirm>
                <Button
                  v-if="record.status === 'granted' && !record.loaded"
                  size="small"
                  :loading="reloading"
                  @click="reloadAll"
                >
                  重载生效
                </Button>
              </Space>
            </div>
            <span v-else class="text-gray-400">只读</span>
          </template>
        </Table.Column>
      </Table>
    </Card>
  </div>
</template>
