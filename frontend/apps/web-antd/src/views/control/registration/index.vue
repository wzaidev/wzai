<script setup lang="ts">
import type { GroupInfo, InviteCode, RegistrationSettings } from '#/api';

import { computed, onMounted, reactive, ref } from 'vue';

import {
  Alert,
  Button,
  Card,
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
  Table,
  Tag,
} from 'ant-design-vue';

import {
  apiErrorMessage,
  createInviteApi,
  deleteInviteApi,
  getGroupsApi,
  getInvitesApi,
  getRegistrationSettingsApi,
  revokeInviteApi,
  updateRegistrationSettingsApi,
} from '#/api';

import {
  copyText,
  formatTime,
  inviteRegisterLink,
} from '../shared';

defineOptions({ name: 'ControlRegistration' });

const MODE_OPTIONS = [
  { label: '关闭注册（closed）', value: 'closed' },
  { label: '仅邀请码注册（invite）', value: 'invite' },
  { label: '开放注册（open）', value: 'open' },
  { label: 'IM 自动注册（im_auto）', value: 'im_auto' },
];

const MODE_DESC: Record<string, string> = {
  closed: '仅 root / 管理员可在「用户管理」中创建账号，或使用机器人一次性注册码（.auth register）。',
  im_auto: '允许 IM 侧自动注册：用户在注册页填写平台与 IM 用户 ID（或机器人侧触发），受 IM 默认用户组与 IM 审批开关控制。',
  invite: '必须填写管理员生成的有效邀请码才能注册，受「需要审批」开关与默认用户组控制。',
  open: '任何访问者都可以直接填写用户名与密码注册，受「需要审批」开关与默认用户组控制。',
};

const settings = reactive({
  mode: 'closed',
  require_approval: false,
  im_require_approval: false,
  default_group: 'viewer',
  im_default_group: 'viewer',
});

const loadingSettings = ref(false);
const savingSettings = ref(false);
const groups = ref<GroupInfo[]>([]);
const invites = ref<InviteCode[]>([]);
const loadingInvites = ref(false);

const groupOptions = computed(() => {
  const names = new Set<string>();
  for (const g of groups.value) names.add(g.name);
  for (const n of ['viewer', 'op', 'super']) names.add(n);
  return [...names].map((name) => ({ label: name, value: name }));
});

const modeDesc = computed(
  () => MODE_DESC[settings.mode] ?? '未知注册模式',
);

const createModal = reactive({
  open: false,
  creating: false,
  max_uses: 1 as number | undefined,
  ttl_hours: undefined as number | undefined,
  note: '',
});

const resultModal = reactive({
  open: false,
  code: '',
  link: '',
});

async function loadSettings() {
  loadingSettings.value = true;
  try {
    const s = await getRegistrationSettingsApi();
    Object.assign(settings, {
      mode: s?.mode || 'closed',
      require_approval: Boolean(s?.require_approval),
      im_require_approval: Boolean(s?.im_require_approval),
      default_group: s?.default_group || 'viewer',
      im_default_group: s?.im_default_group || 'viewer',
    });
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载注册策略失败'));
  } finally {
    loadingSettings.value = false;
  }
}

async function loadInvites() {
  loadingInvites.value = true;
  try {
    invites.value = (await getInvitesApi()) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载邀请码失败'));
  } finally {
    loadingInvites.value = false;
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
  void loadSettings();
  void loadInvites();
  void loadGroups();
});

async function saveSettings() {
  if (!settings.default_group.trim() || !settings.im_default_group.trim()) {
    message.warning('请填写默认用户组');
    return;
  }
  savingSettings.value = true;
  try {
    const updated = await updateRegistrationSettingsApi({
      default_group: settings.default_group.trim(),
      im_default_group: settings.im_default_group.trim(),
      im_require_approval: settings.im_require_approval,
      mode: settings.mode,
      require_approval: settings.require_approval,
    } as Partial<RegistrationSettings>);
    if (updated?.mode) {
      Object.assign(settings, {
        mode: updated.mode,
        require_approval: Boolean(updated.require_approval),
        im_require_approval: Boolean(updated.im_require_approval),
        default_group: updated.default_group || settings.default_group,
        im_default_group: updated.im_default_group || settings.im_default_group,
      });
    }
    message.success('注册策略已保存');
  } catch (e: any) {
    message.error(apiErrorMessage(e, '保存注册策略失败'));
  } finally {
    savingSettings.value = false;
  }
}

