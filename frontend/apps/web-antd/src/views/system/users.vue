<script setup lang="ts">
import { onMounted, ref } from 'vue';
import {
  Button,
  Card,
  Checkbox,
  CheckboxGroup,
  Col,
  Divider,
  Form,
  FormItem,
  Input,
  InputPassword,
  message,
  Modal,
  Popconfirm,
  Row,
  Select,
  Switch,
  Table,
  Tag,
} from 'ant-design-vue';

import { requestClient } from '#/api/request';

// ---------- types ----------
interface UserRec {
  name: string;
  group: string;
  hasPassword: boolean;
  createdAt: string;
  bindings: Array<{
    adapter: string;
    userID: string;
    nickname?: string;
  }>;
}

interface GroupRec {
  name: string;
  perms: string[];
  builtIn: boolean;
  rotation: boolean;
}

interface SessionRec {
  token: string;
  userName: string;
  expiresAt: string;
  remaining: number;
}

// 权限列表（与后端 guard 保持一致）
const ALL_PERMS = [
  { label: '运行概览 overview', value: 'overview' },
  { label: '插件管理 plugins', value: 'plugins' },
  { label: '配置中心 config', value: 'config' },
  { label: '缓存管理 cache', value: 'cache' },
  { label: '文件管理 files', value: 'files' },
  { label: '日志 logs', value: 'logs' },
  { label: '适配器 adapters', value: 'adapters' },
  { label: 'AI 服务 ai', value: 'ai' },
  { label: '框架配置 framework', value: 'framework' },
  { label: '事件总线 bus', value: 'bus' },
  { label: '用户管理 admin', value: 'admin' },
  { label: '全部 (*)', value: '*' },
];

// ---------- state ----------
const users = ref<UserRec[]>([]);
const groups = ref<GroupRec[]>([]);
const sessions = ref<SessionRec[]>([]);
const loadingUsers = ref(false);
const loadingGroups = ref(false);
const loadingSessions = ref(false);

// user modal
const showUserModal = ref(false);
const userForm = ref({ name: '', password: '', group: 'viewer' });
const userModalTitle = ref('新建用户');
const setPasswordTarget = ref<null | string>(null);
const newPassword = ref('');

// group modal
const showGroupModal = ref(false);
const groupForm = ref<{ name: string; perms: string[]; rotation: boolean }>({
  name: '',
  perms: [],
  rotation: false,
});
const groupModalTitle = ref('新建用户组');

// ---------- loaders ----------
async function loadUsers() {
  loadingUsers.value = true;
  try {
    users.value = await requestClient.get('/users');
  } catch (e: any) {
    message.error(`加载用户失败: ${e?.message ?? e}`);
  } finally {
    loadingUsers.value = false;
  }
}

async function loadGroups() {
  loadingGroups.value = true;
  try {
    groups.value = await requestClient.get('/groups');
  } catch (e: any) {
    message.error(`加载用户组失败: ${e?.message ?? e}`);
  } finally {
    loadingGroups.value = false;
  }
}

async function loadSessions() {
  loadingSessions.value = true;
  try {
    sessions.value = await requestClient.get('/sessions');
  } catch (e: any) {
    message.error(`加载会话失败: ${e?.message ?? e}`);
  } finally {
    loadingSessions.value = false;
  }
}

onMounted(() => {
  void loadUsers();
  void loadGroups();
  void loadSessions();
});

// ---------- user ops ----------
function openCreateUser() {
  userForm.value = { name: '', password: '', group: 'viewer' };
  userModalTitle.value = '新建用户';
  showUserModal.value = true;
}

async function submitUser() {
  try {
    await requestClient.post('/users', userForm.value);
    message.success('已创建');
    showUserModal.value = false;
    await loadUsers();
  } catch (e: any) {
    message.error(`创建失败: ${e?.message ?? e}`);
  }
}

async function removeUser(name: string) {
  try {
    await requestClient.delete(`/users/${encodeURIComponent(name)}`);
    message.success('已删除');
    await Promise.all([loadUsers(), loadSessions()]);
  } catch (e: any) {
    message.error(`删除失败: ${e?.message ?? e}`);
  }
}

async function submitSetPassword() {
  if (!setPasswordTarget.value) return;
  try {
    await requestClient.post(
      `/users/${encodeURIComponent(setPasswordTarget.value)}/password`,
      { password: newPassword.value },
    );
    message.success('密码已更新');
    setPasswordTarget.value = null;
    newPassword.value = '';
    await loadUsers();
  } catch (e: any) {
    message.error(`更新失败: ${e?.message ?? e}`);
  }
}

async function changeUserGroup(name: string, group: string) {
  try {
    await requestClient.post(`/users/${encodeURIComponent(name)}/group`, {
      group,
    });
    message.success('用户组已更新');
    await loadUsers();
  } catch (e: any) {
    message.error(`更新失败: ${e?.message ?? e}`);
  }
}

