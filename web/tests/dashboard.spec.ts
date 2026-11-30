import { randomBytes } from 'node:crypto'
import { createServer } from 'node:http'
import type { ServerResponse } from 'node:http'
import { expect, test } from '@playwright/test'
import { createServer as createViteServer } from 'vite'
import type { ViteDevServer } from 'vite'
import type { Operation, Pair, Snapshot } from '../src/api'

const token = randomBytes(32).toString('hex')
let snapshot: Snapshot
let authenticated: boolean
let acceptedToken: string
let online: boolean
let actionCount: number
let forceStop: boolean
let lookupCount: number
let result: Operation | undefined
let vite: ViteDevServer
let url: string
const streams = new Set<ServerResponse>()

function pair(id: string, running: boolean): Pair {
  return {
    id, desired_state: running ? 'running' : 'stopped',
    actual_state: running ? 'running' : 'stopped',
    phase: running ? 'watching' : 'none',
    connection_state: running ? 'connected' : 'disconnected',
    progress: {
      scan_total: null, process_total: 4, scanned: 5, processed: 3,
      pending_files: 1, initial_sync_completed: running, sent_bytes: 20, received_bytes: 10,
    },
  }
}

function writeSnapshot(stream: ServerResponse) {
  stream.write('event: snapshot\r\ndata: ' + JSON.stringify(snapshot) + '\r\n\r\n')
}

const server = createServer(async (req, res) => {
  const send = (status: number, value: unknown) => {
    res.writeHead(status, { 'Content-Type': 'application/json' })
    res.end(JSON.stringify(value))
  }
  if (authenticated && req.headers.authorization !== 'Bearer ' + acceptedToken) {
    send(401, { error: { code: 'unauthorized' } })
    return
  }
  if (!online) {
    send(503, {})
    return
  }
  if (req.url === '/api/v1/status') {
    send(200, snapshot)
    return
  }
  if (req.url === '/api/v1/stream') {
    streams.add(res)
    res.on('close', () => streams.delete(res))
    res.writeHead(200, { 'Content-Type': 'text/event-stream' })
    res.write(': heartbeat\r\n\r\n')
    writeSnapshot(res)
    return
  }
  if (req.method === 'POST' && req.url?.startsWith('/api/v1/pairs/')) {
    const [, id, kind] = req.url.match(/\/pairs\/([^/]+)\/(start|stop|sync)$/) ?? []
    let body = ''
    for await (const chunk of req) body += chunk
    if (kind === 'stop') forceStop = JSON.parse(body).immediate
    actionCount++
    const operation: Operation = { id: String(actionCount), pair_id: id, kind, state: 'queued' }
    snapshot.operations = [operation]
    result = operation
    send(202, operation)
    return
  }
  if (req.url === '/api/v1/operations/' + actionCount) {
    lookupCount++
    send(result ? 200 : 404, result ?? {})
    return
  }
  send(404, {})
})

test.beforeAll(async () => {
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve))
  const addr = server.address()
  if (!addr || typeof addr === 'string') throw new Error('API fixture failed to bind')
  process.env.IRISYNC_DEV_API = 'http://127.0.0.1:' + addr.port
  vite = await createViteServer({ server: { port: 0 } })
  await vite.listen()
  const target = vite.httpServer?.address()
  if (!target || typeof target === 'string') throw new Error('Vite fixture failed to bind')
  url = 'http://127.0.0.1:' + target.port
})

test.beforeEach(() => {
  snapshot = { pairs: [pair('alpha', false), pair('beta', true)], operations: [] }
  authenticated = false
  acceptedToken = token
  online = true
  actionCount = 0
  lookupCount = 0
  forceStop = false
  result = undefined
})

test.afterAll(async () => {
  await new Promise<void>(resolve => {
    server.close(() => resolve())
    server.closeAllConnections()
  })
  await vite?.close()
})

