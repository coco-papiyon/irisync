import { createParser } from 'eventsource-parser'
import { computed, onMounted, onUnmounted, ref } from 'vue'
import { APIError, request } from './api'
import type { Action, Operation, Snapshot } from './api'

type Connection = 'loading' | 'online' | 'offline' | 'auth'
type Notice = { action: Action; state: 'sending' | Operation['state'] | 'expired' | 'unknown'; code?: string }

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
  const notices = ref(new Map<string, Map<Action, Notice>>())
  const selected = computed(() => snapshot.value?.pairs.find(pair => pair.id === selectedID.value))
  const selectedNotices = computed(() => [...(notices.value.get(selectedID.value)?.values() ?? [])])
  let token = ''
  let session: AbortController | undefined

  function apply(value: Snapshot) {
    snapshot.value = value
    for (const id of notices.value.keys()) {
      if (!value.pairs.some(pair => pair.id === id)) notices.value.delete(id)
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
    notices.value.clear()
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
    session = new AbortController()
    void connect(session)
  }

  function stop() {
    session?.abort()
  }

  function resume(event: PageTransitionEvent) {
    if (event.persisted && connection.value !== 'auth') {
      for (const actions of notices.value.values()) {
        for (const notice of actions.values()) {
          if (pending(notice.state)) notice.state = 'unknown'
        }
      }
      start(token)
    }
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
      (snapshot.value?.operations.some(op => op.pair_id === pair && op.kind === kind && pending(op.state)) ?? false)
  }

  function allowed(pair: string, action: Action) {
    const current = snapshot.value?.pairs.find(item => item.id === pair)
    if (!current || connection.value !== 'online' || isPending(pair, action)) return false
    if (action === 'start') return current.desired_state === 'stopped' || current.actual_state === 'error'
    if (action === 'stop') return current.desired_state === 'running'
    if (action === 'immediate') return current.desired_state === 'running' || current.actual_state === 'stopping'
    return current.desired_state === 'running' && current.actual_state === 'running' && current.connection_state === 'connected'
  }

  async function run(pair: string, action: Action) {
    const active = session
    if (!active || active.signal.aborted || !allowed(pair, action)) return

    if (!notices.value.has(pair)) notices.value.set(pair, new Map())
    const pairNotices = notices.value.get(pair)
    const isCurrent = () => !active.signal.aborted && notices.value.get(pair) === pairNotices

    function report(state: Notice['state'], code?: string) {
      if (isCurrent()) pairNotices?.set(action, { action, state, code })
    }

    report('sending')
    const kind = actionKind(action)
    const body = kind === 'stop' ? JSON.stringify({ immediate: action === 'immediate' }) : undefined
    let operation: Operation
    try {
      const response = await request('pairs/' + encodeURIComponent(pair) + '/' + kind, token,
        AbortSignal.any([active.signal, AbortSignal.timeout(15_000)]), {
          method: 'POST',
          headers: body ? { 'Content-Type': 'application/json' } : undefined,
          body,
        })
      if (response.status !== 202) throw new Error('Unexpected operation response')
      operation = await response.json()
    } catch (error) {
      if (error instanceof APIError && error.status === 401) requireToken(active)
      else if (error instanceof APIError) report('failed', error.code)
      else report('unknown')
      return
    }

    while (isCurrent()) {
      report(operation.state, operation.error?.code)
      if (!pending(operation.state)) return
      await delay(750, active.signal)
      if (!isCurrent()) return
      const latest = snapshot.value?.operations.find(item => item.id === operation.id)
      if (latest && !pending(latest.state)) {
        report(latest.state, latest.error?.code)
        return
      }
      if (connection.value !== 'online') continue
      try {
        const response = await request('operations/' + encodeURIComponent(operation.id), token,
          AbortSignal.any([active.signal, AbortSignal.timeout(15_000)]))
        operation = await response.json()
      } catch (error) {
        if (error instanceof APIError && error.status === 401) {
          requireToken(active)
          return
        }
        if (error instanceof APIError && error.status === 404) {
          report('expired')
          return
        }
      }
    }
  }

  return { snapshot, connection, invalidToken, selected, selectedID, selectedNotices, authenticate: start, allowed, run }
}