async function unbindUser(name: string, adapter: string) {
  try {
    await requestClient.post(`/users/${encodeURIComponent(name)}/unbind`, {
      adapter,
    });
    message.success('已解绑');
    await loadUsers();
  } catch (e: any) {
    message.error(`解绑失败: ${e?.message ?? e}`);
  }
}

// ---------- group ops ----------
function openCreateGroup() {
  groupForm.value = { name: '', perms: [], rotation: false };
  groupModalTitle.value = '新建用户组';
  showGroupModal.value = true;
}

function openEditGroup(g: GroupRec) {
  groupForm.value = {
    name: g.name,
    perms: [...g.perms],
    rotation: g.rotation,
  };
  groupModalTitle.value = `编辑用户组 ${g.name}`;
  showGroupModal.value = true;
}

async function submitGroup() {
  try {
    await requestClient.post('/groups', groupForm.value);
    message.success('已保存');
    showGroupModal.value = false;
    await loadGroups();
  } catch (e: any) {
    message.error(`保存失败: ${e?.message ?? e}`);
  }
}

async function removeGroup(name: string) {
  try {
    await requestClient.delete(`/groups/${encodeURIComponent(name)}`);
    message.success('已删除');
    await loadGroups();
  } catch (e: any) {
    message.error(`删除失败: ${e?.message ?? e}`);
  }
}

// ---------- sessions ----------
async function dropSession(token: string) {
  try {
    await requestClient.delete(`/sessions/${encodeURIComponent(token)}`);
    message.success('会话已注销');
    await loadSessions();
  } catch (e: any) {
    message.error(`操作失败: ${e?.message ?? e}`);
  }
}

function fmtSeconds(s: number) {
  if (s <= 0) return '已过期';
  if (s < 60) return `${s}s`;
  if (s < 3600) return `${Math.floor(s / 60)} 分钟`;
  return `${Math.floor(s / 3600)} 小时`;
}
</script>

