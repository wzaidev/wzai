<script setup lang="ts">
import { onMounted, reactive, ref } from 'vue';
import {
  Alert,
  Button,
  Card,
  Form,
  FormItem,
  Input,
  message,
  Popconfirm,
  Select,
  Switch,
} from 'ant-design-vue';

import { requestClient } from '#/api/request';

const loading = ref(false);
const saving = ref(false);
const reloading = ref(false);
const framework = reactive<Record<string, any>>({
  prefix: '.',
  log_level: 'info',
  owners: [],
  admins: [],
  dedup: true,
});
const ownersText = ref('');
const adminsText = ref('');

onMounted(async () => {
  loading.value = true;
  try {
    const cfg = await requestClient.get('/framework/config');
    Object.assign(framework, cfg);
    ownersText.value = (cfg.owners ?? []).join(', ');
    adminsText.value = (cfg.admins ?? []).join(', ');
  } catch (e: any) {
    message.error(`加载失败: ${e?.message ?? e}`);
  } finally {
    loading.value = false;
  }
});

async function save() {
  saving.value = true;
  try {
    const parseIds = (s: string) =>
      s
        .split(/[,，\n\s]+/)
        .map((x) => x.trim())
        .filter(Boolean);
    await requestClient.post('/framework/config', {
      prefix: framework.prefix,
      log_level: framework.log_level,
      owners: parseIds(ownersText.value),
      admins: parseIds(adminsText.value),
      dedup: framework.dedup,
    });
    message.success('已保存（owners/admins 立即生效）');
  } catch (e: any) {
    message.error(`保存失败: ${e?.message ?? e}`);
  } finally {
    saving.value = false;
  }
}

async function reloadFromFile() {
  reloading.value = true;
  try {
    await requestClient.post('/framework/reload');
    message.success('已从磁盘重新加载 wzai.yaml');
    const cfg = await requestClient.get('/framework/config');
    Object.assign(framework, cfg);
    ownersText.value = (cfg.owners ?? []).join(', ');
    adminsText.value = (cfg.admins ?? []).join(', ');
  } catch (e: any) {
    message.error(`重载失败: ${e?.message ?? e}`);
  } finally {
    reloading.value = false;
  }
}

const restarting = ref(false);
async function restart() {
  restarting.value = true;
  try {
    await requestClient.post('/framework/restart');
    message.info('重启请求已发出，页面将在服务恢复后自动可用');
    pollAfterRestart();
  } catch (e: any) {
    message.error(`重启失败: ${e?.message ?? e}`);
    restarting.value = false;
  }
}

function pollAfterRestart() {
  const started = Date.now();
  const t = setInterval(async () => {
    try {
      await requestClient.get('/health');
      clearInterval(t);
      restarting.value = false;
      message.success('服务已恢复');
    } catch {
      if (Date.now() - started > 120_000) {
        clearInterval(t);
        restarting.value = false;
        message.error('等待恢复超时，请手动刷新页面');
      }
    }
  }, 2000);
}
</script>

<template>
  <div class="p-4">
    <Card title="框架配置" :loading="loading">
      <Form layout="vertical" class="max-w-xl">
        <FormItem label="命令前缀">
          <Input v-model:value="framework.prefix" placeholder="." />
        </FormItem>
        <FormItem label="日志级别">
          <Select v-model:value="framework.log_level">
            <Select.Option value="debug">debug</Select.Option>
            <Select.Option value="info">info</Select.Option>
            <Select.Option value="warn">warn</Select.Option>
            <Select.Option value="error">error</Select.Option>
          </Select>
        </FormItem>
        <FormItem label="Owners（QQ 号，逗号/换行分隔）">
          <Input v-model:value="ownersText" placeholder="123456, 654321" />
        </FormItem>
        <FormItem label="Admins（QQ 号）">
          <Input v-model:value="adminsText" placeholder="留空也可" />
        </FormItem>
        <FormItem extra="同一消息经多个适配器/账号上报时只处理一次">
          <div class="flex items-center gap-2">
            <Switch v-model:checked="framework.dedup" />
            <span>跨适配器去重 (dedup)</span>
          </div>
        </FormItem>
        <FormItem>
          <div class="flex gap-2">
            <Button type="primary" :loading="saving" @click="save">保存并热更新</Button>
            <Button :loading="reloading" @click="reloadFromFile">从磁盘重载 wzai.yaml</Button>
          </div>
        </FormItem>
      </Form>
    </Card>

    <Card title="进程管理" class="mt-4" size="small">
      <Alert
        class="mb-3"
        type="warning"
        show-icon
        message="重启会短暂中断所有适配器连接；重启完成后会向触发重启的会话回报（若由 bot 命令触发）。"
      />
      <Popconfirm title="确认重启进程？" @confirm="restart">
        <Button danger :loading="restarting">重启进程</Button>
      </Popconfirm>
    </Card>
  </div>
</template>
