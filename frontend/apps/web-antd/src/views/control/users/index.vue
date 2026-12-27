<script setup lang="ts">
import type { GroupInfo, IMIdentity, UserDetail, UserListRow } from '#/api';

import { computed, onMounted, reactive, ref } from 'vue';

import {
  Alert,
  Button,
  Card,
  Descriptions,
  DescriptionsItem,
  Divider,
  Drawer,
  Empty,
  Form,
  FormItem,
  Input,
  InputPassword,
  message,
  Modal,
  Popconfirm,
  Select,
  Spin,
  Switch,
  Table,
  Tag,
} from 'ant-design-vue';

import {
  apiErrorMessage,
  approveUserApi,
  bindUserIMIdentityApi,
  createUserApi,
  deleteLegacyUserApi,
  disableUserApi,
  enableUserApi,
  getGroupsApi,
  getUserApi,
  getUserIMIdentitiesApi,
  getUsersApi,
  patchUserApi,
  resetUserPasswordApi,
  unbindUserIMIdentityApi,
} from '#/api';
import { useAuthStore } from '#/store';

import { formatTime } from '../shared';

defineOptions({ name: 'ControlUsers' });

const authStore = useAuthStore();
const isRootActor = computed(() => authStore.isRoot);

const users = ref<UserListRow[]>([]);
const groups = ref<GroupInfo[]>([]);
const loadingUsers = ref(false);

const groupOptions = computed(() => {
  if (groups.value.length > 0) {
    return groups.value.map((g) => ({ label: g.name, value: g.name }));
  }
  return [
    { label: 'viewer', value: 'viewer' },
    { label: 'op', value: 'op' },
    { label: 'super', value: 'super' },
  ];
});

const createModal = reactive({
  open: false,
  saving: false,
  name: '',
  password: '',
  group: 'viewer',
});

const editModal = reactive({
  open: false,
  saving: false,
  id: '' as number | string,
  username: '',
  display_name: '',
  group: 'viewer',
  status: 'active',
  disabled: false,
  is_root: false,
  targetIsRoot: false,
});

const resetModal = reactive({
  open: false,
  saving: false,
  id: '' as number | string,
  username: '',
  password: '',
});

const detail = reactive({
  open: false,
  loading: false,
  record: null as null | UserDetail,
  ims: [] as IMIdentity[],
  binding: false,
  bindPlatform: '',
  bindIMUserID: '',
  bindNickname: '',
});

const STATUS_OPTIONS = [
  { label: '正常（active）', value: 'active' },
  { label: '待审批（pending）', value: 'pending' },
  { label: '已拒绝（rejected）', value: 'rejected' },
];

function uid(record: UserListRow): number | string {
  return record.id ?? record.name;
}

function isRootRecord(record: UserListRow) {
  return Boolean(record.isRoot) || record.name === 'root';
}

function statusInfo(record: UserListRow) {
  if (record.disabled) return { color: 'red', text: '已禁用' };
  switch (record.status) {
    case 'pending': {
      return { color: 'orange', text: '待审批' };
    }
    case 'rejected': {
      return { color: 'red', text: '已拒绝' };
    }
    default: {
      return { color: 'green', text: '正常' };
    }
  }
}

async function loadUsers() {
  loadingUsers.value = true;
  try {
    users.value = (await getUsersApi()) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载用户列表失败'));
  } finally {
    loadingUsers.value = false;
  }
}

async function loadGroups() {
  try {
    groups.value = (await getGroupsApi()) ?? [];
  } catch {
    groups.value = [];
  }
}

onMounted(() => {
  void loadUsers();
  void loadGroups();
});

// ---- create ----

function openCreate() {
  Object.assign(createModal, {
    open: true,
    saving: false,
    name: '',
    password: '',
    group: 'viewer',
  });
}

async function submitCreate() {
  const name = createModal.name.trim();
  if (!name) {
    message.warning('请输入用户名');
    return;
  }
  if (createModal.password && createModal.password.length < 6) {
    message.warning('密码至少 6 位（可留空，由用户后续通过 IM 绑定或管理员重置）');
    return;
  }
  createModal.saving = true;
  try {
    await createUserApi({
      group: createModal.group,
      name,
      password: createModal.password || undefined,
    });
    message.success('用户已创建');
    createModal.open = false;
    await loadUsers();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '创建用户失败'));
  } finally {
    createModal.saving = false;
  }
}

// ---- edit ----

