export interface Progress {
  scan_total: number | null
  process_total: number | null
  scanned: number
  processed: number
  pending_files: number
  initial_sync_completed: boolean
  sent_bytes: number
  received_bytes: number
}

export interface Pair {
  id: string
  desired_state: 'running' | 'stopped'
  actual_state: string
  phase: string
  connection_state: string
  progress: Progress
}

export type Action = 'start' | 'stop' | 'immediate' | 'sync'

export interface Operation {
  id: string
  pair_id?: string
  kind: string
  state: 'queued' | 'running' | 'succeeded' | 'failed'
  error?: { code: string }
}

export interface Snapshot {
  pairs: Pair[]
  operations: Operation[]
}

export class APIError extends Error {
  constructor(public readonly status: number, public readonly code?: string) {
    super('Irisync API request failed')
  }
}

export async function request(path: string, token: string, signal: AbortSignal, init?: RequestInit) {
  const headers = new Headers(init?.headers)
  if (token) headers.set('Authorization', 'Bearer ' + token)
  const response = await fetch('/api/v1/' + path, {
    ...init,
    headers,
    signal,
    cache: 'no-store',
    redirect: 'error',
    credentials: 'omit',
  })
  if (!response.ok) {
    const body = await response.json().catch(() => null)
    throw new APIError(response.status, body?.error?.code)
  }
  return response
}
