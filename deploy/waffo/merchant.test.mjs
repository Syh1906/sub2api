import test from 'node:test'
import assert from 'node:assert/strict'
import { authenticate, catalog, checkout, confirm, lookup, renew, Rejected } from './merchant.mjs'

const config = { store: 'shop', mode: 'test', products: { 10: 'one' } }
const httpHook = { channel: 'http', events: ['order.completed'], testMode: true }
function catalogData(onetimeProducts, storeWebhooks = [httpHook]) {
  return { data: { store: { id: config.store, storeWebhooks }, onetimeProducts } }
}
const money = amount => ({ currency: 'USD', amount: String(amount) })
function fixture() {
  const payment = { id: 'pay', status: 'succeeded', testMode: true, amount: money(1000),
    refundedAmount: money(0), isFullyRefunded: false, createdAt: '2026-12-21T13:51:06.410Z', refunds: [] }
  const order = { id: 'ord', storeId: 'shop', testMode: true, currency: 'USD', status: 'completed',
    orderMerchantExternalId: 'trade', merchantProvidedBuyerIdentity: '42', onetimeProduct: { id: 'one' },
    total: money(1000), subtotal: money(1000), taxAmount: money(0), discountAmount: money(0),
    payments: [payment] }
  const client = { graphql: { query: async () => ({ data: { onetimeOrder: order } }) } }
  const data = { orderId: 'ord', paymentId: 'pay', currency: 'USD', paymentStatus: 'succeeded',
    orderMerchantExternalId: 'trade', merchantProvidedBuyerIdentity: '42', chargedAmount: '10.00' }
  const event = { eventType: 'order.completed', data }
  return { client, payment, order, event, data }
}