function inviteStatus(inv: InviteCode) {
  if (inv.revoked_at) return { color: 'red', text: '已吊销' };
  if (inv.used_count >= inv.max_uses) return { color: 'default', text: '已用尽' };
  if (inv.expires_at && new Date(inv.expires_at).getTime() <= Date.now()) {
    return { color: 'default', text: '已过期' };
  }
  return { color: 'green', text: '有效' };
}

function isActiveInvite(inv: InviteCode) {
  return inviteStatus(inv).text === '有效';
}

function openCreateInvite() {
  Object.assign(createModal, {
    open: true,
    creating: false,
    max_uses: 1,
    ttl_hours: undefined,
    note: '',
  });
}

async function submitCreateInvite() {
  const maxUses = Number(createModal.max_uses ?? 1);
  if (!Number.isFinite(maxUses) || maxUses < 1) {
    message.warning('最大使用次数至少为 1');
    return;
  }
  createModal.creating = true;
  try {
    const row = await createInviteApi({
      max_uses: Math.floor(maxUses),
      note: createModal.note.trim() || undefined,
      ttl_hours:
        createModal.ttl_hours && createModal.ttl_hours > 0
          ? Number(createModal.ttl_hours)
          : undefined,
    });
    createModal.open = false;
    Object.assign(resultModal, {
      open: true,
      code: row?.code ?? '',
      link: row?.code ? inviteRegisterLink(row.code) : '',
    });
    await loadInvites();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '创建邀请码失败'));
  } finally {
    createModal.creating = false;
  }
}

async function revokeInvite(inv: InviteCode) {
  try {
    await revokeInviteApi(inv.id);
    message.success('邀请码已吊销');
    await loadInvites();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '吊销邀请码失败'));
  }
}

async function removeInvite(inv: InviteCode) {
  try {
    await deleteInviteApi(inv.id);
    message.success('邀请码已删除');
    await loadInvites();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '删除邀请码失败'));
  }
}

async function copy(text: string, label: string) {
  const ok = await copyText(text);
  if (ok) message.success(`${label}已复制`);
  else message.warning('复制失败，请手动选择复制');
}
</script>