test('shows counts, starts and stops, confirms immediate stopping, and reports failed sync', async ({ page }) => {
  await page.setViewportSize({ width: 360, height: 800 })
  await page.goto(url)
  await expect(page.getByRole('status', { name: '' }).filter({ hasText: '接続中' })).toBeVisible()
  await expect(page.getByText('5 件 · 総数未確定')).toBeVisible()
  await expect(page.getByRole('progressbar')).toHaveCount(1)
  await expect(page.getByRole('progressbar')).toHaveAttribute('value', '75')
  await expect(page.getByRole('button', { name: '手動同期' })).toBeDisabled()
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(360)

  await page.getByRole('button', { name: '設定', exact: true }).focus()
  await page.keyboard.press('Tab')
  await expect(page.getByRole('button', { name: /alpha/ })).toBeFocused()
  expect(await page.getByRole('button', { name: /alpha/ }).evaluate(el => getComputedStyle(el).outlineStyle)).toBe('solid')
  await page.keyboard.press('Tab')
  await expect(page.getByRole('button', { name: /beta/ })).toBeFocused()
  await page.keyboard.press('Enter')
  await expect(page.getByRole('heading', { name: 'beta' })).toBeVisible()
  await page.getByRole('button', { name: /alpha/ }).click()

  const start = page.getByRole('button', { name: '開始', exact: true })
  await start.click()
  await expect(page.getByText('受付済み')).toBeVisible()
  await expect(start).toBeDisabled()
  await expect.poll(() => lookupCount).toBeGreaterThan(0)
  expect(actionCount).toBe(1)
  result = { id: '1', kind: 'start', state: 'succeeded' }
  snapshot.pairs[0] = pair('alpha', true)
  for (const stream of streams) writeSnapshot(stream)
  await expect(page.getByText('開始 完了')).toBeVisible()

  const sync = page.getByRole('button', { name: '手動同期' })
  await sync.click()
  await expect(sync).toBeDisabled()
  result = { id: '2', kind: 'sync', state: 'failed', error: { code: 'pair_not_ready' } }
  await expect(page.getByText(/ペアが手動同期できる状態にありません/)).toBeVisible()

  const immediate = page.getByRole('button', { name: '即時停止', exact: true })
  await immediate.click()
  const dialog = page.getByRole('dialog')
  await expect(dialog.getByText('alpha')).toBeVisible()
  await expect(dialog.getByRole('button', { name: 'キャンセル' })).toBeFocused()
  await page.keyboard.press('Escape')
  await expect(dialog).toBeHidden()
  expect(actionCount).toBe(2)
  await immediate.click()
  await dialog.getByRole('button', { name: '即時停止する' }).click()
  await expect.poll(() => forceStop).toBe(true)
  result = { id: '3', kind: 'stop', state: 'succeeded' }
  snapshot.pairs[0] = pair('alpha', false)
  snapshot.operations = []
  for (const stream of streams) writeSnapshot(stream)
  await expect(page.getByText('即時停止 完了')).toBeVisible()

  await page.getByRole('button', { name: /beta/ }).click()
  await page.getByRole('button', { name: '通常停止' }).click()
  await expect.poll(() => actionCount).toBe(4)
  expect(forceStop).toBe(false)
})

