import { verifyWebhook } from '@waffo/pancake-ts'

const tiers = [10, 20, 50, 100]

export class Rejected extends Error {}

// 仅在尚未调用 SDK 创建收银会话时使用。调用后即使报错，也可能已创建交易。
export class NotDispatched extends Rejected {
  name = 'NotDispatched'
}

function requireMatch(ok) {
  if (!ok) throw new Rejected('WAFFO_MISMATCH')
}

async function query(client, query, variables) {
  const result = await client.graphql.query({ query, variables })
  if (result.errors?.length || !result.data) throw new Error('WAFFO_QUERY_FAILED')
  return result.data
}

function displayAmount(value) {
  return typeof value === 'string' && /^\d{1,9}(\.\d{1,2})?$/.test(value)
}

function cents(value) {
  requireMatch(displayAmount(value))
  const [whole, fraction = ''] = value.split('.')
  return Number(whole) * 100 + Number(fraction.padEnd(2, '0'))
}

function usd(money) {
  // GraphQL Money.amount 使用美分，商品报价和通知中的金额使用美元。
  requireMatch(money?.currency === 'USD' && typeof money.amount === 'string' && /^\d{1,11}$/.test(money.amount))
  return Number(money.amount)
}

export async function catalog(client, config) {
  const { store, mode, products } = config
  requireMatch(store && (mode === 'test' || mode === 'prod'))
  const { store: merchantStore, onetimeProducts } = await query(client, `query($store: String!) {
    store(id: $store) { id storeWebhooks { testMode channel events } }
    onetimeProducts(storeId: $store) {
      id status hasProdVersion prices {currency priceInfo {amount}}
    }
  }`, { store })
  // 商户 API 按密钥所在环境返回通知配置。查价与提交收银前都核对，避免跨环境付款后无法发码。
  const hooks = merchantStore?.storeWebhooks
  if (merchantStore?.id !== store || !Array.isArray(hooks) ||
    !hooks.every(hook => hook.testMode === (mode === 'test')) ||
    !hooks.some(hook => hook.channel === 'http' && hook.events.includes('order.completed'))) {
    return { store, mode, products: {} }
  }
  const available = {}
  for (const tier of tiers) {
    if (!products[tier]) continue
    const product = onetimeProducts.find(item => item.id === products[tier])
    if (product?.status !== 'active' || (mode === 'prod' && !product.hasProdVersion)) continue
    const price = product.prices?.find(item => item.currency === 'USD')?.priceInfo?.amount
    if (displayAmount(price) && cents(price) === tier * 100) {
      available[tier] = product.id
    }
  }
  return { store, mode, products: available }
}

export async function checkout(client, config, input) {
  const { tier, product, buyer, trade, success, expires } = input
  const started = Date.now()
  const { store, mode, products } = await catalog(client, config).catch(cause => {
    throw new NotDispatched('CATALOG_UNAVAILABLE', { cause })
  })
  const remaining = expires - Math.ceil((Date.now() - started) / 1000)
  if (input.store !== store || input.mode !== mode || !product || products[tier] !== product ||
    !buyer || !trade || !Number.isSafeInteger(expires) || remaining < 60) {
    throw new NotDispatched('OFFER_UNAVAILABLE')
  }
  const result = await client.checkout.authenticated.create({
    productId: product, currency: 'USD', buyerIdentity: buyer, orderMerchantExternalId: trade,
    // 新收银台最长 7 天。账户服务会采用返回的较早到期时间，不延长短订单。
    successUrl: success, expiresInSeconds: Math.min(remaining, 604800), allowPromotionCodes: false,
  }, { idempotencyKey: trade })
  const url = hostedURL(result.checkoutUrl, mode)
  requireMatch(result.sessionId && url.hash.startsWith('#token=') && result.expiresAt && result.tokenExpiresAt)
  return { id: result.sessionId, url: result.checkoutUrl, expiresAt: result.expiresAt, tokenExpiresAt: result.tokenExpiresAt }
}

function hostedURL(value, mode) {
  requireMatch(mode === 'test' || mode === 'prod')
  const url = new URL(value)
  const other = mode === 'test' ? 'checkout.waffo.ai' : 'checkout-sandbox.waffo.ai'
  const hosted = ['waffo.ai', 'waffo.com'].some(domain =>
    url.hostname === domain || url.hostname.endsWith('.' + domain))
  requireMatch(url.protocol === 'https:' && !url.username && !url.password && !url.port &&
    hosted && url.hostname !== other)
  return url
}

export async function renew(client, config, input) {
  requireMatch(input.store === config.store && input.mode === config.mode && input.buyer)
  const url = hostedURL(input.url, config.mode)
  const session = await client.auth.issueSessionToken({ storeId: config.store, buyerIdentity: input.buyer })
  requireMatch(session.token && session.expiresAt)
  url.hash = 'token=' + session.token
  return { url: url.href, tokenExpiresAt: session.expiresAt }
}

const orderFields = `
  id storeId status testMode currency orderMerchantExternalId merchantProvidedBuyerIdentity
  onetimeProduct {id}
  total {amount currency} subtotal {amount currency} taxAmount {amount currency} discountAmount {amount currency}
  payments {
    id status testMode createdAt amount {amount currency} refundedAmount {amount currency}
    isFullyRefunded refunds {id status createdAt}
  }`

