<script setup lang="ts">
import type { IMIdentity } from '#/api';

import { onMounted, reactive, ref } from 'vue';

import {
  Alert,
  Button,
  Card,
  Form,
  FormItem,
  Input,
  message,
  Modal,
  Popconfirm,
  TabPane,
  Table,
  Tabs,
  Tag,
} from 'ant-design-vue';

import {
  apiErrorMessage,
  bindMyIMIdentityApi,
  getMyIMIdentitiesApi,
  mergeMyIMIdentityApi,
  unbindMyIMIdentityApi,
} from '#/api';
import { formatTime } from '#/views/control/shared';

const rows = ref<IMIdentity[]>([]);
const loading = ref(false);

const bindModal = reactive({
  open: false,
  saving: false,
  mode: 'direct' as 'direct' | 'token',
  platform: '',
  im_user_id: '',
  nickname: '',
  token: '',
});

const mergeModal = reactive({
  open: false,
  saving: false,
  mode: 'direct' as 'direct' | 'token',
  platform: '',
  im_user_id: '',
  nickname: '',
  token: '',
});

async function load() {
  loading.value = true;
  try {
    rows.value = (await getMyIMIdentitiesApi()) ?? [];
  } catch (e: any) {
    message.error(apiErrorMessage(e, '加载 IM 身份失败'));
  } finally {
    loading.value = false;
  }
}

onMounted(load);

function openBind() {
  Object.assign(bindModal, {
    open: true,
    saving: false,
    mode: 'direct',
    platform: '',
    im_user_id: '',
    nickname: '',
    token: '',
  });
}

function openMerge() {
  Object.assign(mergeModal, {
    open: true,
    saving: false,
    mode: 'direct',
    platform: '',
    im_user_id: '',
    nickname: '',
    token: '',
  });
}

function buildPayload(modal: typeof bindModal) {
  if (modal.mode === 'token') {
    const token = modal.token.trim();
    if (!token) throw new Error('请输入绑定令牌');
    return { token };
  }
  const platform = modal.platform.trim();
  const imUserID = modal.im_user_id.trim();
  if (!platform || !imUserID) throw new Error('请填写 IM 平台和 IM 用户 ID');
  return {
    im_user_id: imUserID,
    nickname: modal.nickname.trim() || undefined,
    platform,
  };
}

async function submitBind() {
  let payload: any;
  try {
    payload = buildPayload(bindModal);
  } catch (e: any) {
    message.warning(e?.message ?? '请检查表单');
    return;
  }
  bindModal.saving = true;
  try {
    await bindMyIMIdentityApi(payload);
    message.success('IM 身份已绑定');
    bindModal.open = false;
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '绑定失败'));
  } finally {
    bindModal.saving = false;
  }
}

async function submitMerge() {
  let payload: any;
  try {
    payload = buildPayload(mergeModal);
  } catch (e: any) {
    message.warning(e?.message ?? '请检查表单');
    return;
  }
  mergeModal.saving = true;
  try {
    await mergeMyIMIdentityApi(payload);
    message.success('IM 身份已合并到当前账号');
    mergeModal.open = false;
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '合并失败'));
  } finally {
    mergeModal.saving = false;
  }
}

async function unbind(record: IMIdentity) {
  try {
    await unbindMyIMIdentityApi(record.platform, record.im_user_id);
    message.success('已解绑');
    await load();
  } catch (e: any) {
    message.error(apiErrorMessage(e, '解绑失败'));
  }
}
</script>