test('按原店铺和外部单号精确查询，只接受唯一订单的一笔成功付款', async () => {
  const { client, order, payment } = fixture()
  const input = { trade: 'trade', store: 'shop', mode: 'test' }
  let orders = [order]
  client.graphql.query = async ({ query, variables }) => {
    assert.match(query, /orderMerchantExternalId:\s*\{\s*eq:\s*\$trade/)
    assert.deepEqual(variables, { store: 'shop', trade: 'trade' })
    return { data: { onetimeOrders: orders } }
  }
  const read = () => lookup(client, config, input)
  assert.equal((await read()).payment, payment.id)
  await assert.rejects(lookup(client, config, { ...input, store: 'other' }), Rejected)
  orders = []
  assert.equal((await read()).status, 'pending')
  orders = [order, order]
  await assert.rejects(read(), Rejected)
  orders = [{ ...order, orderMerchantExternalId: 'other' }]
  await assert.rejects(read(), Rejected)
  orders = [{ ...order, status: 'pending' }]
  assert.equal((await read()).status, 'pending')
  orders = [order]
  order.payments.push({ ...payment, id: 'duplicate' })
  await assert.rejects(read(), Rejected)
  order.payments.pop()
  payment.amount = money(999)
  await assert.rejects(read(), Rejected)
  payment.amount = money(1000)
  payment.status = 'failed'
  await assert.rejects(read(), Rejected)
  client.graphql.query = async () => ({ errors: [{ message: 'unavailable' }] })
  await assert.rejects(read(), /WAFFO_QUERY_FAILED/)
})

test('原单美分与收款通知美元只换算一次，保留原付款时间', async () => {
  const { client, payment, order, event, data } = fixture()
  const result = await confirm(client, config, event)
  assert.equal(result.paid, 1000)
  assert.equal(result.paidAt, payment.createdAt)
  order.testMode = false
  await assert.rejects(confirm(client, config, event), Rejected)
  order.testMode = true
  delete data.chargedAmount
  assert.equal((await confirm(client, config, event)).paid, 1000)
  for (const chargedAmount of ['9.99', '10.001', '1000', null, '']) {
    data.chargedAmount = chargedAmount
    await assert.rejects(confirm(client, config, event), Rejected)
  }
  data.chargedAmount = '10.00'
  payment.amount.currency = 'SGD'
  await assert.rejects(confirm(client, config, event), Rejected)
})

test('迟到的付款通知保留原交易的全退状态，部分退款不作为付款转交', async () => {
  const { client, payment, event } = fixture()
  payment.refunds.push({ id: 'ref', status: 'succeeded' })
  payment.refundedAmount = money(500)
  await assert.rejects(confirm(client, config, event), Rejected)
  payment.refundedAmount = money(1000)
  payment.isFullyRefunded = true
  const result = await confirm(client, config, event)
  assert.equal(result.event, 'order.completed')
  assert.equal(result.payment, payment.id)
  assert.equal(result.refunded, result.paid)
})

test('新账户服务先取已验签的退款凭据，商户查询不阻塞冻结', async () => {
  const { event, data } = fixture()
  event.eventType = 'refund.succeeded'
  event.eventId = 'ref'
  data.refundStatus = 'succeeded'
  // 不传商户客户端；原交易查询只能发生在账户服务保存冻结之后。
  const read = () => confirm(null, config, event, { holdRefund: true })
  assert.deepEqual(await read(), {
    event: 'refund.succeeded', refundID: 'ref', store: 'shop', mode: 'test',
    trade: 'trade', buyer: '42', order: 'ord', payment: 'pay', noticeCents: undefined,
  })
  data.originalChargedAmount = '10.50'
  assert.equal((await read()).noticeCents, 1050)
  data.refundedAmount = '10'
  await assert.rejects(read(), Rejected)
  data.refundedAmount = '10.50'
  assert.equal((await read()).noticeCents, 1050)
  delete data.originalChargedAmount
  assert.equal((await read()).noticeCents, 1050)
  for (const [key, value] of Object.entries({
    currency: 'EUR', orderId: '', merchantProvidedBuyerIdentity: '', paymentId: '',
    orderMerchantExternalId: '', refundStatus: 'failed', refundedAmount: '0',
  })) {
    const saved = data[key]
    data[key] = value
    await assert.rejects(read(), Rejected)
    data[key] = saved
  }
  event.eventId = ''
  await assert.rejects(read(), Rejected)
})

test('旧账户服务仍只接收同一交易确认的整单退款', async () => {
  const { client, payment, event, data } = fixture()
  event.eventType = 'refund.succeeded'
  event.eventId = 'ref'
  Object.assign(data, { refundStatus: 'succeeded', refundedAmount: '10.00' })
  payment.refunds.push({id:'ref',status:'succeeded'})
  payment.refundedAmount = money(500)
  await assert.rejects(confirm(client, config, event), Rejected)
  payment.refundedAmount = money(1000)
  payment.isFullyRefunded = true
  assert.equal((await confirm(client, config, event)).refunded, 1000)
  delete data.refundedAmount
  assert.equal((await confirm(client, config, event)).refunded, 1000)
  data.refundedAmount = '9.99'
  await assert.rejects(confirm(client, config, event), Rejected)
  data.refundedAmount = '10.00'
  event.eventId = 'other'
  await assert.rejects(confirm(client, config, event), Rejected)
})

test('失败退款只能在原付款一致且没有退款金额时解冻', async () => {
  const { client, payment, event, data } = fixture()
  event.eventType = 'refund.failed'
  event.eventId = 'failed'
  data.refundStatus = 'failed'
  payment.refunds.push({ id: 'failed', status: 'failed' })
  assert.equal((await confirm(client, config, event)).refunded, 0)
  data.originalChargedAmount = '10.00'
  data.refundedAmount = '0.00'
  assert.equal((await confirm(client, config, event)).refunded, 0)
  for (const value of ['0.01', '10.00', '-1', null, 'invalid']) {
    data.refundedAmount = value
    await assert.rejects(confirm(client, config, event), Rejected)
  }
  data.refundedAmount = '0'
  data.originalChargedAmount = '9.99'
  await assert.rejects(confirm(client, config, event), Rejected)
  delete data.originalChargedAmount
  payment.refundedAmount = money(500)
  await assert.rejects(confirm(client, config, event), Rejected)
})

test('拒绝缺少签名和签名无效的通知', () => {
  assert.throws(() => authenticate(config, '{}', ''), /INVALID_SIGNATURE/)
  assert.throws(() => authenticate(config, '{}', 't=' + Date.now() + ',v1=bad'), /INVALID_SIGNATURE/)
})

test('环境不符或没有付款通知时不报价，也不发起收银', async () => {
  const item = { id:'one', status:'active', hasProdVersion:true, prices:[{currency:'USD',priceInfo:{amount:'10.00'}}] }
  const prodHook = { ...httpHook, testMode: false }
  let sent = 0
  for (const hooks of [[], [prodHook], [httpHook, prodHook], [{ ...httpHook, channel:'discord' }], [{ ...httpHook, events:['refund.failed'] }]]) {
    const client = { graphql:{query:async()=>catalogData([item], hooks)},
      checkout:{authenticated:{create:async()=>{sent++}}} }
    assert.deepEqual((await catalog(client, config)).products, {})
    await assert.rejects(checkout(client, config, { store:'shop', mode:'test', buyer:'42', trade:'trade', tier:10, product:'one', expires:900 }), {name:'NotDispatched'})
  }
  assert.equal(sent, 0)
  const prod = { ...config, mode:'prod' }
  const client = { graphql:{query:async()=>catalogData([item])} }
  assert.deepEqual((await catalog(client, prod)).products, {})
  client.graphql.query = async()=>catalogData([item], [prodHook])
  assert.deepEqual(await catalog(client, prod), prod)
})

test('未发布或面额不一致的商品不能在生产环境出售', async () => {
  const item = { id:'one', status:'active', hasProdVersion:false, prices:[{currency:'USD', priceInfo:{amount:'10.00'}}] }
  const client = { graphql:{query:async()=>catalogData([item])} }
  assert.deepEqual(await catalog(client,config),config)
  client.graphql.query = async()=>catalogData([item], [{ ...httpHook, testMode: false }])
  assert.deepEqual((await catalog(client,{...config,mode:'prod'})).products, {})
  client.graphql.query = async()=>catalogData([item])
  item.prices[0].priceInfo.amount='20.00'
  assert.deepEqual((await catalog(client,config)).products, {})
})

test('结账绑定买家、商户单号和幂等键，拒绝店铺外商品', async () => {
  let sentExpiry
  const params = { store:'shop', mode:'test', buyer:'42', trade:'trade', tier:10, product:'one', expires:900,
    success:'https://example.invalid/payment/result?local_order_id=4' }
  const item = { id:'one',status:'active',hasProdVersion:true,prices:[{currency:'USD',priceInfo:{amount:'10.00'}}] }
  const other = { id:'two',status:'active',hasProdVersion:true,prices:[{currency:'USD',priceInfo:{amount:'20.00'}}] }
  const client = { graphql:{query:async()=>catalogData([item,other])},checkout:{ authenticated:{ create:async (request,options) => {
    assert.equal(request.orderMerchantExternalId,'trade')
    assert.equal(request.buyerIdentity,'42')
    assert.equal(options.idempotencyKey,'trade')
    assert.equal(request.allowPromotionCodes,false)
    sentExpiry = request.expiresInSeconds
    return {sessionId:'session',checkoutUrl:'https://pancake.waffo.ai/pay#token=fixture',expiresAt:'2030-01-01T00:30:00Z',tokenExpiresAt:'2030-01-01T00:05:00Z'}
  }}} }
  const result = await checkout(client,config,params)
  assert.equal(result.id, 'session')
  assert.equal(result.tokenExpiresAt,'2030-01-01T00:05:00Z')
  assert.equal(result.expiresAt,'2030-01-01T00:30:00Z')
  assert.ok(sentExpiry >= 60 && sentExpiry <= params.expires)
  await checkout(client, config, { ...params, expires: 8 * 86400 })
  assert.equal(sentExpiry, 604800)
  await assert.rejects(checkout(client, config, { ...params, expires: 59 }), { name: 'NotDispatched' })
  await assert.rejects(checkout(client,config,{...params,product:'other'}),Rejected)
})

test('下单前重查商品，改价只停用对应档位，查价故障时不创建交易', async () => {
  const params = { store:'shop', mode:'test', buyer:'42', trade:'trade', tier:10, product:'one', expires:900 }
  const item = (id,amount) => ({id,status:'active',prices:[{currency:'USD',priceInfo:{amount}}]})
  const active = { ...config, products:{10:'one',20:'two'} }
  const products = [item('one','10.00'),item('two','20.00')]
  let sent = 0
  const client = { graphql:{query:async()=>catalogData(products)},
    checkout:{authenticated:{create:async()=>{sent++}}} }
  assert.deepEqual(await catalog(client,active),active)
  products[0] = item('one','11.00')
  assert.deepEqual((await catalog(client,active)).products,{20:'two'})
  await assert.rejects(checkout(client,active,params),{name:'NotDispatched'})
  client.graphql.query = async()=>{throw new Error('offline')}
  await assert.rejects(checkout(client,active,params),{name:'NotDispatched'})
  assert.equal(sent,0)
})

for (const [mode, host, other] of [
  ['test', 'checkout-sandbox.waffo.ai', 'checkout.waffo.ai'],
  ['prod', 'checkout.waffo.ai', 'checkout-sandbox.waffo.ai'],
]) {
  test(mode + ' 创建和续签按 Waffo 官方域名边界校验，拒绝跨环境链接', async () => {
    const active = { ...config, mode }
    const params = { store:'shop', mode, buyer:'42', trade:'trade', tier:10, product:'one', expires:900 }
    const item = { id:'one', status:'active', hasProdVersion:true, prices:[{currency:'USD', priceInfo:{amount:'10.00'}}] }
    let checkoutUrl, issued = 0
    const client = {
      graphql:{query:async()=>catalogData([item], [{ ...httpHook, testMode:mode === 'test' }])},
      checkout:{authenticated:{create:async()=>({sessionId:'session', checkoutUrl, expiresAt:'later', tokenExpiresAt:'soon'})}},
      auth:{issueSessionToken:async()=>{issued++; return {token:'next', expiresAt:'later'}}},
    }
    const origins = ['https://' + host, 'https://pancake.waffo.ai', 'https://waffo.ai',
      'https://waffo.com', 'https://region.pay.waffo.com']
    for (const origin of origins) {
      const url = origin + '/pay?session=first'
      checkoutUrl = url + '#token=fixture'
      assert.equal((await checkout(client, active, params)).url, checkoutUrl)
      assert.equal((await renew(client, active, {...params, url})).url, url + '#token=next')
    }
    for (const origin of ['https://' + other, 'http://' + host, 'https://' + host + ':8443',
      'https://' + host + '.invalid', 'https://notwaffo.ai', 'https://waffo.com.invalid',
      'https://user@' + host, 'blob:https://' + host]) {
      checkoutUrl = origin + '/pay#token=fixture'
      await assert.rejects(checkout(client, active, params), Rejected)
      await assert.rejects(renew(client, active, {...params, url:checkoutUrl}), Rejected)
    }
    assert.equal(issued, origins.length)
  })
}

test('只续签原买家的收银链接，不创建第二笔交易', async () => {
  const input = {store:'shop',mode:'test',buyer:'42',url:'https://pancake.waffo.ai/pay?session=first'}
  const client = {auth:{issueSessionToken:async params=>{
    assert.deepEqual(params,{storeId:'shop',buyerIdentity:'42'})
    return {token:'fixture',expiresAt:'2030-01-01T00:05:00Z'}
  }}}
  const result = await renew(client,{...config,products:{}},input)
  assert.equal(result.url,input.url+'#token=fixture')
  assert.equal(result.tokenExpiresAt,'2030-01-01T00:05:00Z')
  await assert.rejects(renew(client,config,{...input,mode:'prod'}),Rejected)
  await assert.rejects(renew(client,config,{...input,url:'https://example.invalid/pay'}),Rejected)
})
