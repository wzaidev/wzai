<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue';
import { Card, Input } from 'ant-design-vue';
import { useAccessStore } from '@vben/stores';

interface LogLine {
  ts: number;
  level: string;
  text: string;
}

const lines = ref<LogLine[]>([]);
const filter = ref('');
let abortCtrl: AbortController | null = null;
let stopped = false;

onMounted(() => {
  const store = useAccessStore();
  void streamLogs(store.accessToken ?? '');
});

onUnmounted(() => {
  stopped = true;
  abortCtrl?.abort();
});

async function streamLogs(token: string) {
  const connect = async () => {
    abortCtrl = new AbortController();
    const resp = await fetch('/api/logs/stream', {
      headers: token ? { Authorization: `Bearer ${token}` } : {},
      credentials: 'include',
      signal: abortCtrl.signal,
    });
    if (!resp.ok || !resp.body) return;
    const reader = resp.body.getReader();
    const decoder = new TextDecoder();
    let buf = '';
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true });
      let idx;
      while ((idx = buf.indexOf('\n\n')) >= 0) {
        const chunk = buf.slice(0, idx);
        buf = buf.slice(idx + 2);
        for (const line of chunk.split('\n')) {
          if (!line.startsWith('data: ')) continue;
          try {
            const entry = JSON.parse(line.slice(6)) as LogLine;
            lines.value.push(entry);
            if (lines.value.length > 2000) lines.value.splice(0, 500);
          } catch {
            // skip malformed line
          }
        }
      }
    }
  };

  // Reconnect with backoff: a restarting backend should not need a manual
  // reload before the log view resumes.
  const delays = [1000, 2000, 5000, 10_000];
  for (let attempt = 0; !stopped; attempt++) {
    try {
      await connect();
    } catch {
      // aborted or network error
    }
    if (stopped) return;
    await new Promise((r) => setTimeout(r, delays[Math.min(attempt, delays.length - 1)]));
  }
}

function fmtTs(ts: number) {
  return new Date(ts).toLocaleTimeString();
}
</script>

<template>
  <div class="p-4">
    <Card title="日志">
      <div class="mb-3">
        <Input v-model:value="filter" placeholder="过滤..." class="w-64" />
      </div>
      <div class="log-view">
        <pre
          v-for="(l, i) in lines.filter((x) => !filter || x.text.includes(filter))"
          :key="i"
          :class="`log-${l.level.toLowerCase()}`"
          class="log-line"
        >[{{ fmtTs(l.ts) }}] [{{ l.level }}] {{ l.text }}</pre>
      </div>
    </Card>
  </div>
</template>

<style scoped>
.log-view { font-family: monospace; font-size: 12px; max-height: 600px; overflow: auto; background: #0d0d0f; color: #eee; padding: 8px; border-radius: 4px; }
.log-line { margin: 0; white-space: pre-wrap; word-break: break-all; }
.log-info { color: #8be9fd; }
.log-warn { color: #f1fa8c; }
.log-error { color: #ff5557; }
.log-debug { color: #6272a4; }
</style>
