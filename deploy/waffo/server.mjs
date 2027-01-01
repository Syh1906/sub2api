import { createServer } from 'node:http'
import { lstat, unlink } from 'node:fs/promises'
import { WaffoPancake } from '@waffo/pancake-ts'
import { authenticate, catalog, checkout, confirm, lookup, NotDispatched, Rejected, renew, transaction } from './merchant.mjs'

const env = process.env
const client = new WaffoPancake({
  merchantId: env.WAFFO_MERCHANT_ID,
  privateKey: env.WAFFO_PRIVATE_KEY,
  fetch: (url, init) => fetch(url, { ...init, redirect: 'error', signal: AbortSignal.timeout(15000) }),
})
const config = {
  store: env.WAFFO_STORE_ID,
  mode: env.WAFFO_MODE,
  products: Object.fromEntries([10, 20, 50, 100].map(tier => [tier, env['WAFFO_PRODUCT_' + tier]])),
}
if (!config.store || !['test', 'prod'].includes(config.mode)) throw new Error('WAFFO_CONFIG_INVALID')

async function handle(req) {
  if (req.method !== 'POST') throw new Rejected('INVALID_METHOD')
  if (req.url === '/health') return { ok: true }
  if (req.url === '/catalog') return catalog(client, config)
  const chunks = []
  let length = 0
  for await (const chunk of req) {
    length += chunk.length
    if (length > 1048576) throw new Rejected('PAYLOAD_TOO_LARGE')
    chunks.push(chunk)
  }
  const raw = Buffer.concat(chunks).toString('utf8')
  if (req.url === '/verify') {
    const event = authenticate(config, raw, req.headers['x-waffo-signature'])
    return confirm(client, config, event, { holdRefund: req.headers['x-waffo-refund-notice'] === '1' })
  }
  const input = JSON.parse(raw)
  if (req.url === '/checkout') return checkout(client, config, input)
  if (req.url === '/renew') return renew(client, config, input)
  if (req.url === '/lookup') return lookup(client, config, input)
  if (req.url === '/transaction') return transaction(client, config, input.order, input.payment)
  throw new Rejected('UNKNOWN_METHOD')
}

// 仅通过账户服务的专用套接字提供接口，收银链接和通知正文不进入日志。
process.umask(0o007)
const socket = '/run/waffo/merchant.sock'
const previous = await lstat(socket).catch(err => {
  if (err.code !== 'ENOENT') throw err
})
if (previous?.isSocket() && previous.uid === process.getuid()) await unlink(socket)
createServer(async (req, res) => {
  try {
    const result = await handle(req)
    res.writeHead(200, { 'Content-Type': 'application/json', 'Cache-Control': 'no-store' })
    res.end(JSON.stringify(result))
  } catch (err) {
    const status = err instanceof NotDispatched ? 422 : err instanceof Rejected ? (err.message === 'INVALID_SIGNATURE' ? 403 : 409) : 502
    console.error('Waffo', status, err instanceof Rejected ? err.message : err.status ?? 'request failed')
    res.writeHead(status).end()
  }
}).listen(socket)
