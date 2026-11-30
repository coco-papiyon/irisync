<script setup lang="ts">
import { computed, onUnmounted, ref, watch } from 'vue'
import QueryStatus from './QueryStatus.vue'
import { apiPath, date, number, useQuery } from './details'
import type { ConflictDetail, ConflictRow, Difference, Page } from './details'
import { parseDifference } from './difference'
import { useDashboardContext } from './useDashboard'

const { snapshot, connection, read } = useDashboardContext()
const pair = ref('')
const filter = ref('')
const cursors = ref<number[]>([])
const target = computed(() => apiPath('conflicts', { pair: filter.value, before: cursors.value.at(-1), limit: 50 }))
const { data, loading, error, refresh } = useQuery<Page<ConflictRow>>(target)
const selected = ref('')
const detailPath = computed(() => selected.value ? 'conflicts/' + encodeURIComponent(selected.value) : '')
const diffPath = computed(() => detailPath.value ? detailPath.value + '/diff' : '')
const { data: detail, loading: detailLoading, error: detailError, refresh: refreshDetail } = useQuery<ConflictDetail>(detailPath)
const { data: diff, loading: diffLoading, error: diffError, refresh: refreshDiff } = useQuery<Difference>(diffPath)
const hunks = computed(() => parseDifference(diff.value?.diff ?? ''))
const reviewID = ref('')
const reviewing = ref(false)
const reviewError = ref('')
let reviewRequest: AbortController | undefined
const reason: Record<string, string> = {
  binary: 'バイナリファイルです。',
  unsupported_encoding: '対応していない文字コードです。',
  limit_exceeded: '差分表示の上限を超えています。',
  snapshot_unavailable: '記録時点の内容を取得できません。',
}
const side = (value?: string | null) => value === 'local' ? 'ローカル' : value === 'remote' ? 'リモート' : '—'

watch(selected, () => { reviewError.value = '' })
onUnmounted(() => reviewRequest?.abort())

function search() {
  selected.value = ''
  filter.value = pair.value
  cursors.value = []
  refresh()
}

function changePage(before?: number) {
  selected.value = ''
  if (before !== undefined) cursors.value.push(before)
  else cursors.value.pop()
}

async function review() {
  if (reviewing.value || !detail.value || detail.value.reviewed || connection.value !== 'online') return
  const id = selected.value
  const controller = new AbortController()
  reviewRequest = controller
  reviewing.value = true
  reviewError.value = ''
  try {
    const updated = await read<{ reviewed: boolean }>(detailPath.value + '/review', controller.signal, { method: 'PUT' })
    if (controller.signal.aborted) return
    if (!updated.reviewed) throw new Error('Review was not confirmed')
    reviewID.value = id
    refresh()
    if (selected.value === id) refreshDetail()
  } catch {
    if (!controller.signal.aborted && selected.value === id) reviewError.value = '確認済みに更新できませんでした。'
  } finally {
    reviewing.value = false
  }
}
</script>

