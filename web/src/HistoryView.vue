<script setup lang="ts">
import { computed, ref } from 'vue'
import QueryStatus from './QueryStatus.vue'
import { apiPath, date, useQuery } from './details'
import type { EventRow, Page } from './details'
import { useDashboardContext } from './useDashboard'

const { snapshot } = useDashboardContext()
const pair = ref('')
const mode = ref('events')
const relative = ref('')
const filter = ref({ pair: '', mode: 'events', relative: '' })
const cursors = ref<number[]>([])
const target = computed(() => {
  const { pair, mode, relative } = filter.value
  const before = cursors.value.at(-1)
  if (mode === 'file') {
    return apiPath('pairs/' + encodeURIComponent(pair) + '/files/history', { before, path: relative, limit: 50 })
  }
  return apiPath('events', { pair, before, kind: mode === 'operation' ? mode : undefined, limit: 50 })
})
const { data, loading, error, refresh } = useQuery<Page<EventRow>>(target)

function search() {
  if (mode.value === 'file' && !pair.value.trim()) return
  filter.value = { pair: pair.value, mode: mode.value, relative: relative.value }
  cursors.value = []
  refresh()
}
</script>

<template>
  <section class="panel record-panel" aria-labelledby="history-title">
    <h2 id="history-title">履歴</h2>
    <form class="record-form" @submit.prevent="search">
      <label>ペア ID
        <input v-model="pair" list="history-pairs" :required="mode === 'file'" placeholder="全ペア">
      </label>
      <datalist id="history-pairs">
        <option v-for="item in snapshot?.pairs" :key="item.id" :value="item.id" />
      </datalist>
      <label>種別
        <select v-model="mode">
          <option value="events">全イベント</option>
          <option value="operation">HTTP 操作</option>
          <option value="file">ファイル履歴</option>
        </select>
      </label>
      <label v-if="mode === 'file'">相対パス <input v-model="relative"></label>
      <button type="submit">検索</button>
    </form>
    <QueryStatus :loading="loading" :error="error" @retry="refresh" />
    <template v-if="data">
      <p v-if="!data.items.length">該当する履歴はありません。</p>
      <div v-else class="table-scroll" tabindex="0" role="region" aria-label="履歴一覧">
        <table>
          <thead><tr><th>日時</th><th>ペア</th><th>種別</th><th>結果</th><th>相対パス</th><th>操作 ID</th><th>エラーコード</th></tr></thead>
          <tbody>
            <tr v-for="event in data.items" :key="event.id">
              <td>{{ date(event.at) }}</td>
              <td>{{ event.pair_id || '全体' }}<small v-if="event.archived_generation">旧世代 {{ event.archived_generation }}</small></td>
              <td>{{ event.kind }}</td><td>{{ event.outcome }}</td><td>{{ event.path || '—' }}</td>
              <td>{{ event.operation_id || '—' }}</td><td>{{ event.error_code || '—' }}</td>
            </tr>
          </tbody>
        </table>
      </div>
    </template>
    <div class="actions pagination">
      <button v-if="cursors.length" type="button" :disabled="loading" @click="cursors.pop()">前のページ</button>
      <button v-if="data?.next_before" type="button" @click="cursors.push(data.next_before)">次のページ</button>
    </div>
  </section>
</template>