test('uses memory-only bearer auth and replaces stale pairs and expired operations on reconnect', async ({ page }) => {
  authenticated = true
  await page.goto(url)
  const login = page.getByRole('button', { name: '接続する' })
  const input = page.getByLabel('アクセストークン')
  await input.fill(randomBytes(32).toString('hex'))
  await login.click()
  await expect(page.getByRole('alert')).toHaveText('認証に失敗しました。トークンを確認してください。')
  await input.fill(token)
  await login.click()
  await expect(page.getByRole('heading', { name: 'alpha' })).toBeVisible()
  await page.getByRole('button', { name: '開始', exact: true }).click()
  await expect(page.getByText('受付済み')).toBeVisible()

  online = false
  for (const stream of streams) stream.end()
  await expect(page.getByText(/最後に取得した状態/)).toBeVisible()
  await expect(page.getByRole('heading', { name: 'alpha' })).toBeVisible()
  await expect(page.getByRole('button', { name: '開始', exact: true })).toBeDisabled()
  snapshot = { pairs: [pair('alpha', true), pair('gamma', false)], operations: [] }
  result = undefined
  online = true
  await expect(page.getByRole('button', { name: /gamma/ })).toBeVisible()
  await expect(page.getByRole('button', { name: /beta/ })).toHaveCount(0)
  await expect(page.getByText(/操作の照会期限が切れました/)).toBeVisible()

  snapshot = { pairs: [], operations: [] }
  for (const stream of streams) writeSnapshot(stream)
  await expect(page.getByText('同期ペアが設定されていません。')).toBeVisible()

  expect(await page.evaluate(() => [location.search, localStorage.length, sessionStorage.length, document.cookie])).toEqual(['', 0, 0, ''])
  await page.reload()
  await expect(input).toBeVisible()
  await page.close()
  await expect.poll(() => streams.size).toBe(0)
})

test('resumes an accepted operation after bearer reauthentication', async ({ page }) => {
  authenticated = true
  await page.goto(url)
  const login = page.getByRole('button', { name: '接続する' })
  const input = page.getByLabel('アクセストークン')
  await input.fill(token)
  await login.click()
  const start = page.getByRole('button', { name: '開始', exact: true })
  await start.click()
  await expect(page.getByText('受付済み')).toBeVisible()

  acceptedToken = randomBytes(32).toString('hex')
  await expect(input).toBeVisible()
  await expect(page.getByRole('navigation', { name: '同期ペア' })).toHaveCount(0)
  await input.fill(acceptedToken)
  await login.click()
  await expect(page.getByText('受付済み')).toBeVisible()
  await expect(start).toBeDisabled()
  result = { id: '1', kind: 'start', state: 'failed', error: { code: 'operation_canceled' } }
  await expect(page.getByText(/操作は取り消されました/)).toBeVisible()
  expect(actionCount).toBe(1)
})

test('resumes checking an accepted operation when the page returns from the back-forward cache', async ({ page }) => {
  await page.goto(url)
  await page.getByRole('button', { name: '開始', exact: true }).click()
  await expect(page.getByText('受付済み')).toBeVisible()
  await page.evaluate(() => {
    window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true }))
  })
  snapshot.pairs[0] = pair('alpha', true)
  result = { id: '1', kind: 'start', state: 'succeeded' }
  await page.evaluate(() => {
    window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true }))
  })
  await expect(page.getByText('開始 完了')).toBeVisible()
  expect(actionCount).toBe(1)
})

