import { createParser } from 'eventsource-parser'
import { computed, inject, onMounted, onUnmounted, ref } from 'vue'
import type { InjectionKey } from 'vue'
import { APIError, request } from './api'
import type { Action, Operation, PairAction, Snapshot, Startup } from './api'

type Connection = 'loading' | 'online' | 'offline' | 'auth'
type Notice = {
  action: Action
  state: 'sending' | Operation['state'] | 'expired' | 'unknown'
  operationID?: string
  code?: string
}

function delay(ms: number, signal: AbortSignal) {
  return new Promise<void>(resolve => {
    if (signal.aborted) return resolve()
    const finish = () => {
      clearTimeout(timer)
      signal.removeEventListener('abort', finish)
      resolve()
    }
    const timer = setTimeout(finish, ms)
    signal.addEventListener('abort', finish, { once: true })
  })
}

function pending(state: Notice['state']) {
  return state === 'queued' || state === 'running' || state === 'sending'
}

const actionKind = (action: Action) => action === 'immediate' ? 'stop' : action

export function useDashboard() {
  const snapshot = ref<Snapshot | null>(null)
  const connection = ref<Connection>('loading')
  const invalidToken = ref(false)
  const selectedID = ref('')
  const configRevision = ref(0)
  const sessionRevision = ref(0)
  const notices = ref(new Map<string, Map<Action, Notice>>())
  const selected = computed(() => snapshot.value?.pairs.find(pair => pair.id === selectedID.value))
  const selectedNotices = computed(() => [...(notices.value.get(selectedID.value)?.values() ?? [])])
  let token = ''
  let session: AbortController | undefined

  function apply(value: Snapshot) {
    snapshot.value = value
    for (const id of notices.value.keys()) {
      if (id && !value.pairs.some(pair => pair.id === id)) notices.value.delete(id)
    }
    if (!value.pairs.some(pair => pair.id === selectedID.value)) {
      selectedID.value = value.pairs[0]?.id ?? ''
    }
  }

  function requireToken(active: AbortController) {
    if (session !== active || active.signal.aborted) return
    invalidToken.value = token !== ''
    token = ''
    active.abort()
    snapshot.value = null
    selectedID.value = ''
    for (const actions of notices.value.values()) {
      for (const [action, notice] of actions) {
        if (!pending(notice.state)) actions.delete(action)
      }
    }
    connection.value = 'auth'
  }

  async function connect(active: AbortController) {
    let retry = 1000
    while (!active.signal.aborted) {
      const attempt = new AbortController()
      const signal = AbortSignal.any([active.signal, attempt.signal])
      let watchdog: ReturnType<typeof setTimeout> | undefined
      const renewDeadline = () => {
        clearTimeout(watchdog)
        watchdog = setTimeout(() => attempt.abort(), 45_000)
      }
      renewDeadline()
      try {
        const status = await request('status', token, signal)
        const initial: Snapshot = await status.json()
        if (signal.aborted) continue
        apply(initial)
        const events = await request('stream', token, signal, { headers: { Accept: 'text/event-stream' } })
        if (!events.body || !events.headers.get('Content-Type')?.startsWith('text/event-stream')) {
          throw new Error('Unexpected stream response')
        }

        const parser = createParser({
          onEvent(event) {
            if (event.event === 'snapshot' && !signal.aborted) {
              apply(JSON.parse(event.data) as Snapshot)
              connection.value = 'online'
              retry = 1000
            }
          },
        })
        const reader = events.body.pipeThrough(new TextDecoderStream()).getReader()
        try {
          while (!signal.aborted) {
            const { done, value } = await reader.read()
            if (done) break
            renewDeadline()
            parser.feed(value)
          }
        } finally {
          await reader.cancel().catch(() => {})
          reader.releaseLock()
        }
      } catch (error) {
        if (error instanceof APIError && error.status === 401) requireToken(active)
      } finally {
        clearTimeout(watchdog)
        attempt.abort()
      }
      if (!active.signal.aborted) {
        connection.value = 'offline'
        await delay(retry, active.signal)
        retry = Math.min(retry * 2, 15_000)
      }
    }
  }

  function start(value: string) {
    session?.abort()
    token = value
    invalidToken.value = false
    connection.value = snapshot.value ? 'offline' : 'loading'
    const active = new AbortController()
    session = active
    sessionRevision.value++
    void connect(active)
    for (const [pair, actions] of notices.value) {
      for (const [action, notice] of actions) {
        if (notice.operationID) {
          void follow(pair, action, notice.operationID, actions, active)
        } else if (notice.state === 'sending') {
          actions.set(action, { action, state: 'unknown' })
        }
      }
    }
  }

  function stop() {
    session?.abort()
  }

  function resume(event: PageTransitionEvent) {
    if (event.persisted && connection.value !== 'auth') start(token)
  }

  onMounted(() => {
    start('')
    window.addEventListener('pagehide', stop)
    window.addEventListener('pageshow', resume)
  })
  onUnmounted(() => {
    window.removeEventListener('pagehide', stop)
    window.removeEventListener('pageshow', resume)
    stop()
    token = ''
  })

  function isPending(pair: string, action: Action) {
    const kind = actionKind(action)
    const local = notices.value.get(pair)
    return [...(local?.values() ?? [])].some(notice => actionKind(notice.action) === kind && pending(notice.state)) ||
      (snapshot.value?.operations.some(op => (op.pair_id ?? '') === pair && op.kind === kind && pending(op.state)) ?? false)
  }

  function allowed(pair: string, action: PairAction) {
    const current = snapshot.value?.pairs.find(item => item.id === pair)
    if (!current || connection.value !== 'online' || isPending(pair, action)) return false
    if (action === 'start') return current.desired_state === 'stopped' || current.actual_state === 'error'
    if (action === 'stop') return current.desired_state === 'running'
    if (action === 'immediate') return current.desired_state === 'running' || current.actual_state === 'stopping'
    return current.desired_state === 'running' && current.actual_state === 'running' && current.connection_state === 'connected'
  }

  function run(pair: string, action: PairAction) {
    if (!allowed(pair, action)) return
    const kind = actionKind(action)
    const body = kind === 'stop' ? { immediate: action === 'immediate' } : undefined
    void submit(pair, action, 'pairs/' + encodeURIComponent(pair) + '/' + kind, 'POST', body)
  }

  function configure(pair: string, action: 'startup' | 'reload', mode: Startup | null = null) {
    if (connection.value !== 'online' || isPending(pair, action)) return
    if (action === 'reload') void submit('', action, 'config/reload', 'POST')
    else void submit(pair, action, 'pairs/' + encodeURIComponent(pair) + '/startup', 'PUT', { mode })
  }

  async function read<T>(path: string, signal: AbortSignal, init?: RequestInit): Promise<T> {
    const active = session
    if (!active) throw new Error('Session unavailable')
    const combined = AbortSignal.any([signal, active.signal, AbortSignal.timeout(15_000)])
    try {
      const response = await request(path, token, combined, init)
      const data: T = await response.json()
      combined.throwIfAborted()
      return data
    } catch (error) {
      if (error instanceof APIError && error.status === 401 && !combined.aborted) requireToken(active)
      throw error
    }
  }

  async function submit(pair: string, action: Action, path: string, method: string, body?: object) {
    const active = session
    if (!active || active.signal.aborted) return

    if (!notices.value.has(pair)) notices.value.set(pair, new Map())
    const actions = notices.value.get(pair)!
    actions.set(action, { action, state: 'sending' })
    try {
      const response = await request(path, token,
        AbortSignal.any([active.signal, AbortSignal.timeout(15_000)]), {
          method,
          headers: body ? { 'Content-Type': 'application/json' } : undefined,
          body: body && JSON.stringify(body),
        })
      if (response.status !== 202) throw new Error('Unexpected operation response')
      const operation: Operation = await response.json()
      if (active.signal.aborted || notices.value.get(pair) !== actions) return
      recordOperation(actions, action, operation)
      if (pending(operation.state)) void follow(pair, action, operation.id, actions, active)
    } catch (error) {
      if (active.signal.aborted || notices.value.get(pair) !== actions) return
      if (error instanceof APIError && error.status === 401) {
        actions.delete(action)
        requireToken(active)
      } else {
        actions.set(action, error instanceof APIError
          ? { action, state: 'failed', code: error.code }
          : { action, state: 'unknown' })
      }
    }
  }

  function recordOperation(actions: Map<Action, Notice>, action: Action, operation: Operation) {
    actions.set(action, { action, state: operation.state, code: operation.error?.code,
      operationID: pending(operation.state) ? operation.id : undefined })
    if ((action === 'startup' || action === 'reload') && operation.state === 'succeeded') configRevision.value++
  }

  async function follow(pair: string, action: Action, id: string, actions: Map<Action, Notice>, active: AbortController) {
    const isCurrent = () => !active.signal.aborted && notices.value.get(pair) === actions
    const latest = () => snapshot.value?.operations.find(item => item.id === id)
    while (isCurrent()) {
      await delay(750, active.signal)
      if (!isCurrent()) return
      const saved = latest()
      if (saved && !pending(saved.state)) {
        recordOperation(actions, action, saved)
        return
      }
      if (connection.value !== 'online') continue
      try {
        const response = await request('operations/' + encodeURIComponent(id), token,
          AbortSignal.any([active.signal, AbortSignal.timeout(15_000)]))
        const operation: Operation = await response.json()
        if (!isCurrent()) return
        recordOperation(actions, action, operation)
        if (!pending(operation.state)) return
      } catch (error) {
        if (!isCurrent()) return
        if (error instanceof APIError && error.status === 401) {
          requireToken(active)
          return
        }
        if (error instanceof APIError && error.status === 404) {
          const saved = latest()
          if (saved && !pending(saved.state)) recordOperation(actions, action, saved)
          else actions.set(action, { action, state: 'expired' })
          return
        }
      }
    }
  }

  return {
    snapshot, connection, invalidToken, selected, selectedID, selectedNotices, authenticate: start, allowed, run,
    read, configure, isPending, configRevision, sessionRevision,
    notice: (pair: string, action: Action) => notices.value.get(pair)?.get(action),
  }
}

export const dashboardKey: InjectionKey<ReturnType<typeof useDashboard>> = Symbol('dashboard')

export function useDashboardContext() {
  const dashboard = inject(dashboardKey)
  if (!dashboard) throw new Error('Dashboard context unavailable')
  return dashboard
}