<template>
  <section class="panel record-panel" aria-labelledby="conflicts-title">
    <h2 id="conflicts-title">競合</h2>
    <form class="record-form" @submit.prevent="search">
      <label>ペア ID <input v-model="pair" list="conflict-pairs" placeholder="全ペア"></label>
      <datalist id="conflict-pairs"><option v-for="item in snapshot?.pairs" :key="item.id" :value="item.id" /></datalist>
      <button type="submit">検索</button>
    </form>
    <QueryStatus :loading="loading" :error="error" @retry="refresh" />
    <p v-if="data && !data.items.length">該当する競合はありません。</p>
    <div v-if="data?.items.length" class="table-scroll" tabindex="0" role="region" aria-label="競合一覧">
      <table>
        <thead><tr><th>相対パス</th><th>ペア</th><th>日時</th><th>結果</th><th>確認状態</th></tr></thead>
        <tbody>
          <tr v-for="row in data.items" :key="row.id">
            <td><button type="button" :aria-pressed="selected === row.operation_id" @click="selected = row.operation_id">{{ row.path }}</button></td>
            <td>{{ row.pair_id }}<small v-if="row.archived_generation">旧世代 {{ row.archived_generation }}</small></td>
            <td>{{ date(row.started_at) }}</td><td>{{ row.outcome }}</td><td>{{ row.reviewed ? '確認済み' : '未確認' }}</td>
          </tr>
        </tbody>
      </table>
    </div>
    <div class="actions pagination">
      <button v-if="cursors.length" type="button" :disabled="loading" @click="changePage()">前のページ</button>
      <button v-if="data?.next_before" type="button" @click="changePage(data.next_before)">次のページ</button>
    </div>

    <section v-if="selected" class="record-card" aria-labelledby="conflict-detail">
      <h3 id="conflict-detail">競合の詳細</h3>
      <QueryStatus :loading="detailLoading" :error="detailError" @retry="refreshDetail" />
      <template v-if="detail">
        <p class="file-path">{{ detail.path }}</p>
        <dl class="record-grid">
          <div><dt>理由</dt><dd>{{ detail.reason || '—' }}</dd></div>
          <div><dt>採用側</dt><dd>{{ side(detail.winner) }}</dd></div>
          <div><dt>退避側</dt><dd>{{ side(detail.backup_side) }}</dd></div>
        </dl>
        <div class="record-grid">
          <div v-for="name in (['local', 'remote'] as const)" :key="name" class="metadata">
            <h4>{{ side(name) }}</h4>
            <dl v-if="detail[name]">
              <dt>サイズ</dt><dd>{{ number(detail[name].size) }} B</dd>
              <dt>更新日時</dt><dd>{{ date(detail[name].modified_at) }}</dd>
              <dt>SHA-256</dt><dd><code>{{ detail[name].sha256 }}</code></dd>
            </dl>
            <p v-else>メタデータなし</p>
          </div>
        </div>
        <div class="actions">
          <p v-if="detail.reviewed || reviewID === selected" role="status">確認済み</p>
          <button v-else type="button" :disabled="reviewing || connection !== 'online'" @click="review">確認済みにする</button>
          <p v-if="reviewError" class="warning" role="alert">{{ reviewError }}</p>
        </div>
      </template>
      <h4>保存済み差分</h4>
      <QueryStatus :loading="diffLoading" :error="diffError" @retry="refreshDiff" />
      <template v-if="diff">
        <p v-if="!diff.available">{{ reason[diff.reason ?? ''] ?? '差分を表示できません。' }}</p>
        <p v-else-if="!diff.diff">テキスト差分はありません。</p>
        <div v-else class="table-scroll" tabindex="0" role="region" aria-label="左右の差分">
          <table v-if="hunks" class="difference">
            <thead><tr><th colspan="2">ローカル</th><th colspan="2">リモート</th></tr></thead>
            <tbody v-for="(hunk, i) in hunks" :key="i">
              <tr class="hunk"><th colspan="4">{{ hunk.header }}</th></tr>
              <tr v-for="(row, j) in hunk.rows" :key="j">
                <td class="line-number">{{ row.left?.number }}</td>
                <td :class="{ removed: row.changed && row.left }"><code v-if="row.left">{{ row.changed ? '− ' : '  ' }}{{ row.left.text }}</code><small v-if="row.left?.noNewline">末尾改行なし</small></td>
                <td class="line-number">{{ row.right?.number }}</td>
                <td :class="{ added: row.changed && row.right }"><code v-if="row.right">{{ row.changed ? '+ ' : '  ' }}{{ row.right.text }}</code><small v-if="row.right?.noNewline">末尾改行なし</small></td>
              </tr>
            </tbody>
          </table>
          <pre v-else>{{ diff.diff }}</pre>
        </div>
      </template>
    </section>
  </section>
</template>