function openEdit(record: UserListRow) {
  const targetIsRoot = isRootRecord(record);
  Object.assign(editModal, {
    open: true,
    saving: false,
    id: uid(record),
    username: record.name,
    display_name: record.displayName ?? '',
    group: record.group ?? 'viewer',
    status: record.status || 'active',
    disabled: Boolean(record.disabled),
    is_root: targetIsRoot,
    targetIsRoot,
  });
}

async function submitEdit() {
  const payload: Record<string, any> = {
    disabled: editModal.disabled,
    display_name: editModal.display_name.trim(),
    group: editModal.group,
    status: editModal.status,
  };
  if (isRootActor.value && !editModal.targetIsRoot) {
    payload.is_root = editModal.is_root;
  }
  editModal.saving = true;
  try {
    await patchUserApi(editModal.id, payload);
    message.success('用户已更新');
    editModal.open = false;
    await loadUsers();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '更新用户失败'));
  } finally {
    editModal.saving = false;
  }
}

// ---- disable / enable / approve / reset ----

async function setDisabled(record: UserListRow, disabled: boolean) {
  try {
    if (disabled) await disableUserApi(uid(record));
    else await enableUserApi(uid(record));
    message.success(disabled ? '用户已禁用' : '用户已启用');
    await loadUsers();
  } catch (e: any) {
    message.error(apiErrorMessage(e, disabled ? '禁用用户失败' : '启用用户失败'));
  }
}

async function approve(record: UserListRow) {
  try {
    await approveUserApi(uid(record), 'active');
    message.success('已审批通过');
    await loadUsers();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '审批失败'));
  }
}

function openReset(record: UserListRow) {
  Object.assign(resetModal, {
    open: true,
    saving: false,
    id: uid(record),
    username: record.name,
    password: '',
  });
}

async function submitReset() {
  if (resetModal.password.length < 6) {
    message.warning('新密码至少 6 位');
    return;
  }
  resetModal.saving = true;
  try {
    await resetUserPasswordApi(resetModal.id, resetModal.password);
    message.success('密码已重置');
    resetModal.open = false;
    resetModal.password = '';
  } catch (e: any) {
    message.error(apiErrorMessage(e, '重置密码失败'));
  } finally {
    resetModal.saving = false;
  }
}

async function removeUser(record: UserListRow) {
  try {
    await deleteLegacyUserApi(record.name);
    message.success('用户已删除');
    await loadUsers();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '删除用户失败'));
  }
}

// ---- detail & IM identities ----

function detailId(): number | string {
  return detail.record?.id ?? '';
}

async function loadDetailIMs() {
  if (!detailId()) return;
  try {
    detail.ims = (await getUserIMIdentitiesApi(detailId())) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载用户 IM 身份失败'));
  }
}

async function openDetail(record: UserListRow) {
  const id = uid(record);
  Object.assign(detail, {
    open: true,
    loading: true,
    record: null,
    ims: [],
    binding: false,
    bindPlatform: '',
    bindIMUserID: '',
    bindNickname: '',
  });
  try {
    const [u, ids] = await Promise.all([
      getUserApi(id),
      getUserIMIdentitiesApi(id),
    ]);
    detail.record = u;
    detail.ims = ids ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载用户详情失败'));
  } finally {
    detail.loading = false;
  }
}

async function submitBindIM() {
  const platform = detail.bindPlatform.trim();
  const imUserID = detail.bindIMUserID.trim();
  if (!platform || !imUserID) {
    message.warning('请填写 IM 平台与 IM 用户 ID');
    return;
  }
  detail.binding = true;
  try {
    await bindUserIMIdentityApi(detailId(), {
      im_user_id: imUserID,
      nickname: detail.bindNickname.trim() || undefined,
      platform,
    });
    message.success('IM 身份已绑定');
    detail.bindPlatform = '';
    detail.bindIMUserID = '';
    detail.bindNickname = '';
    await loadDetailIMs();
    await loadUsers();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '绑定 IM 身份失败'));
  } finally {
    detail.binding = false;
  }
}

async function unbindIM(ident: IMIdentity) {
  try {
    await unbindUserIMIdentityApi(detailId(), ident.platform, ident.im_user_id);
    message.success('IM 身份已解绑');
    await loadDetailIMs();
    await loadUsers();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '解绑 IM 身份失败'));
  }
}
</script>

