<script setup lang="ts">
import { ref } from 'vue'
import QueryStatus from './QueryStatus.vue'
import { date, number, useQuery } from './details'
import type { MetricsRow } from './details'

const { data, loading, error, refresh } = useQuery<MetricsRow[]>(ref('metrics'))
const counts = [
  ['適用', 'applied_files'], ['失敗試行', 'failed_attempts'], ['エラー', 'errors'],
  ['サイズ超過', 'size_skip_attempts'], ['除外検出', 'excluded_observations'], ['同期待ち', 'pending_files'],
  ['ジョブ', 'jobs'], ['競合', 'conflicts'], ['SSH 再接続', 'reconnects'],
] as const
</script>

<template>
  <section class="panel record-panel" aria-labelledby="metrics-title">
    <div class="record-heading"><h2 id="metrics-title">メトリクス</h2><button type="button" :disabled="loading" @click="refresh">更新</button></div>
    <QueryStatus :loading="loading" :error="error" @retry="refresh" />
    <p v-if="data && !data.length">メトリクスはまだありません。</p>
    <article v-for="row in data" :key="JSON.stringify([row.pair_id, row.archived_generation])" class="record-card">
      <h3>{{ row.pair_id }} <small v-if="row.archived_generation">旧世代 {{ row.archived_generation }}</small></h3>
      <dl class="record-grid">
        <div v-for="[label, key] in counts" :key="key"><dt>{{ label }}</dt><dd>{{ number(row[key]) }}</dd></div>
        <div><dt>走査</dt><dd>{{ number(row.scanned) }}{{ row.scan_total == null ? '' : ' / ' + number(row.scan_total) }}</dd></div>
        <div><dt>反映</dt><dd>{{ number(row.processed) }}{{ row.process_total == null ? '' : ' / ' + number(row.process_total) }}</dd></div>
        <div><dt>ジョブ累計時間</dt><dd>{{ number(row.job_milliseconds) }} ms</dd></div>
        <div><dt>送信</dt><dd>{{ number(row.sent_bytes) }} B</dd></div>
        <div><dt>受信</dt><dd>{{ number(row.received_bytes) }} B</dd></div>
        <div><dt>最終成功</dt><dd>{{ date(row.last_success) }}</dd></div>
      </dl>
    </article>
  </section>
</template>
