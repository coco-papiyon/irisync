<script setup lang="ts">
import { computed, nextTick, provide, ref, watch } from 'vue'
import ConflictView from './ConflictView.vue'
import HistoryView from './HistoryView.vue'
import MetricsView from './MetricsView.vue'
import ProgressCount from './ProgressCount.vue'
import SettingsView from './SettingsView.vue'
import { dashboardKey, useDashboard } from './useDashboard'
import type { PairAction } from './api'

const dashboard = useDashboard()
provide(dashboardKey, dashboard)
const { snapshot, connection, invalidToken, selected, selectedID, selectedNotices, authenticate, allowed, run } = dashboard
const sections = [
  ['overview', '概要'], ['history', '履歴'], ['metrics', 'メトリクス'], ['conflicts', '競合'], ['settings', '設定'],
] as const
const page = ref<(typeof sections)[number][0]>('overview')
const secret = ref('')
const dialog = ref<HTMLDialogElement>()
const confirmID = ref('')
const actions: { key: PairAction; label: string }[] = [
  { key: 'start', label: '開始' }, { key: 'sync', label: '手動同期' },
  { key: 'stop', label: '通常停止' }, { key: 'immediate', label: '即時停止' },
]

const connectionLabels = { loading: '読み込み中', online: '接続中', offline: '接続断 · 再試行中', auth: '認証待ち' }
const states: Record<string, string> = {
  running: '稼働中', stopped: '停止', starting: '起動中', stopping: '停止処理中', error: 'エラー',
  connected: '接続済み', connecting: '接続中', disconnected: '未接続', reconnecting: '再接続中',
  none: '待機', watching: '監視中', scanning: '走査中', syncing: '反映中',
  initial_scanning: '初回走査中', initial_syncing: '初回反映中',
}
const notices: Record<string, string> = {
  sending: '送信中', queued: '受付済み', running: '処理中', succeeded: '完了',
  failed: '失敗', expired: '操作の照会期限が切れました。現在のペア状態を確認してください。',
  unknown: '操作結果を取得できませんでした。現在のペア状態を確認してください。',
}
const errors: Record<string, string> = {
  pair_not_ready: 'ペアが手動同期できる状態にありません。',
  unknown_pair: '対象のペアが見つかりません。',
  queue_full: 'コントローラーの操作キューが混み合っています。',
  operation_canceled: '操作は取り消されました。',
}
const pairs = computed(() => snapshot.value?.pairs ?? [])
const totals = computed(() => ({
  running: pairs.value.filter(pair => pair.actual_state === 'running').length,
  connected: pairs.value.filter(pair => pair.connection_state === 'connected').length,
  pending: pairs.value.reduce((sum, pair) => sum + pair.progress.pending_files, 0),
}))

const stateLabel = (value: string) => states[value] ?? value

watch(connection, value => {
  if (value === 'auth' && dialog.value?.open) dialog.value.close()
})

function submitToken() {
  const value = secret.value.trim()
  secret.value = ''
  if (value) authenticate(value)
}

async function act(action: PairAction) {
  if (!selected.value) return
  if (action === 'immediate') {
    confirmID.value = selected.value.id
    await nextTick()
    dialog.value?.showModal()
  } else {
    void run(selected.value.id, action)
  }
}

function confirmStop() {
  dialog.value?.close()
  void run(confirmID.value, 'immediate')
}
</script>

