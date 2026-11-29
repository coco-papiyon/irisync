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