<template>
  <div class="p-4">
    <div class="grid grid-cols-1 gap-4">
      <Card :bordered="false" title="注册策略设置（仅 root）">
        <template #extra>
          <Button class="mr-2" size="small" :loading="loadingSettings" @click="loadSettings">
            重新加载
          </Button>
          <Button
            :loading="savingSettings"
            size="small"
            type="primary"
            @click="saveSettings"
          >
            保存策略
          </Button>
        </template>

        <Alert
          class="mb-4"
          type="info"
          show-icon
          :message="`当前注册模式：${settings.mode}`"
          :description="modeDesc"
        />

        <Form layout="vertical">
          <div class="grid grid-cols-2 gap-4">
            <FormItem label="注册模式（mode）" required>
              <Select v-model:value="settings.mode" :options="MODE_OPTIONS" />
            </FormItem>
            <div class="grid grid-cols-2 gap-3">
              <FormItem label="需要管理员审批（require_approval）">
                <Switch
                  v-model:checked="settings.require_approval"
                  checked-children="需审批"
                  un-checked-children="自动激活"
                />
              </FormItem>
              <FormItem label="IM 注册需要审批（im_require_approval）">
                <Switch
                  v-model:checked="settings.im_require_approval"
                  checked-children="需审批"
                  un-checked-children="自动激活"
                />
              </FormItem>
            </div>
            <FormItem label="默认用户组（default_group）" required>
              <Select
                v-model:value="settings.default_group"
                :options="groupOptions"
              />
            </FormItem>
            <FormItem label="IM 默认用户组（im_default_group）" required>
              <Select
                v-model:value="settings.im_default_group"
                :options="groupOptions"
              />
            </FormItem>
          </div>
          <p class="text-xs text-gray-500">
            开启审批后，新注册账号状态为 pending，需要管理员在「用户管理」中点击“审批通过”后才能登录；审批前登录会提示账号正在等待审批。
          </p>
        </Form>
      </Card>

      <Card :bordered="false" title="邀请码管理（仅 root）">
        <template #extra>
          <Button class="mr-2" size="small" @click="loadInvites">刷新</Button>
          <Button size="small" type="primary" @click="openCreateInvite">
            新建邀请码
          </Button>
        </template>

        <Table
          :data-source="invites"
          :loading="loadingInvites"
          :pagination="{ pageSize: 10 }"
          :row-key="(record: InviteCode) => record.id"
          size="small"
        >
          <Table.Column title="ID" data-index="id" width="60" />
          <Table.Column title="邀请码" width="170">
            <template #default="{ record }">
              <code class="text-xs">{{ record.code }}</code>
              <Button
                class="ml-2"
                size="small"
                type="link"
                @click="copy(record.code, '邀请码')"
              >
                复制
              </Button>
            </template>
          </Table.Column>
          <Table.Column title="使用次数" width="100">
            <template #default="{ record }">
              {{ record.used_count }} / {{ record.max_uses }}
            </template>
          </Table.Column>
          <Table.Column title="状态" width="90">
            <template #default="{ record }">
              <Tag :color="inviteStatus(record).color">
                {{ inviteStatus(record).text }}
              </Tag>
            </template>
          </Table.Column>
          <Table.Column title="有效期至">
            <template #default="{ record }">
              {{ record.expires_at ? formatTime(record.expires_at) : '永不过期' }}
            </template>
          </Table.Column>
          <Table.Column title="备注" data-index="note" ellipsis />
          <Table.Column title="创建时间" width="170">
            <template #default="{ record }">
              {{ formatTime(record.created_at) }}
            </template>
          </Table.Column>
          <Table.Column title="操作" width="270">
            <template #default="{ record }">
              <div class="flex flex-wrap items-center gap-1">
                <Button
                  v-if="isActiveInvite(record)"
                  size="small"
                  @click="copy(inviteRegisterLink(record.code), '注册链接')"
                >
                  复制注册链接
                </Button>
                <Popconfirm
                  v-if="!record.revoked_at"
                  title="确定吊销该邀请码？吊销后该邀请码立即失效。"
                  @confirm="revokeInvite(record)"
                >
                  <Button size="small" :disabled="!isActiveInvite(record)">
                    吊销
                  </Button>
                </Popconfirm>
                <Popconfirm
                  title="确定删除该邀请码记录？"
                  @confirm="removeInvite(record)"
                >
                  <Button danger size="small">删除</Button>
                </Popconfirm>
              </div>
            </template>
          </Table.Column>
        </Table>
      </Card>
    </div>

    <Modal
      v-model:open="createModal.open"
      :confirm-loading="createModal.creating"
      ok-text="生成"
      title="新建邀请码"
      @ok="submitCreateInvite"
    >
      <Form layout="vertical">
        <FormItem label="最大使用次数（max_uses）" required>
          <InputNumber
            v-model:value="createModal.max_uses"
            :min="1"
            style="width: 100%"
          />
        </FormItem>
        <FormItem label="有效期（小时，留空表示永不过期）">
          <InputNumber
            v-model:value="createModal.ttl_hours"
            :min="1"
            placeholder="如 24 / 168"
            style="width: 100%"
          />
        </FormItem>
        <FormItem label="备注（note）">
          <Input
            v-model:value="createModal.note"
            placeholder="如：给某某团队的邀请码"
          />
        </FormItem>
      </Form>
    </Modal>

    <Modal v-model:open="resultModal.open" :footer="null" title="邀请码已生成" width="600px">
      <Alert
        class="mb-3"
        type="success"
        show-icon
        message="邀请码已创建，可复制邀请码或注册链接发送给新用户（注册页会自动带入邀请码）。"
      />
      <Form layout="vertical">
        <FormItem label="邀请码">
          <Input :value="resultModal.code" readonly />
        </FormItem>
        <FormItem label="注册链接">
          <Input :value="resultModal.link" readonly />
        </FormItem>
      </Form>
      <Space>
        <Button size="small" @click="copy(resultModal.code, '邀请码')">
          复制邀请码
        </Button>
        <Button
          size="small"
          type="primary"
          @click="copy(resultModal.link, '注册链接')"
        >
          复制注册链接
        </Button>
        <Button size="small" @click="resultModal.open = false">完成</Button>
      </Space>
    </Modal>
  </div>
</template>