<template>
  <header class="topbar">
    <div class="shell topbar-inner">
      <div class="wordmark"><span class="brand-mark" aria-hidden="true">I</span>Irisync</div>
      <span :class="['connection', connection]" role="status">{{ connectionLabels[connection] }}</span>
    </div>
  </header>

  <main id="main" class="shell">
    <h1>同期ダッシュボード</h1>

    <section v-if="connection === 'auth'" class="panel auth-panel" aria-labelledby="auth-title">
      <h2 id="auth-title">コントローラーに接続</h2>
      <form @submit.prevent="submitToken">
        <label for="token">アクセストークン</label>
        <input id="token" v-model="secret" type="password" autocomplete="off" required>
        <p v-if="invalidToken" class="warning" role="alert">認証に失敗しました。トークンを確認してください。</p>
        <button class="primary" type="submit">接続する</button>
      </form>
    </section>

    <p v-else-if="!snapshot" class="panel empty" role="status">
      {{ connection === 'offline' ? 'コントローラーに接続できません。再接続しています。' : 'ペアの状態を取得しています。' }}
    </p>

    <template v-else>
      <p v-if="connection === 'offline'" class="warning offline-note" role="status">
        接続が切れました。最後に取得した状態を表示しています。
      </p>
      <nav class="section-nav" aria-label="ダッシュボード">
        <button v-for="[id, label] in sections" :key="id" type="button" :aria-current="page === id ? 'page' : undefined" @click="page = id">{{ label }}</button>
      </nav>
      <HistoryView v-if="page === 'history'" />
      <MetricsView v-else-if="page === 'metrics'" />
      <ConflictView v-else-if="page === 'conflicts'" />
      <SettingsView v-else-if="page === 'settings'" />
      <template v-else>
        <dl class="overview" aria-label="全体の状態">
          <div><dt>稼働中のペア</dt><dd>{{ totals.running.toLocaleString() }} <span>/ {{ pairs.length.toLocaleString() }}</span></dd></div>
          <div><dt>SSH 接続</dt><dd>{{ totals.connected.toLocaleString() }}</dd></div>
          <div><dt>同期待ちのファイル</dt><dd>{{ totals.pending.toLocaleString() }}</dd></div>
        </dl>

        <p v-if="!pairs.length" class="panel empty">同期ペアが設定されていません。</p>

        <div v-else class="workspace">
          <nav class="panel pair-nav" aria-labelledby="pairs-title">
            <h2 id="pairs-title">同期ペア</h2>
            <ul>
              <li v-for="pair in pairs" :key="pair.id">
                <button type="button" :aria-current="pair.id === selectedID ? 'true' : undefined" @click="selectedID = pair.id">
                  <span class="pair-name">{{ pair.id }}</span>
                  <span :class="['pair-state', pair.actual_state]">{{ stateLabel(pair.actual_state) }}</span>
                </button>
              </li>
            </ul>
          </nav>

          <section v-if="selected" class="panel detail" aria-labelledby="pair-title">
            <div class="detail-header">
              <h2 id="pair-title">{{ selected.id }}</h2>
              <span :class="['pair-state', selected.actual_state]">{{ stateLabel(selected.actual_state) }}</span>
            </div>

            <dl class="state-grid">
              <div><dt>希望状態</dt><dd>{{ stateLabel(selected.desired_state) }}</dd></div>
              <div><dt>処理段階</dt><dd>{{ stateLabel(selected.phase) }}</dd></div>
              <div><dt>SSH 状態</dt><dd>{{ stateLabel(selected.connection_state) }}</dd></div>
              <div><dt>初回同期</dt><dd>{{ selected.progress.initial_sync_completed ? '完了' : '未完了' }}</dd></div>
            </dl>

            <section class="detail-block" aria-labelledby="progress-title">
              <h3 id="progress-title">同期の進捗</h3>
              <ProgressCount label="走査" :current="selected.progress.scanned" :total="selected.progress.scan_total" />
              <ProgressCount label="反映" :current="selected.progress.processed" :total="selected.progress.process_total" />
              <dl class="state-grid transfer">
                <div><dt>同期待ち</dt><dd>{{ selected.progress.pending_files.toLocaleString() }} 件</dd></div>
                <div><dt>送信</dt><dd>{{ selected.progress.sent_bytes.toLocaleString() }} B</dd></div>
                <div><dt>受信</dt><dd>{{ selected.progress.received_bytes.toLocaleString() }} B</dd></div>
              </dl>
            </section>

            <section class="detail-block" aria-labelledby="actions-title">
              <h3 id="actions-title">ペアの操作</h3>
              <div class="actions">
                <button v-for="action in actions" :key="action.key" type="button"
                  :class="{ primary: action.key === 'start', danger: action.key === 'immediate' }"
                  :disabled="!allowed(selected.id, action.key)" @click="act(action.key)">
                  {{ action.label }}
                </button>
              </div>
              <ul class="notices" aria-live="polite">
                <li v-for="notice in selectedNotices.filter(notice => notice.action !== 'startup')" :key="notice.action" :class="{ warning: notice.state === 'failed' }">
                  <strong>{{ actions.find(action => action.key === notice.action)?.label }}</strong>
                  {{ notices[notice.state] }} {{ notice.code ? errors[notice.code] : '' }}
                </li>
              </ul>
            </section>
          </section>
        </div>
      </template>
    </template>

    <dialog ref="dialog" aria-labelledby="stop-title">
      <form method="dialog">
        <h2 id="stop-title">即時停止しますか？</h2>
        <p><strong>{{ confirmID }}</strong> の処理を中断します。</p>
        <div class="actions dialog-actions">
          <button autofocus>キャンセル</button>
          <button class="danger" type="button" :disabled="!allowed(confirmID, 'immediate')" @click="confirmStop">即時停止する</button>
        </div>
      </form>
    </dialog>
  </main>
</template>
