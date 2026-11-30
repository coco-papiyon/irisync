import { ref, shallowRef, watch } from 'vue'
import type { Ref } from 'vue'
import { APIError } from './api'
import { useDashboardContext } from './useDashboard'

export interface Page<T> {
  items: T[]
  next_before?: number
}

export interface EventRow {
  id: number
  pair_id: string
  archived_generation?: number
  at: string
  kind: string
  outcome: string
  path?: string
  operation_id?: string
  error_code?: string
}

export interface MetricsRow {
  pair_id: string
  archived_generation?: number
  last_success?: string
  pending_files: number
  scanned: number
  processed: number
  scan_total?: number
  process_total?: number
  applied_files: number
  failed_attempts: number
  size_skip_attempts: number
  excluded_observations: number
  sent_bytes: number
  received_bytes: number
  jobs: number
  job_milliseconds: number
  conflicts: number
  reconnects: number
  errors: number
}

export interface ConflictRow {
  id: number
  pair_id: string
  archived_generation?: number
  started_at: string
  finished_at?: string
  operation_id: string
  path: string
  backup_side?: string
  reason?: string
  outcome: string
  reviewed: boolean
}

export interface Metadata {
  sha256: string
  size: number
  modified_at: string
}

export interface ConflictDetail extends ConflictRow {
  local: Metadata | null
  remote: Metadata | null
  winner: string | null
}

export interface Difference {
  available: boolean
  reason?: string
  diff?: string
}

export function apiPath(path: string, values: Record<string, string | number | undefined>) {
  const query = new URLSearchParams()
  for (const [key, value] of Object.entries(values)) {
    if (value !== undefined && value !== '') query.set(key, String(value))
  }
  return query.size ? path + '?' + query : path
}

export const number = (value: number) => value.toLocaleString('ja-JP')

export function date(value?: string) {
  if (!value) return '—'
  const when = new Date(value)
  return Number.isNaN(when.valueOf()) ? value : when.toLocaleString('ja-JP')
}

export function errorMessage(error: unknown) {
  if (error instanceof APIError && error.status === 400) return '検索条件を確認してください。'
  if (error instanceof APIError && error.status === 404) return '対象の記録が見つかりません。'
  return '取得できませんでした。接続を確認して再試行してください。'
}

export function useQuery<T>(path: Ref<string>, { retainOnRefresh = false } = {}) {
  const { read, sessionRevision } = useDashboardContext()
  const data = shallowRef<T>()
  const loading = ref(false)
  const error = ref('')
  const revision = ref(0)
  watch([path, revision, sessionRevision], async ([target, , session], [previousTarget, , previousSession], onCleanup) => {
    const controller = new AbortController()
    onCleanup(() => controller.abort())
    const signal = controller.signal
    if (!retainOnRefresh || target !== previousTarget || session !== previousSession) data.value = undefined
    error.value = ''
    loading.value = Boolean(target)
    if (!target) return
    try {
      const next = await read<T>(target, signal)
      if (!signal.aborted) data.value = next
    } catch (failure) {
      if (!signal.aborted) error.value = errorMessage(failure)
    } finally {
      if (!signal.aborted) loading.value = false
    }
  }, { immediate: true })
  return { data, loading, error, refresh: () => { revision.value++ } }
}