<template>
  <div class="p-4">
    <Row :gutter="[16, 16]">
      <Col :span="24">
        <Card
          title="用户"
          :bordered="false"
          extra="通过 .auth register 注册用户；owner 可在机器人侧 .auth bind"
        >
          <template #extra>
            <Button type="primary" size="small" @click="openCreateUser"
              >新建用户</Button
            >
          </template>
          <Table
            :data-source="users"
            :loading="loadingUsers"
            :pagination="false"
            row-key="name"
            size="small"
          >
            <Table.Column title="用户名" data-index="name" />
            <Table.Column title="用户组">
              <template #default="{ record }">
                <Select
                  :value="record.group"
                  size="small"
                  style="width: 140px"
                  :options="
                    groups.map((g) => ({ label: g.name, value: g.name }))
                  "
                  :disabled="record.name === 'root'"
                  @change="(v: any) => changeUserGroup(record.name, v)"
                />
              </template>
            </Table.Column>
            <Table.Column title="密码">
              <template #default="{ record }">
                <Tag :color="record.hasPassword ? 'green' : 'orange'">
                  {{ record.hasPassword ? '已设' : '未设' }}
                </Tag>
              </template>
            </Table.Column>
            <Table.Column title="社交平台绑定">
              <template #default="{ record }">
                <template v-if="record.bindings?.length">
                  <Tag
                    v-for="b in record.bindings"
                    :key="`${b.adapter}:${b.userID}`"
                    closable
                    @close.prevent="unbindUser(record.name, b.adapter)"
                  >
                    {{ b.adapter }}:{{ b.userID }}
                  </Tag>
                </template>
                <span v-else class="text-gray-400">无</span>
              </template>
            </Table.Column>
            <Table.Column title="创建时间" data-index="createdAt" />
            <Table.Column title="操作" width="220">
              <template #default="{ record }">
                <Button
                  size="small"
                  class="mr-2"
                  @click="setPasswordTarget = record.name"
                  >设密码</Button
                >
                <Popconfirm
                  v-if="record.name !== 'root'"
                  title="确定删除该用户?"
                  @confirm="removeUser(record.name)"
                >
                  <Button size="small" danger>删除</Button>
                </Popconfirm>
              </template>
            </Table.Column>
          </Table>
        </Card>
      </Col>

      <Col :span="24">
        <Card title="用户组权限" :bordered="false">
          <template #extra>
            <Button type="primary" size="small" @click="openCreateGroup"
              >新建用户组</Button
            >
          </template>
          <Table
            :data-source="groups"
            :loading="loadingGroups"
            :pagination="false"
            row-key="name"
            size="small"
          >
            <Table.Column title="名称" data-index="name" width="140" />
            <Table.Column title="类型">
              <template #default="{ record }">
                <Tag :color="record.builtIn ? 'blue' : 'purple'">
                  {{ record.builtIn ? '内置' : '自定义' }}
                </Tag>
              </template>
            </Table.Column>
            <Table.Column title="权限">
              <template #default="{ record }">
                <Tag v-for="p in record.perms" :key="p">{{ p }}</Tag>
              </template>
            </Table.Column>
            <Table.Column title="令牌兑换模式">
              <template #default="{ record }">
                <Tag :color="record.rotation ? 'red' : 'default'">
                  {{ record.rotation ? '5 分钟自动轮换' : '7 天固定' }}
                </Tag>
              </template>
            </Table.Column>
            <Table.Column title="操作" width="180">
              <template #default="{ record }">
                <Button size="small" class="mr-2" @click="openEditGroup(record)"
                  >编辑</Button
                >
                <Popconfirm
                  v-if="!record.builtIn"
                  title="确定删除该用户组?"
                  @confirm="removeGroup(record.name)"
                >
                  <Button size="small" danger>删除</Button>
                </Popconfirm>
              </template>
            </Table.Column>
          </Table>
        </Card>
      </Col>

      <Col :span="24">
        <Card title="活动会话" :bordered="false">
          <Table
            :data-source="sessions"
            :loading="loadingSessions"
            :pagination="false"
            row-key="token"
            size="small"
          >
            <Table.Column title="用户" data-index="userName" />
            <Table.Column title="令牌">
              <template #default="{ record }">
                <code class="text-xs text-gray-500">
                  {{ record.token.slice(0, 12) }}…
                </code>
              </template>
            </Table.Column>
            <Table.Column title="剩余">
              <template #default="{ record }">
                {{ fmtSeconds(record.remaining) }}
              </template>
            </Table.Column>
            <Table.Column title="过期时间" data-index="expiresAt" />
            <Table.Column title="操作" width="120">
              <template #default="{ record }">
                <Popconfirm
                  title="注销该会话?"
                  @confirm="dropSession(record.token)"
                >
                  <Button size="small" danger>注销</Button>
                </Popconfirm>
              </template>
            </Table.Column>
          </Table>
        </Card>
      </Col>
    </Row>

    <!-- 新建用户 -->
    <Modal
      v-model:open="showUserModal"
      :title="userModalTitle"
      @ok="submitUser"
      :confirm-loading="false"
    >
      <Form layout="vertical">
        <FormItem label="用户名" required>
          <Input v-model:value="userForm.name" placeholder="唯一用户名" />
        </FormItem>
        <FormItem label="初始密码">
          <InputPassword
            v-model:value="userForm.password"
            placeholder="可留空，由 .auth bind 后续补"
          />
        </FormItem>
        <FormItem label="用户组">
          <Select
            v-model:value="userForm.group"
            :options="groups.map((g) => ({ label: g.name, value: g.name }))"
          />
        </FormItem>
      </Form>
    </Modal>

    <!-- 设置密码 -->
    <Modal
      :open="!!setPasswordTarget"
      :title="`为 ${setPasswordTarget} 设置新密码`"
      @ok="submitSetPassword"
      @cancel="setPasswordTarget = null"
    >
      <Form layout="vertical">
        <FormItem label="新密码">
          <InputPassword v-model:value="newPassword" placeholder="至少 6 位" />
        </FormItem>
      </Form>
    </Modal>

    <!-- 用户组编辑 -->
    <Modal
      v-model:open="showGroupModal"
      :title="groupModalTitle"
      @ok="submitGroup"
      width="640px"
    >
      <Form layout="vertical">
        <FormItem label="组名" required>
          <Input
            v-model:value="groupForm.name"
            placeholder="如：editor"
            :disabled="
              groups.some((g) => g.builtIn && g.name === groupForm.name)
            "
          />
        </FormItem>
        <Divider orientation="left" plain>允许的后台功能</Divider>
        <CheckboxGroup
          v-model:value="groupForm.perms"
          style="width: 100%"
        >
          <Row>
            <Col v-for="p in ALL_PERMS" :key="p.value" :span="12">
              <Checkbox :value="p.value">{{ p.label }}</Checkbox>
            </Col>
          </Row>
        </CheckboxGroup>
        <Divider orientation="left" plain>登录会话</Divider>
        <Row align="middle">
          <Switch
            v-model:checked="groupForm.rotation"
            checked-children="5 分钟自动轮换"
            un-checked-children="7 天固定"
          />
          <span class="ml-3 text-sm text-gray-500">
            开启后，该组用户的访问令牌 5 分钟失效；需要频繁重新通过 `.auth
            login` 获取。
          </span>
        </Row>
      </Form>
    </Modal>
  </div>
</template>