export async function transaction(client, config, orderID, paymentID) {
  const { onetimeOrder: order } = await query(client, `query($id: String!) {
    onetimeOrder(id: $id) { ${orderFields} }
  }`, { id: orderID })
  requireMatch(order?.id === orderID)
  return checkedPayment(config, order, order.payments.find(item => item.id === paymentID))
}

export async function lookup(client, config, { store, mode, trade }) {
  requireMatch(store === config.store && mode === config.mode && trade)
  const { onetimeOrders: orders } = await query(client, `query($store: String!, $trade: String!) {
    onetimeOrders(storeId: $store, filter: {orderMerchantExternalId: {eq: $trade}}) { ${orderFields} }
  }`, { store, trade })
  // 外部单号由商户提供，渠道不保证唯一。没有唯一成功交易时不能补发。
  requireMatch(Array.isArray(orders) && orders.length <= 1)
  if (!orders.length) return { status: 'pending' }
  const [order] = orders
  requireMatch(order.orderMerchantExternalId === trade)
  if (order.status !== 'completed') return { status: 'pending' }
  const payments = order.payments.filter(item => item.status === 'succeeded')
  requireMatch(payments.length === 1 && Array.isArray(payments[0].refunds))
  return checkedPayment(config, order, payments[0])
}

function checkedPayment(config, order, payment) {
  requireMatch(order.id && order.storeId === config.store &&
    order.testMode === (config.mode === 'test') && order.currency === 'USD' &&
    order.orderMerchantExternalId && order.merchantProvidedBuyerIdentity && order.onetimeProduct?.id)
  requireMatch(payment?.id && payment.testMode === order.testMode && payment.status === 'succeeded')
  const total = usd(order.total)
  const paid = usd(payment.amount)
  const refunded = usd(payment.refundedAmount)
  const subtotal = usd(order.subtotal)
  requireMatch(total === paid && total === subtotal + usd(order.taxAmount) &&
    usd(order.discountAmount) === 0 && payment.isFullyRefunded === (refunded === paid))
  return {
    store: config.store, mode: config.mode, trade: order.orderMerchantExternalId,
    buyer: order.merchantProvidedBuyerIdentity, product: order.onetimeProduct.id,
    order: order.id, payment: payment.id, status: order.status, paid, subtotal, refunded,
    paidAt: payment.createdAt, refunds: payment.refunds,
  }
}

export function authenticate(config, raw, signature) {
  let event
  try {
    event = verifyWebhook(raw, signature, { environment: config.mode })
  } catch {
    throw new Rejected('INVALID_SIGNATURE')
  }
  requireMatch(event.id && event.mode === config.mode && event.storeId === config.store)
  return event
}

export async function confirm(client, config, event, { holdRefund = false } = {}) {
  const { eventType, data } = event
  if (!['order.completed', 'refund.succeeded', 'refund.failed'].includes(eventType)) return { ignored: true }
  requireMatch(data?.orderId && data.paymentId && data.currency === 'USD' && data.orderMerchantExternalId)
  if (holdRefund && eventType === 'refund.succeeded') {
    // 先把签名通知交给账户服务冻结原单。稍后用 /transaction 核对商品、实付和退款 ID。
    requireMatch(event.eventId && data.merchantProvidedBuyerIdentity && data.refundStatus === 'succeeded')
    const charged = data.originalChargedAmount === undefined ? undefined : cents(data.originalChargedAmount)
    const refunded = data.refundedAmount === undefined ? undefined : cents(data.refundedAmount)
    requireMatch(charged !== 0 && refunded !== 0 &&
      (charged === undefined || refunded === undefined || charged === refunded))
    return {
      event: eventType, refundID: event.eventId, store: config.store, mode: config.mode,
      trade: data.orderMerchantExternalId, buyer: data.merchantProvidedBuyerIdentity,
      order: data.orderId, payment: data.paymentId, noticeCents: refunded ?? charged,
    }
  }
  const tx = await transaction(client, config, data.orderId, data.paymentId)
  requireMatch(tx.trade === data.orderMerchantExternalId && tx.buyer === data.merchantProvidedBuyerIdentity)
  if (eventType === 'order.completed') {
    // 全退后的旧付款通知交由账户服务核对原退款，不能丢弃退款金额或按新付款发码。
    requireMatch(data.paymentStatus === 'succeeded' && tx.status === 'completed' &&
      (data.chargedAmount === undefined || tx.paid === cents(data.chargedAmount)) &&
      (tx.refunded === 0 || tx.refunded === tx.paid))
  } else {
    const status = eventType === 'refund.succeeded' ? 'succeeded' : 'failed'
    requireMatch(data.refundStatus === status && tx.refunds.some(r => r.id === event.eventId && r.status === status))
    // 渠道未上报金额时只采信已核对的原交易，不以商品标价补齐实付金额。
    const expected = status === 'succeeded' ? tx.paid : 0
    requireMatch(tx.refunded === expected &&
      (data.originalChargedAmount === undefined || cents(data.originalChargedAmount) === tx.paid) &&
      (data.refundedAmount === undefined || cents(data.refundedAmount) === expected))
  }
  return { ...tx, event: eventType, refundCreatedAt: data.refundCreatedAt }
}