<template>
  <div class="p-4">
    <Card :bordered="false" title="用户管理（本地账号）">
      <template #extra>
        <Button class="mr-2" size="small" @click="loadUsers">刷新</Button>
        <Button size="small" type="primary" @click="openCreate">新建用户</Button>
      </template>

      <Alert
        class="mb-3"
        type="info"
        show-icon
        message="本地账号存放在数据库中：可查看详情、编辑显示名/用户组/状态、启用/禁用、审批待审核注册、重置密码以及管理 IM 身份绑定。用户组权限（菜单/接口权限码）请在「用户与用户组」页面维护。"
      />

      <Table
        :data-source="users"
        :loading="loadingUsers"
        :pagination="{ pageSize: 20, showSizeChanger: true }"
        :row-key="(record: UserListRow) => record.id ?? record.name"
        size="small"
      >
        <Table.Column title="ID" width="70">
          <template #default="{ record }">
            {{ record.id ?? '-' }}
          </template>
        </Table.Column>
        <Table.Column title="用户名" data-index="name" />
        <Table.Column title="显示名">
          <template #default="{ record }">
            {{ record.displayName || '-' }}
          </template>
        </Table.Column>
        <Table.Column title="用户组" data-index="group" width="100" />
        <Table.Column title="角色" width="90">
          <template #default="{ record }">
            <Tag v-if="isRootRecord(record)" color="gold">root</Tag>
            <Tag v-else>普通</Tag>
          </template>
        </Table.Column>
        <Table.Column title="状态" width="100">
          <template #default="{ record }">
            <Tag :color="statusInfo(record).color">
              {{ statusInfo(record).text }}
            </Tag>
          </template>
        </Table.Column>
        <Table.Column title="IM 绑定" width="90">
          <template #default="{ record }">
            {{ record.bindings?.length ?? 0 }}
          </template>
        </Table.Column>
        <Table.Column title="创建时间" width="170">
          <template #default="{ record }">
            {{ formatTime(record.createdAt) }}
          </template>
        </Table.Column>
        <Table.Column title="操作" :width="380">
          <template #default="{ record }">
            <div class="flex flex-wrap items-center gap-1">
              <Button size="small" @click="openDetail(record)">详情</Button>
              <Button size="small" @click="openEdit(record)">编辑</Button>
              <Button
                v-if="record.status === 'pending'"
                size="small"
                type="primary"
                @click="approve(record)"
              >
                审批通过
              </Button>
              <Button
                v-if="!isRootRecord(record)"
                :danger="!record.disabled"
                size="small"
                @click="setDisabled(record, !record.disabled)"
              >
                {{ record.disabled ? '启用' : '禁用' }}
              </Button>
              <Button size="small" @click="openReset(record)">重置密码</Button>
              <Popconfirm
                v-if="!isRootRecord(record)"
                title="确定删除该用户？此操作不可恢复。"
                @confirm="removeUser(record)"
              >
                <Button danger size="small">删除</Button>
              </Popconfirm>
            </div>
          </template>
        </Table.Column>
      </Table>
    </Card>

    <!-- 新建用户 -->
    <Modal
      v-model:open="createModal.open"
      :confirm-loading="createModal.saving"
      ok-text="创建"
      title="新建用户"
      @ok="submitCreate"
    >
      <Form layout="vertical">
        <FormItem label="用户名" required>
          <Input
            v-model:value="createModal.name"
            autocomplete="off"
            placeholder="唯一登录名"
          />
        </FormItem>
        <FormItem label="初始密码">
          <InputPassword
            v-model:value="createModal.password"
            autocomplete="new-password"
            placeholder="可留空（由 .auth bind 或管理员后续设置），填写则至少 6 位"
          />
        </FormItem>
        <FormItem label="用户组" required>
          <Select
            v-model:value="createModal.group"
            :options="groupOptions"
          />
        </FormItem>
      </Form>
    </Modal>

    <!-- 编辑用户 -->
    <Modal
      v-model:open="editModal.open"
      :confirm-loading="editModal.saving"
      ok-text="保存"
      :title="`编辑用户：${editModal.username}`"
      width="560px"
      @ok="submitEdit"
    >
      <Form layout="vertical">
        <div class="grid grid-cols-2 gap-3">
          <FormItem label="显示名">
            <Input v-model:value="editModal.display_name" placeholder="可留空" />
          </FormItem>
          <FormItem label="用户组" required>
            <Select v-model:value="editModal.group" :options="groupOptions" />
          </FormItem>
          <FormItem label="账号状态">
            <Select v-model:value="editModal.status" :options="STATUS_OPTIONS" />
          </FormItem>
          <FormItem label="禁用账号">
            <Switch
              v-model:checked="editModal.disabled"
              :disabled="editModal.targetIsRoot"
              checked-children="禁用"
              un-checked-children="正常"
            />
          </FormItem>
        </div>
        <FormItem v-if="isRootActor && !editModal.targetIsRoot" label="root 权限">
          <Switch
            v-model:checked="editModal.is_root"
            checked-children="root"
            un-checked-children="普通账号"
          />
        </FormItem>
        <p class="text-xs text-gray-500">
          禁用、状态与用户组变更会立即影响该用户的登录与菜单权限；root 账号不可禁用。
        </p>
      </Form>
    </Modal>

    <!-- 重置密码 -->
    <Modal
      v-model:open="resetModal.open"
      :confirm-loading="resetModal.saving"
      ok-text="重置密码"
      :title="`重置密码：${resetModal.username}`"
      @ok="submitReset"
    >
      <Form layout="vertical">
        <FormItem label="新密码" required>
          <InputPassword
            v-model:value="resetModal.password"
            autocomplete="new-password"
            placeholder="至少 6 位"
          />
        </FormItem>
      </Form>
    </Modal>

    <!-- 用户详情 -->
    <Drawer
      v-model:open="detail.open"
      :title="
        detail.record
          ? `用户详情：${detail.record.username} (#${detail.record.id})`
          : '用户详情'
      "
      width="640"
    >
      <div v-if="detail.loading" class="flex justify-center py-10">
        <Spin />
      </div>
      <template v-else-if="detail.record">
        <Descriptions bordered :column="1" size="small">
          <DescriptionsItem label="ID">{{ detail.record.id }}</DescriptionsItem>
          <DescriptionsItem label="用户名">
            {{ detail.record.username }}
          </DescriptionsItem>
          <DescriptionsItem label="显示名">
            {{ detail.record.display_name || '-' }}
          </DescriptionsItem>
          <DescriptionsItem label="用户组">
            {{ detail.record.group || '-' }}
          </DescriptionsItem>
          <DescriptionsItem label="角色">
            <Tag v-if="detail.record.is_root" color="gold">root</Tag>
            <Tag v-else>普通账号</Tag>
          </DescriptionsItem>
          <DescriptionsItem label="状态">
            <Tag :color="detail.record.disabled ? 'red' : detail.record.status === 'pending' ? 'orange' : 'green'">
              {{
                detail.record.disabled
                  ? '已禁用'
                  : detail.record.status === 'pending'
                    ? '待审批'
                    : detail.record.status || 'active'
              }}
            </Tag>
          </DescriptionsItem>
          <DescriptionsItem label="是否已设密码">
            {{ detail.record.has_password ? '是' : '否' }}
          </DescriptionsItem>
          <DescriptionsItem label="创建时间">
            {{ formatTime(detail.record.created_at) }}
          </DescriptionsItem>
          <DescriptionsItem label="更新时间">
            {{ formatTime(detail.record.updated_at) }}
          </DescriptionsItem>
          <DescriptionsItem label="最近登录">
            {{ formatTime(detail.record.last_login_at) }}
          </DescriptionsItem>
        </Descriptions>

        <Divider orientation="left" plain>IM 身份绑定</Divider>
        <Table
          :data-source="detail.ims"
          :pagination="false"
          :row-key="(record: IMIdentity) => `${record.platform}:${record.im_user_id}`"
          size="small"
        >
          <Table.Column title="平台" data-index="platform" />
          <Table.Column title="IM 用户 ID" data-index="im_user_id" />
          <Table.Column title="昵称" data-index="nickname" />
          <Table.Column title="绑定时间" width="150">
            <template #default="{ record }">
              {{ formatTime(record.bound_at) }}
            </template>
          </Table.Column>
          <Table.Column title="操作" width="80">
            <template #default="{ record }">
              <Popconfirm
                title="确定解绑该 IM 身份？"
                @confirm="unbindIM(record)"
              >
                <Button danger size="small">解绑</Button>
              </Popconfirm>
            </template>
          </Table.Column>
        </Table>
        <Empty
          v-if="detail.ims.length === 0"
          description="该用户暂无 IM 身份绑定"
        />

        <Form class="mt-4" layout="vertical">
          <div class="grid grid-cols-3 gap-3">
            <FormItem label="IM 平台">
              <Input
                v-model:value="detail.bindPlatform"
                placeholder="如 qq / telegram"
              />
            </FormItem>
            <FormItem label="IM 用户 ID">
              <Input v-model:value="detail.bindIMUserID" placeholder="平台唯一 ID" />
            </FormItem>
            <FormItem label="昵称">
              <Input v-model:value="detail.bindNickname" placeholder="可选" />
            </FormItem>
          </div>
          <div>
            <Button
              :loading="detail.binding"
              size="small"
              type="primary"
              @click="submitBindIM"
            >
              为该用户绑定 IM 身份
            </Button>
          </div>
        </Form>
      </template>
      <Empty v-else description="暂无数据" />
    </Drawer>
  </div>
</template>
