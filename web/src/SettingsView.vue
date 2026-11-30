<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import QueryStatus from './QueryStatus.vue'
import { number, useQuery } from './details'
import type { Configuration, Startup } from './api'
import { useDashboardContext } from './useDashboard'

const { connection, configure, isPending, notice, configRevision } = useDashboardContext()
const { data, loading, error, refresh } = useQuery<Configuration>(ref('config'), { retainOnRefresh: true })
const pairID = ref('')
const draft = ref<Startup>()
const pair = computed(() => data.value?.pairs.find(item => item.id === pairID.value))
const mode = computed({
  get: () => draft.value ?? pair.value?.startup_mode ?? 'restore',
  set: (value: Startup) => { draft.value = value },
})
const reloadNotice = computed(() => notice('', 'reload'))
const startupNotice = computed(() => notice(pairID.value, 'startup'))
const ready = computed(() => connection.value === 'online' && !loading.value)
const savingStartup = computed(() => isPending(pairID.value, 'startup'))
const startupReady = computed(() => ready.value && !error.value && !!pair.value && !isPending('', 'reload') && !savingStartup.value)
const labels: Record<string, string> = {
  sending: '送信中', queued: '受付済み', running: '処理中', succeeded: '完了', failed: '失敗',
  expired: '操作の照会期限が切れました。設定を更新して確認してください。',
  unknown: '操作結果を取得できませんでした。設定を更新して確認してください。',
}
const size = (value: number) => value === 0 ? '無制限' : number(value) + ' B'

watch(data, value => {
  if (value && !value.pairs.some(item => item.id === pairID.value)) pairID.value = value.pairs[0]?.id ?? ''
})
watch(pairID, () => { draft.value = undefined })
watch(startupNotice, value => { if (value?.state === 'succeeded') draft.value = undefined })
watch(configRevision, refresh)

function saveStartup(value: Startup | null) {
  if (startupReady.value) configure(pairID.value, 'startup', value)
}
</script>

<template>
  <section class="panel record-panel" aria-labelledby="settings-title">
    <div class="record-heading"><h2 id="settings-title">設定</h2><button type="button" :disabled="loading" @click="refresh">更新</button></div>
    <QueryStatus :loading="loading" :error="error" @retry="refresh" />
    <div v-if="data" class="record-card">
      <h3>反映中の運用設定</h3>
      <dl class="record-grid">
        <div><dt>HTTP 待受</dt><dd>{{ data.listen }}</dd></div>
        <div><dt>最小待機</dt><dd>{{ data.min_delay }}</dd></div>
        <div><dt>無変更待機</dt><dd>{{ data.idle_delay }}</dd></div>
        <div><dt>最大待機</dt><dd>{{ data.max_delay }}</dd></div>
        <div><dt>全体走査間隔</dt><dd>{{ data.full_scan_interval }}</dd></div>
        <div><dt>再試行間隔</dt><dd>{{ data.retry_interval }}</dd></div>
        <div><dt>既定のファイルサイズ上限</dt><dd>{{ size(data.max_file_size) }}</dd></div>
        <div><dt>最大並行ペア数</dt><dd>{{ number(data.max_concurrent_pairs) }}</dd></div>
        <div><dt>ペアごとの最大並行転送数</dt><dd>{{ number(data.max_transfers_per_pair) }}</dd></div>
        <div><dt>履歴の保存期間</dt><dd>{{ data.history_retention_days ? number(data.history_retention_days) + ' 日' : '無期限' }}</dd></div>
      </dl>
    </div>

    <div class="record-card">
      <h3>YAML の再読込</h3>
      <p>サイズ上限や除外は Controller の YAML を編集し、再読込で反映します。</p>
      <div class="actions"><button type="button" :disabled="!ready || isPending('', 'reload')" @click="configure('', 'reload')">YAML を再読込</button></div>
      <p v-if="reloadNotice" role="status">再読込 {{ labels[reloadNotice.state] }}
        {{ reloadNotice.code === 'invalid_config' ? '設定が受理されませんでした。' : reloadNotice.code }}
      </p>
    </div>

    <div v-if="data?.pairs.length" class="record-card">
      <h3>ペアの起動方針</h3>
      <form class="record-form" @submit.prevent="saveStartup(mode)">
        <label>ペア
          <select v-model="pairID"><option v-for="item in data.pairs" :key="item.id" :value="item.id">{{ item.id }}</option></select>
        </label>
        <label>次回の起動方針
          <select v-model="mode" :disabled="savingStartup">
            <option value="start">開始</option><option value="stop">停止</option><option value="restore">前回の状態を復元</option>
          </select>
        </label>
        <button type="submit" :disabled="!startupReady">上書きを保存</button>
        <button type="button" :disabled="!startupReady" @click="saveStartup(null)">上書きを解除</button>
      </form>
      <dl v-if="pair" class="record-grid">
        <div><dt>反映中の起動方針</dt><dd>{{ { start: '開始', stop: '停止', restore: '前回の状態を復元' }[pair.startup_mode] }}</dd></div>
        <div><dt>実効ファイルサイズ上限</dt><dd>{{ size(pair.max_file_size) }}</dd></div>
        <div><dt>除外パターン数</dt><dd>{{ number(pair.exclude_count) }}</dd></div>
      </dl>
      <p v-if="startupNotice" role="status">起動方針 {{ labels[startupNotice.state] }} {{ startupNotice.code }}</p>
    </div>
    <p v-else-if="data">同期ペアが設定されていません。</p>
  </section>
</template>