test('filters and pages history, ignores a superseded request, and displays archived metrics', async ({ page }) => {
  let release: () => void = () => {}
  const held = new Promise<void>(resolve => { release = resolve })
  const event = (id: number, kind: string) => ({ id, pair_id: 'alpha', at: '2026-11-01T00:00:00Z', kind, outcome: 'confirmed' })
  await page.route('**/api/v1/events?*', async route => {
    const query = new URL(route.request().url()).searchParams
    if (query.get('pair') === 'beta') {
      await held
      await route.fulfill({ json: { items: [event(9, 'stale_result')] } }).catch(() => {})
      return
    }
    const kind = query.has('before') ? 'older_result' : 'newest_result'
    await route.fulfill({ json: { items: [event(7, kind)], next_before: query.has('before') ? undefined : 7 } })
  })
  await page.route('**/api/v1/pairs/alpha/files/history?*', async route => {
    const query = new URL(route.request().url()).searchParams
    expect(query.get('path')).toBe('folder/name & space.txt')
    await route.fulfill({ json: { items: [{ ...event(2, 'file_history'), path: query.get('path') }] } })
  })
  await page.route('**/api/v1/metrics', route => route.fulfill({ json: [{
    pair_id: 'alpha', archived_generation: 3, applied_files: 2, failed_attempts: 1, errors: 0,
    conflicts: 1, reconnects: 0, size_skip_attempts: 0, excluded_observations: 0, jobs: 3,
    job_milliseconds: 123, pending_files: 0, scanned: 5, processed: 2, sent_bytes: 456, received_bytes: 789,
  }] }))

  await page.goto(url)
  await page.getByRole('button', { name: '履歴', exact: true }).click()
  await expect(page.getByText('newest_result')).toBeVisible()
  await page.getByRole('button', { name: '次のページ' }).click()
  await expect(page.getByText('older_result')).toBeVisible()
  await expect(page.getByRole('button', { name: '次のページ' })).toHaveCount(0)
  await page.getByRole('button', { name: '前のページ' }).click()
  await expect(page.getByText('newest_result')).toBeVisible()
  await page.getByLabel('ペア ID').fill('beta')
  const stale = page.waitForRequest(request => request.url().includes('pair=beta'))
  await page.getByRole('button', { name: '検索' }).click()
  await stale
  await page.getByLabel('ペア ID').fill('alpha')
  await page.getByLabel('種別').selectOption('file')
  await page.getByLabel('相対パス').fill('folder/name & space.txt')
  await page.getByRole('button', { name: '検索' }).click()
  await expect(page.getByText('file_history')).toBeVisible()
  release()
  await expect(page.getByText('file_history')).toBeVisible()
  await expect(page.getByText('stale_result')).toHaveCount(0)
  await page.getByRole('button', { name: 'メトリクス', exact: true }).click()
  await expect(page.getByText('旧世代 3')).toBeVisible()
  await expect(page.getByText('456 B')).toBeVisible()
})

test('renders saved conflicts as text on narrow screens and reviews the selected record', async ({ page }) => {
  let reviewed = false
  const row = { id: 2, pair_id: 'alpha', path: 'text.txt', started_at: '2026-11-01T00:00:00Z', outcome: 'confirmed', operation_id: 'text' }
  await page.route('**/api/v1/conflicts?*', route => route.fulfill({ json: { items: [
    { ...row, reviewed }, { ...row, id: 1, path: 'binary.dat', operation_id: 'binary', reviewed: false },
  ] } }))
  await page.route(/\/api\/v1\/conflicts\/(text|binary)$/, route => route.fulfill({ json: {
    ...row, reviewed, winner: 'local', backup_side: 'remote',
    local: { size: 12, sha256: 'a'.repeat(64), modified_at: row.started_at }, remote: null,
  } }))
  await page.route('**/api/v1/conflicts/text/diff', route => route.fulfill({ json: {
    available: true, diff: '--- A\n+++ B\n@@ -1,1 +1,2 @@\n-<em>literal</em>\n+remote\n+second\n@@ -12,1 +13,0 @@\n-final local line\n\\ No newline at end of file\n',
  } }))
  await page.route('**/api/v1/conflicts/binary/diff', route => route.fulfill({ json: { available: false, reason: 'binary' } }))
  await page.route('**/api/v1/conflicts/text/review', route => {
    expect(route.request().method()).toBe('PUT')
    reviewed = true
    return route.fulfill({ json: { reviewed } })
  })
  await page.setViewportSize({ width: 360, height: 800 })
  await page.goto(url)
  await page.getByRole('button', { name: '競合', exact: true }).click()
  await page.getByRole('button', { name: 'text.txt' }).click()
  const diff = page.getByRole('region', { name: '左右の差分' })
  await expect(diff.getByText('− <em>literal</em>')).toBeVisible()
  await expect(diff.locator('em')).toHaveCount(0)
  await expect(diff.getByText('末尾改行なし')).toBeVisible()
  const deletion = diff.getByRole('row', { name: /final local line/ })
  await expect(deletion.getByRole('cell').nth(0)).toHaveText('12')
  await expect(deletion.getByRole('cell').nth(2)).toHaveText('')
  expect(await page.evaluate(() => document.documentElement.scrollWidth)).toBeLessThanOrEqual(360)
  await page.getByRole('button', { name: '確認済みにする' }).click()
  await expect(page.getByRole('row', { name: /text.txt.*確認済み/ })).toBeVisible()
  await page.getByRole('button', { name: 'binary.dat' }).click()
  await expect(page.getByText('バイナリファイルです。')).toBeVisible()
  await expect(diff).toHaveCount(0)
})