<template>
  <div>
    <Card :bordered="false" title="我的 IM 身份">
      <template #extra>
        <Button class="mr-2" size="small" @click="load">刷新</Button>
        <Button class="mr-2" size="small" type="primary" @click="openBind">
          绑定 IM 身份
        </Button>
        <Button size="small" @click="openMerge">合并 IM 身份</Button>
      </template>

      <Alert
        class="mb-3"
        type="info"
        show-icon
        message="绑定 IM 身份后，可通过该 IM 账号使用机器人命令与 IM 一键登录；「合并」会把另一个 IM 身份关联并合并到当前账号。也可以粘贴 IM 中获取的绑定令牌完成绑定。"
      />

      <Table
        :data-source="rows"
        :loading="loading"
        :pagination="false"
        :row-key="
          (record: IMIdentity) => `${record.platform}:${record.im_user_id}`
        "
        size="small"
      >
        <Table.Column title="平台" data-index="platform" width="140" />
        <Table.Column title="IM 用户 ID" data-index="im_user_id" />
        <Table.Column title="昵称" data-index="nickname" />
        <Table.Column title="状态" width="100">
          <template #default="{ record }">
            <Tag :color="record.verified ? 'green' : 'blue'">
              {{ record.verified ? '已验证' : '已绑定' }}
            </Tag>
          </template>
        </Table.Column>
        <Table.Column title="绑定时间" width="180">
          <template #default="{ record }">
            {{ formatTime(record.bound_at) }}
          </template>
        </Table.Column>
        <Table.Column title="操作" width="100">
          <template #default="{ record }">
            <Popconfirm
              title="确定解绑该 IM 身份？解绑后该 IM 账号将无法用于登录此账号。"
              @confirm="unbind(record)"
            >
              <Button danger size="small">解绑</Button>
            </Popconfirm>
          </template>
        </Table.Column>
      </Table>
    </Card>

    <!-- 绑定 -->
    <Modal
      v-model:open="bindModal.open"
      :confirm-loading="bindModal.saving"
      ok-text="绑定"
      title="绑定 IM 身份"
      @ok="submitBind"
    >
      <Tabs v-model:active-key="bindModal.mode">
        <TabPane key="direct" tab="直接绑定" />
        <TabPane key="token" tab="使用绑定令牌" />
      </Tabs>
      <Form v-if="bindModal.mode === 'direct'" layout="vertical">
        <FormItem label="IM 平台" required>
          <Input
            v-model:value="bindModal.platform"
            placeholder="如 qq / telegram / wechat / feishu"
          />
        </FormItem>
        <FormItem label="IM 用户 ID" required>
          <Input v-model:value="bindModal.im_user_id" placeholder="平台内唯一 ID" />
        </FormItem>
        <FormItem label="昵称">
          <Input v-model:value="bindModal.nickname" placeholder="可选" />
        </FormItem>
      </Form>
      <Alert
        v-else
        class="mb-3"
        type="info"
        show-icon
        message="在 IM 中获取绑定令牌（link_identity）后粘贴到下方；仅当前账号可使用该令牌。"
      />
      <Form v-if="bindModal.mode === 'token'" layout="vertical">
        <FormItem label="绑定令牌" required>
          <Input v-model:value="bindModal.token" placeholder="一次性绑定令牌" />
        </FormItem>
      </Form>
    </Modal>

    <!-- 合并 -->
    <Modal
      v-model:open="mergeModal.open"
      :confirm-loading="mergeModal.saving"
      ok-text="合并"
      title="合并 IM 身份到当前账号"
      @ok="submitMerge"
    >
      <Tabs v-model:active-key="mergeModal.mode">
        <TabPane key="direct" tab="按 IM 身份合并" />
        <TabPane key="token" tab="使用绑定令牌" />
      </Tabs>
      <Form v-if="mergeModal.mode === 'direct'" layout="vertical">
        <FormItem label="IM 平台" required>
          <Input
            v-model:value="mergeModal.platform"
            placeholder="如 qq / telegram / wechat / feishu"
          />
        </FormItem>
        <FormItem label="IM 用户 ID" required>
          <Input
            v-model:value="mergeModal.im_user_id"
            placeholder="平台内唯一 ID"
          />
        </FormItem>
        <FormItem label="昵称">
          <Input v-model:value="mergeModal.nickname" placeholder="可选" />
        </FormItem>
      </Form>
      <template v-else>
        <Alert
          class="mb-3"
          type="info"
          show-icon
          message="粘贴绑定令牌（link_identity）将校验令牌归属并将对应 IM 身份合并到当前账号。"
        />
        <Form layout="vertical">
          <FormItem label="绑定令牌" required>
            <Input
              v-model:value="mergeModal.token"
              placeholder="一次性绑定令牌"
            />
          </FormItem>
        </Form>
      </template>
    </Modal>
  </div>
</template>