test('tracks startup overrides, reloads configuration, and hides settings after authorization is lost', async ({ page }) => {
  let mode = 'stop'
  let limit = 20
  let reloads = 0
  const requestedModes: (string | null)[] = []
  await page.route('**/api/v1/config', route => route.fulfill({ json: {
    listen: '127.0.0.1:8080', min_delay: '1s', idle_delay: '1s', max_delay: '1m', full_scan_interval: '10m', retry_interval: '5s',
    max_file_size: 100, max_concurrent_pairs: 1, max_transfers_per_pair: 1, history_retention_days: 30,
    pairs: [{ id: 'alpha', startup_mode: mode, max_file_size: limit, exclude_count: 2 }],
  } }))
  function accept(kind: string, pair_id?: string) {
    const op: Operation = { id: String(++actionCount), kind, pair_id, state: 'queued' }
    result = { ...op, state: 'succeeded' }
    return op
  }
  await page.route('**/api/v1/pairs/alpha/startup', route => {
    const next = route.request().postDataJSON().mode
    expect(route.request().method()).toBe('PUT')
    requestedModes.push(next)
    mode = next ?? 'stop'
    return route.fulfill({ status: 202, json: accept('startup', 'alpha') })
  })
  await page.route('**/api/v1/config/reload', route => {
    const op = accept('reload')
    if (++reloads === 1) result = { ...op, state: 'failed', error: { code: 'invalid_config' } }
    else limit = 30
    return route.fulfill({ status: 202, json: op })
  })
  await page.goto(url)
  await page.getByRole('button', { name: '設定', exact: true }).click()
  await expect(page.getByText('20 B', { exact: true })).toBeVisible()
  await page.getByLabel('次回の起動方針').selectOption('start')
  await page.getByRole('button', { name: '上書きを保存' }).click()
  await expect(page.getByText(/起動方針 完了/)).toBeVisible()
  await page.getByRole('button', { name: '上書きを解除' }).click()
  await expect.poll(() => requestedModes).toEqual(['start', null])
  const reload = page.getByRole('button', { name: 'YAML を再読込' })
  await reload.click()
  await expect(page.getByText(/設定が受理されませんでした/)).toBeVisible()
  await expect(page.getByText('20 B', { exact: true })).toBeVisible()
  await page.getByLabel('次回の起動方針').selectOption('restore')
  await reload.click()
  await expect(page.getByText('30 B', { exact: true })).toBeVisible()
  await expect(page.getByLabel('次回の起動方針')).toHaveValue('restore')
  await page.route('**/api/v1/config', route => route.fulfill({ status: 401, json: { error: { code: 'unauthorized' } } }))
  await page.getByRole('button', { name: '更新', exact: true }).click()
  await expect(page.getByLabel('アクセストークン')).toBeVisible()
  await expect(page.getByText('30 B', { exact: true })).toHaveCount(0)
})

test('refreshes the open detail page after browser back-forward restoration', async ({ page }) => {
  let update = 1
  await page.route('**/api/v1/events?*', route => route.fulfill({ json: { items: [{
    id: update, pair_id: 'alpha', at: '2026-11-01T00:00:00Z', kind: 'version_' + update, outcome: 'confirmed',
  }] } }))
  await page.goto(url)
  await page.getByRole('button', { name: '履歴', exact: true }).click()
  await expect(page.getByText('version_1')).toBeVisible()
  await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent('pagehide', { persisted: true })))
  update = 2
  await page.evaluate(() => window.dispatchEvent(new PageTransitionEvent('pageshow', { persisted: true })))
  await expect(page.getByText('version_2')).toBeVisible()
  await expect(page.getByText('version_1')).toHaveCount(0)
})
