# Fork 维护台账

本台账记录本 fork 相对原始上游的功能、修复和维护差异，供后续开发与同步上游时核对。项目独立维护，公开内容只包含本仓库自身的行为、代码归属与验证证据。

## 维护来源与基线

| 对象 | 地址或版本 |
| --- | --- |
| 维护仓库 | [Syh1906/sub2api](https://github.com/Syh1906/sub2api) |
| 原始上游 | [Wei-Shaw/sub2api](https://github.com/Wei-Shaw/sub2api) |
| 当前同步分支 | `main` |
| 本次上游基线 | [`15871f904056f548dd874a1d069ffc6cdf777b78`](https://github.com/Wei-Shaw/sub2api/commit/15871f904056f548dd874a1d069ffc6cdf777b78) |

## 上游同步记录

2026-11-18：从原始上游 `main` 快进同步。维护仓库原提交为 `cc6a8e517448d9b1e971be27ab799d1454400761`，无独有提交；同步后与上述上游基线一致，保留原有历史，没有强制推送。

本次只完成源码与Git历史同步，未构建、发布或部署，也未执行数据库迁移。同步内容含上游新增迁移源码，运行环境升级前仍需按实际版本验证迁移、接口和数据保留，不能把同步成功等同于业务验收。

## 只查余额和额度（未发布）

只需余额时，客户端可用当前 API Key 请求 `GET /v1/usage?view=balance`。接口沿用原有鉴权和 `days` 校验。省略 `view` 或使用其他值时仍返回完整视图。旧版服务可能忽略参数并返回完整结果，客户端可直接读取其中的余额字段。

[网关](../backend/internal/handler/gateway_handler.go)在余额视图中跳过用量汇总、每日趋势和模型统计，响应省略 `usage`、`daily_usage` 和 `model_stats`。需要累计消费时请使用完整视图。钱包的 `balance` 和 `remaining` 来自[用户服务](../backend/internal/service/user_service.go)对[当前余额](../backend/internal/repository/user_repo.go)的实时查询，读取失败返回 HTTP 500。Key 额度、速率窗口、订阅限额和到期时间按原规则返回。仅设置速率限制的 Key 没有总额度，缺少订阅信息时也不会推算余量。

轻量视图用 `balance_available` 区分有无余量信息。若为 `false`，客户端应显示未提供余额，清除先前的金额，仍可展示速率窗口和到期时间。余量为零时该字段仍为 `true`。未设限额的订阅也返回 `true`，此时 `remaining=-1` 表示不限额。旧服务和完整视图可能没有该字段，请按原有余额字段判断。

基础实现见 `bdc5a700b`，无需数据库迁移。[接口测试](../backend/internal/handler/gateway_handler_usage_test.go)已验证两种视图的统计调用、缺少鉴权信息、钱包读取失败、额度和缺少订阅等情况。[余额查询测试](../backend/internal/repository/user_repo_balance_test.go)已在 SQLite 验证零余额、余额变更和已删除用户。上述测试使用合成数据，未测生产负载。

## 积分订单主动核实付款（未发布）

登录客户可将本人订单的 `out_trade_no` 提交到 `POST /api/v1/payment/orders/verify`。[核单服务](../backend/internal/service/text_payment_verify.go)按待付款或已过期的原单查询商户。过期后只核实原交易，不恢复收银台或创建新交易。未向商户发起结账、付款未确认或交易信息不符时不发码。公开查询接口不触发核实。

- Creem 使用已保存的收银台编号核对原请求、商品和付款订单。主动核实和签名付款通知在首次发码前都会查询最新交易。
- Waffo 需配套更新[账户服务](../backend/internal/service/waffo.go)和 [SDK 服务](../deploy/waffo/server.mjs)（`@waffo/pancake-ts` 0.30.0）。按店铺和外部单号查询，只接受唯一订单的一笔成功付款，并校验环境、买家、商品、美元实付与退款状态。
- [Waffo 收银链接](../deploy/waffo/merchant.mjs)沿用渠道返回的地址。按[官方迁移指南](https://docs.waffo.ai/checkout/domain-migration)，创建和续签只接受 `waffo.ai`、`waffo.com` 及其子域的 HTTPS 地址。测试环境拒绝正式入口 `checkout.waffo.ai`，正式环境拒绝测试入口 `checkout-sandbox.waffo.ai`。旧会话仍在原域名续签。创建会话时，原单剩余不足 60 秒不发起请求，超过 7 天按 7 天申请。
- [退款申请和通知处理](../backend/internal/service/text_purchase_refund.go)仍与兑换、余额更新互斥，同时允许发码事务检查买家外键，避免两个事务相互等待。
- 核实成功与签名通知共用[发码事务](../backend/internal/service/text_purchase.go)。重复核实和通知重投不会多发码。购买者从 `GET /api/v1/payment/orders/:id` 读取可用的兑换码，主动兑换成功后才增加余额。

**退款与付款通知乱序。** 两家渠道的全退成功通知通过验签并匹配原单后，[先暂停发码或冻结已发未兑的码](../backend/internal/service/text_purchase_refund.go)。商户仍显示已付款或查询中断时保留冻结，等待通知重投或管理员核账。Waffo 还要核对该笔退款的 ID 和成功状态。确认全退后，原单记为已退款，未兑换的码失效。已兑换且没有站内退款申请的订单转人工核对，不自动扣减余额。

**漏收退款通知。** 在首次发码前，若主动核实或付款通知查到同一笔交易已全额退款，直接结清原单，不发码。例如商品定价 10 美元、含税实付 10.50 美元，退 10 美元不算全退。部分退款、金额冲突或查询失败均不能据此发码或结清。

无需数据库迁移。先更新 Waffo 适配器，再更新账户服务。旧账户服务仍按原方式请求完整交易；两端都更新后才支持查单前冻结。[PostgreSQL 集成测试](../backend/internal/payment/integration/text_purchase_postgres_test.go)和 [SDK 测试](../deploy/waffo/merchant.test.mjs)使用模拟商户，覆盖未付款、交易不符、重复核实及兑换、退款先到、查单滞后或中断、漏收退款通知、付款通知与查询并发，以及未兑换原码失效。

[Waffo 回归测试](../backend/internal/payment/integration/text_waffo_test.go)还覆盖含税全退先到、部分退款、旧付款通知重投、未兑换码失效和买家行锁兼容性。

在两家商户的测试环境中，已验证新建收银链接、签名通知、漏通知后按原单核实，以及全额退款通知先到时不发码。Waffo 测试单在旧付款通知重投、购买者主动核实后仍显示已退款，没有发码或入账。截止前已付款且未退款的 Waffo 订单在本站过期后仍可核实发码。该次 Waffo 全退验收使用 SDK 0.28.0，商户查询已显示全退。新版查单前冻结、查单滞后、缺少退款通知时核实已全退，以及链接续签和正式域名校验仅做了自动化测试，未使用正式交易。

## 版本检测与容器回退指引对齐（v0.2.22-fork.24）

[实现提交 `2d8934793`](https://github.com/Syh1906/sub2api/commit/2d893479350bad07f99a707e0516e9ba0c26fd30) 已随 [v0.2.22-fork.24](https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.24) 发布。将后台版本检测、回退候选查询与前端容器指引对齐到本 fork（`Syh1906/sub2api` 与 `ghcr.io/syh1906/sub2api`），区分「发现版本」与「当前平台存在可原地替换的二进制归档」。影响管理员接口 `GET /api/v1/admin/system/check-updates`、`GET /api/v1/admin/system/rollback-versions`、`POST /api/v1/admin/system/update` 与 `POST /api/v1/admin/system/rollback`，均维持原有管理员权限。从 `v0.2.22-fork.23` 升级无需数据库迁移；Redis 更新缓存体新增 `repo` 校验字段使旧源缓存逻辑失效，接口响应新增 `in_place_supported` 字段。

- **后端版本源、SemVer 比较与能力门控**：[更新服务](../backend/internal/service/update_service.go) 将版本检测与回退候选仓库改为 `Syh1906/sub2api`，缓存读写共用 `updateCacheEntry` 并在读取及降级路径统一校验 `repo`。版本比较复用 `golang.org/x/mod/semver`，要求完整三段核心版本并在基线之上剥离单一 `-fork.<正整数>` 后缀（如 `0.2.22 < 0.2.22-fork.1 < 0.2.22-fork.10 < 0.2.23`），对原始 `TagName` 校验使 `vv...`、两段版本及其他非法非 SemVer 标签在实时检测、缓存回读与回退列表中均被拒绝。检测时按 fork 修订号比较 `/releases/latest`；回退候选从最近 30 条 Release 的单页窗口中排除草稿、预发布及无效版本，再按版本降序取最多 3 个旧版（不做跨页翻页）。`findCompatibleReleaseAsset` 正向匹配当前平台的 `.tar.gz` 归档（忽略 `.zip`、`.tar.gz.sig`、`.tgz`、`.deb` 等不受支持附件）并输出 `in_place_supported`；`PerformUpdate` 直接查询最新版本以传播拉取失败，无兼容归档时 `PerformUpdate` 与 `RollbackToVersion` 返回结构化错误 `ErrInPlaceUpdateUnsupported`。
- **前端容器指引与状态收口**：本 fork 精简发版（[`.goreleaser.simple.yaml`](../.goreleaser.simple.yaml)）仅发布 Linux amd64 GHCR 镜像、不上传二进制包，且 `deploy/install.sh` 仍指向原始上游。[版本徽章组件](../frontend/src/components/common/VersionBadge.vue)、[系统接口类型](../frontend/src/api/admin/system.ts)、[应用状态](../frontend/src/stores/app.ts)与中英文文案（[`zh/misc.ts`](../frontend/src/i18n/locales/zh/misc.ts)、[`en/misc.ts`](../frontend/src/i18n/locales/en/misc.ts)）移除已失效的 `install.sh` 脚本页签与 `version.deployScript` 翻译键。当 `in_place_supported` 为假时隐藏必败的在线原地更新/回退按钮与二进制替换警示，在「有新版本」和「选择回退版本」两处通过共享步骤列表提供可分步复制的 `ghcr.io/syh1906/sub2api:<version>` 镜像地址与定向服务命令 `docker compose pull sub2api && docker compose up -d --no-deps sub2api`（避免顺带重建数据库或缓存服务）。版本回退入口独立于「已是最新版本」分支常驻可达，下拉内容区设置视口最大高度并支持纵向滚动；存在版本检查 `warning` 时不锁死缓存也不展示「已是最新版本」绿勾；补齐更新与回退双向互斥、发起新操作时清理旧错误、异步列表代次守卫与独立可控定时器的分目标复制状态。
- **验证范围与同步核对**：后端本地定向构建、单元测试与 `go vet`，以及前端 ESLint、`vue-tsc --noEmit` 与 39 项 `vitest` 用例（[更新服务测试](../backend/internal/service/update_service_test.go)、[版本徽章测试](../frontend/src/components/common/__tests__/VersionBadge.spec.ts)、[应用状态测试](../frontend/src/stores/__tests__/app.spec.ts)与 `admin.system.rollback.spec.ts`）均通过，覆盖仓库来源、SemVer 双向排序与三层 `-fork.` 防翻转、非法标签与缓存回读拒绝、30 条单页窗口截断、跨源缓存拒绝、拉取失败传播、`.tar.gz`/`.sig`/大小写归档识别及 `ErrInPlaceUpdateUnsupported`。推送后[分支 CI](https://github.com/Syh1906/sub2api/actions/runs/52901890572)（含 `golangci-lint`、单元测试、集成测试、前端与脚本检查）和[安全扫描](https://github.com/Syh1906/sub2api/actions/runs/52901890486)均通过。[精简发布](https://github.com/Syh1906/sub2api/actions/runs/52903576254)生成的 Linux amd64 镜像已按不可变摘要 `ghcr.io/syh1906/sub2api@sha256:57ae65105892e515a618d19502064738189200c3456800531448f8c9575816a7` 在隔离容器环境中实际拉取验证：容器入口正常降权为非 root 用户 `sub2api`，`--version` 自报 `0.2.22-fork.24` 与对应源码提交，无网络隔离向导模式启动后 `/setup/status` 与内置前端根路径均正常响应。尚未连接数据库与 Redis 实测真实 GitHub API 拉取、生产实例镜像替换、浏览器窄视口渲染或完整发版的二进制原地替换。同步上游时保留上述仓库来源、缓存 `repo` 校验、`-fork.N` 版本比较、`in_place_supported` 能力门控、GHCR 两步指引行为及对应回归测试，并复核回退单页窗口设置。

## 网关请求字段一致性（v0.2.22-fork.23）

[修复提交 `a944a3d10`](https://github.com/Syh1906/sub2api/commit/a944a3d10010a9e40995b9010ae33242efc499f1) 已随 [v0.2.22-fork.23](https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.23) 发布。仅回移[上游 v0.2.24 的请求字段修复](https://github.com/Wei-Shaw/sub2api/commit/5c2982a81b46e2142d0143d2f83c1ce9c4da1d24)，不改变整体上游同步基线。从 `v0.2.22-fork.22` 升级无需数据库迁移。

- [网关入口](../backend/internal/server/routes/gateway.go)在分组白名单检查之后、路由改写之前[拒绝重复字段](../backend/internal/server/middleware/request_field_conflict.go)。字段冲突返回 HTTP 400，白名单原有拒绝结果不变。文本入口在首次读取和解压时都执行大小限制，超限返回 413。
- [JSON 同一对象中的字段名](../backend/internal/pkg/requestmodel/conflict.go)只能出现一次，包括值为数组或对象的字段。协议字段判重不区分大小写，例如 `model` 与 `Model` 视为重复。工具参数、System One 状态和问题编号等自定义键区分大小写。即使两次取值相同，路由改写也可能只改动其中一个。multipart 表单的标量字段只传一次，数组项和多图输入仍可重复。保留本分支的[内容审核默认型号](../backend/internal/pkg/requestmodel/requestmodel.go)、原生协议入口和融合 Key 的来源限制。
- Responses WebSocket [首帧](../backend/internal/handler/openai_gateway_handler.go)先检查白名单；[后续轮次](../backend/internal/service/openai_ws_forwarder_ingress.go)和[透传事件](../backend/internal/service/openai_ws_v2_passthrough_adapter.go)先检查字段冲突。冲突时以 `1008` 关闭连接，按入口拒绝记录，不计为上游账号失败。被拒绝的轮次不转发、不扣费，已成功的轮次照常结算。
- 定向回归覆盖 HTTP、表单、WebSocket、分组权限及价格，[标签 CI](https://github.com/Syh1906/sub2api/actions/runs/52126063596) 通过。[正式发布](https://github.com/Syh1906/sub2api/actions/runs/52126063637)的 Linux amd64 镜像在 PostgreSQL 16 和 Redis 隔离环境中通过非流式 Responses 验证：普通 Key 和融合 Key 向模拟上游发出的正常请求各结算一次，融合 Key 用量归属实际来源。另用[账务集成测试](../backend/internal/repository/usage_billing_repo_integration_test.go)验证重复结算和归档去重。未调用真实供应商。
- 同步上游时对照[路由回归](../backend/internal/server/routes/gateway_request_field_conflict_test.go)、[表单与协议错误回归](../backend/internal/server/middleware/request_field_conflict_test.go)及[多轮回归](../backend/internal/handler/openai_gateway_ws_model_conflict_test.go)。确认上游已经覆盖相同行为后再移除对应的回移差异，保留本分支原生入口及别名的用例。

## 分组模型定价与同一时段的官方参考价

v0.2.22-fork.18 引入分组定价接口，接口版本为 1。沿用现有分组 `model_pricing` JSON，无需数据库迁移。先升级全部计费和展示实例，旧版无法识别 `group_rule`。

- 管理员通过 `GET /api/v1/admin/groups/:id/pricing` 获取 `rule_version: 1` 和关联渠道的对外型号。查价接口 `GET /api/v1/admin/channels/model-reference-price?model=…` 保留原始目录参考 `reference`，另返回可跟随报价 `official`。
- 分组创建和更新支持单一精确型号的 `group_rule.kind`。跟随官方价使用 `official`。支持的 DeepSeek 型号使用内置峰谷单价和 2026、2027 年节假日日历，后续日期和厂商改价需更新[报价来源](../backend/internal/service/official_quote.go)。其他型号使用有厂商链接的同名目录价。缺少来源时拒绝新增，已有规则保留上次保存的单价。
- 自定义规则支持按次或按张的固定价 `fixed`、分辨率价 `resolution`、按量价 `usage` 和上下文阶梯 `context`。分辨率未单列时使用 2K 价。超过上下文上限时整单进入下一档。可选时段按指定时区匹配，命中时使用该时段的单价或分辨率价格。旧记录沿用原有计费方式。
- [分组校验与计算](../backend/internal/service/group_pricing_rule.go)与[模型广场](../backend/internal/service/model_plaza_service.go)共用当前有效价格。DeepSeek 官方参考价与默认价按同一时点取值，分组倍率只应用于客户费用。
- 渠道分时定价的[阶梯表](../backend/internal/service/billing_context_schedule.go)返回标准单价，`time_pricing` 单独列出时段和倍率。[模型广场测试](../backend/internal/service/model_plaza_service_test.go)覆盖折扣时段和结束边界，防止展示价重复计算折扣。
- 原生分组页将新规则列为只读。只改倍率时省略价格数组，编辑旧单价时保留新规则。默认渠道映射下，通用和 OpenAI 网关优先使用对外型号的精确分组规则。旧价格记录保留原有的型号选择顺序。
- 分组详情与模型广场的 `peak_factor` 是按服务时区计算的当期订阅高峰因子，普通请求乘一次，图片按次或按张结算时不叠加。固定按请求收费时，普通请求与出图请求的数量单位相同，倍率可能不同。按张收费时，纯文字响应按零张计算。
- 模型广场按组返回 `quote_valid_ms`，表示本次报价最多可复用的毫秒数。客户端按最早期限重新取价。秒级时段、订阅高峰以及时区偏移变化都可能提前结束有效期。
- [计费测试](../backend/internal/service/group_pricing_rule_test.go)覆盖目录更新、时段边界、节假日、阶梯、免费档、出图数量、型号映射及两条网关计费路径。[接口测试](../backend/internal/handler/admin/channel_handler_test.go)覆盖分组型号隔离及报价来源。未验证实际账户扣费。

### 模型广场的官方谷价（v0.2.22-fork.21）

从 [v0.2.22-fork.21](https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.21) 起，支持官方峰谷定价的 DeepSeek 型号在 `GET /api/v1/model-plaza` 的模型条目中新增 `official_off_peak_pricing`，供客户端跨时段比较费用。输入、输出和缓存读取均按每 Token 美元计价。其他型号省略该字段。

[模型广场服务](../backend/internal/service/model_plaza_service.go)从厂商报价取谷价，保留原有的 `official_pricing`、同步目录参考价和分组计费规则。[响应转换](../backend/internal/handler/model_plaza_handler.go)只返回公开价格字段。无需数据库迁移。

[服务测试](../backend/internal/service/model_plaza_service_test.go)与[接口测试](../backend/internal/handler/model_plaza_handler_test.go)均通过，覆盖高峰、低谷、同步目录与厂商报价不同、谷价字段序列化和省略条件。未验证真实扣费。

谷价字段是本 fork 对上游模型广场接口的扩展。同步上游时，核对官方谷价和当期参考价能否独立返回，确认同步目录的原有报价未被覆盖。

### 分组与模型能力目录（v0.2.22-fork.22）

[v0.2.22-fork.22](https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.22) [新增登录态只读接口](https://github.com/Syh1906/sub2api/commit/8b41a6a6f52ff9f218ceffbc66c759dd36563e51) `GET /api/v1/groups/models`，按当前用户可见分组返回有效倍率、运营属性及组内模型能力参数（建议上下文、最大输出、支持的思考档位、读图能力），独立于 `model_plaza_enabled` 开关，无需数据库迁移。

- [用户路由](../backend/internal/server/routes/user.go)与[响应处理](../backend/internal/handler/group_models_handler.go)复用可见分组权限与用户个人倍率（显式零倍率有效），依据 `Accept-Language` 本地化分组名称与说明并输出 `Vary: Accept-Language`，按有效倍率升序排列并保留空模型可见分组。
- [聚合服务](../backend/internal/service/group_models_service.go)统一执行分组模型白名单过滤，按「随客上游动态目录 → 组内活跃可调度账号元数据全量交集 → [内置价格目录元数据](../backend/internal/service/pricing_service.go)与模型族能力兜底 → 分组推理策略拒绝裁剪」汇聚能力；跨账号明确否定、冲突或部分未知时保持未知并锁定兜底回填，非对话模型与媒体/向量精确路由保持四项能力为空。复合分组逐端点解析目标平台、上游模型与二次渠道映射，策略匹配名与能力查找名分离，并支持通配符渠道映射。
- [随客目录同步](../backend/internal/service/openai_follow_client_protocol_catalog.go)扩展 `/models` 查询参数 `include=context_length,max_output_tokens,input_modalities,reasoning,supported_reasoning_levels,capabilities,modalities`，在单账号内归约可选展示能力字段（核心协议与定价字段解码失败仍向上报错以保留上次快照）。
- [聚合服务测试](../backend/internal/service/group_models_service_test.go)、[接口测试](../backend/internal/handler/group_models_handler_test.go)与[随客目录测试](../backend/internal/service/openai_follow_client_catalog_test.go)覆盖白名单、多账号顺序无关冲突、混合随客/直连上限收敛、复合多端点与二次映射、通配符映射、JSON `null` 语义及核心字段快照保护。未验证真实数据库与上游进程联调。

本接口是本 fork 对上游用户目录能力的扩展。同步上游时，核对分组白名单、复合路由解析、推理策略排序函数 `reasoningEffortRank` 及随客目录 `include` 参数未被覆写。

## Waffo Pancake 一次性积分商品

v0.2.22-fork.18 的账户服务支持 Waffo 和 Creem 两个积分购买渠道。Waffo 另需从同一版本的 `deploy/waffo/` 构建 SDK 服务。从 fork.17 升级沿用现有订单、兑换码和退款冻结记录，无需数据库迁移。

- 管理员用 `PUT /api/v1/admin/payment/config` 更新 `text_voucher_channels`。允许 `["creem"]`、`["waffo"]`、两个渠道或空数组。省略字段保留原配置，`null`、重复渠道和未知渠道会使整次更新失败。升级后首次选择前不开放新购，已有商户也需明确选择。原有支付总开关 `enabled` 仍然有效。
- Waffo 创建收银会话时需剩余至少 60 秒。将订单超时设为至少 2 分钟，并在对应店铺和环境为本站订阅 `order.completed` 的 HTTP 通知。超时设为 1 分钟、查询不到付款通知或通知环境与 `WAFFO_MODE` 不一致时，报价排除 Waffo，直接提交 Waffo 新购也不会生成订单。Creem 独立可用。
- 配置 [Waffo 服务](../deploy/waffo/compose.yaml) 或 Creem 后，`GET /api/v1/payment/text-offers` 在各档 `payment_types` 中返回已开放且可用的渠道，`payment_type` 兼容只识别一个渠道的客户端。新订单提交 `order_type=text_voucher` 和所选 `payment_type`。支持 10、20、50、100 美元。关闭单个渠道只停止该渠道的新购，原单继续按原渠道续付、接收通知和退款。
- 从仓库根目录运行 `docker build -t sub2api-waffo:local deploy/waffo`，设置 `WAFFO_IMAGE=sub2api-waffo:local`、`WAFFO_MODE`（`test` 或 `prod`）和 `WAFFO_ENV_FILE`。该文件只提供给 [SDK 服务](../deploy/waffo/server.mjs)，按行配置 `WAFFO_MERCHANT_ID`、`WAFFO_STORE_ID`、单行 `WAFFO_PRIVATE_KEY` 和 `WAFFO_PRODUCT_10` 等各档商品 ID。以覆盖文件方式加载 Compose 配置。账户服务需有固定的付款恢复密钥，双方通过专用套接字通信。账户服务独立启动。报价和创建收银会话时重新查询商品，改价或下架的档位停止新购。
- [付款核对](../backend/internal/service/waffo.go)接收 `POST /api/v1/payment/webhook/waffo`。订阅 `order.completed`、`refund.succeeded` 和 `refund.failed`。验签后[查询原交易](../deploy/waffo/merchant.mjs)，核对环境、店铺、交易、商品、币种及金额。通知未提供金额时按原交易核实，发生冲突时暂停处理。收银链接加密保存，买家登录凭证先到期时只为原买家续签原会话。确认未发出的建单请求可重试，结果未知时等待通知或到期。退款期从成功付款记录的创建时间起算。
- 站内确认退款后返回 `waffo_dashboard_required`，运营人员在 Waffo 后台办理全额退款。成功通知或主动查单确认全退后结清。金额有差异时保留冻结，等待核账。
- [SDK 测试](../deploy/waffo/merchant.test.mjs)覆盖金额单位、签名拒绝、商品状态和退款金额。[数据库用例](../backend/internal/payment/integration/text_waffo_test.go)使用模拟商户响应检查原单恢复、凭证续签、发码、兑换、退款失败解冻和主动查询全额退款。部署前仍需验证真实签名投递与商户全额退款。

## 全站余额充值币种

从 v0.2.22-fork.12 起，管理员通过 `PUT /api/v1/admin/payment/config` 写入 `balance_recharge_currency`，例如 `USD`。配置使用现有支付设置存储，无需新增数据库迁移。首次配置前暂停创建余额充值订单。充值页通过 `GET /api/v1/payment/checkout-info` 读取该字段，并只展示以同一币种结算的支付方式。管理员切换币种前应先准备相应收款渠道。

新余额订单按配置核对支付方式和最终使用的收款渠道。客户端可随请求提交已展示的 `expected_recharge_currency`。该值与配置不一致，或同一支付方式在落单前出现混合币种时，返回 HTTP 409 和 `RECHARGE_CURRENCY_CHANGED`。请重新读取报价并确认金额。已创建订单按原单继续，订阅和独立商品沿用各自的结算规则。[配置读写](../backend/internal/service/payment_config_service.go) · [订单校验](../backend/internal/service/payment_order.go) · [收款渠道测试](../backend/internal/service/payment_stripe_checkout_test.go)

原生充值页按支付渠道允许的小数位计算手续费。例如 10 JPY 加 1% 手续费共付 11 JPY，10 KWD 加 1.23% 手续费共付 10.123 KWD。通过二维码重新发起支付时若币种已改，页面同样重新读取报价，请用户再次确认。[原生充值页回归用例](../frontend/src/views/user/__tests__/PaymentView.spec.ts)

## Creem 全额退款通知

退款成功通知有时附带付款时的交易快照，状态仍是 `paid`。此时服务按原交易号向 Creem 查询，核对订单号、币种、实付和全额退款金额后结清。商户尚未确认全额退回时保留待核账状态。同一通知在退款结清后重复送达，不会再次调整积分。[退款处理](../backend/internal/service/text_purchase_refund.go) · [回归用例](../backend/internal/payment/integration/text_purchase_postgres_test.go)

## CI 运行平台

`v0.2.22-fork.13` 的构建基线为 Go 1.27.5 和 `golang.org/x/net` v0.64.0，包含[后端安全扫描](https://github.com/Syh1906/sub2api/actions/runs/49249027346)报告的标准库和网络包修复。Go 模块、CI、发布工作流和三个 Docker 构建入口使用同一 Go 版本。

推送、拉取请求和使用默认选项手动运行 [CI](../.github/workflows/backend-ci.yml) 时，作业使用 Linux 运行机。通用部署检查覆盖 Docker Compose 安全配置、网关环境变量、容器运行资源和 Caddy 缓存配置。

出现明确的 macOS 部署需求时，再单独安排平台接入与验收。需要验证现有 Apple 容器部署脚本时，在 GitHub Actions 的 CI 页面选择 **Run workflow** 并勾选「运行 macOS 专属部署检查」。只有该次操作会为这项检查申请 macOS 运行机。

## 自有功能与修复

### OpenAI 账号跟随客户端协议（v0.2.22-fork.20）

OpenAI API Key 账号的 `extra.openai_follow_client_protocol` 默认关闭。启用前确认上游提供协议目录和交易回执，并为分组配置授权范围与价格。

- HTTP Chat Completions 和 Responses 保留客户请求的协议与对外型号。会话和缓存标识按来源 Key 隔离。流式 Chat 请求附带用量选项。上游负责渠道切换，单个型号的 429 或 5xx 不触发整个账号冷却。
- [目录同步](../backend/internal/service/openai_follow_client_protocol_catalog.go)读取 `GET /v1/models?include_protocols=1`。首次同步期间，仅列出已知可用的型号。上游超时或返回空目录时保留同一来源的有效快照，主动解绑或关闭配置后在下次刷新时移除该来源。
- [计价](../backend/internal/service/openai_follow_client_protocol_pricing.go)依次核对分组、渠道、本组上游基础报价和本地完整型号价卡。明确的分组或渠道规则优先，要求有效倍率和适用正价。普通缺价请求返回 HTTP 422 和 `model_pricing_unavailable`，已发送心跳的流通过错误事件返回原因。
- 发出请求前在 Redis 保存交易编号、分组、订阅归属和价格快照。正常扣款与用量明细一起提交。缺少可靠用量时，按原交易编号查询 `GET /v1/billing/receipts/{correlation_id}`。未确认的交易退避补查，超过 30 分钟仍未确认时标记为人工核对。
- 客户端断开后，上游确认终止且没有用量时，默认只记录已交付输出的长度及估算量。显式开启 `gateway.follow_client_disconnect_output_billing` 后可按已交付输出估算计费，不估算输入消耗。
- [账务回归](../backend/internal/service/openai_follow_client_billing_test.go)覆盖订阅扣费、补查去重、断流与存储失败。[目录回归](../backend/internal/service/openai_follow_client_catalog_test.go)覆盖同型号多来源、协议选择、首次同步与关闭回切。真实数据库扣款和线上供应商尚未验收。

### 个人融合 Key（v0.2.22-fork.19）

[正式版](https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.19)对应[源码提交](https://github.com/Syh1906/sub2api/commit/a19dbba245c3bfc016bebac7495539aaaf2987c8)。Linux amd64 镜像在 PostgreSQL 16 上升级至迁移 260 后，使用同一把融合 Key 向两个模拟上游发起 Messages 流式请求。两笔用量分别归属对应来源，停用其中一个来源后，其型号从目录移除，请求被拒绝。

登录用户通过 `GET /api/v1/keys/fusion` 获取本人可用的普通 Key 和分组已发布的模型。来源只显示尾号。`POST /api/v1/keys/fusion` 接收名称 `name` 和 2 至 64 个不同的 `source_key_ids`，不能嵌套融合 Key。来源无效时返回 `FUSION_SOURCES_INVALID`，模型名冲突时返回 `FUSION_MODEL_CONFLICT`。[创建接口](../backend/internal/handler/fusion_key.go)沿用普通 Key 的创建次数限制、首次明文和幂等重放脱敏规则。

[服务](../backend/internal/service/fusion_key.go)在创建时固定模型名、来源编号和原分组。[数据库迁移](../backend/migrations/260_api_key_fusion_routes.sql)建立映射表，按融合 Key 编号和型号唯一定位来源。映射中不保存来源凭据。先升级全部模型入口，再允许用户创建融合 Key。回退到不识别融合 Key 的版本前，应先停用融合 Key 并撤销相关临时凭证。

[鉴权中间件](../backend/internal/server/middleware/fusion_key.go)处理模型目录及 HTTP 文字调用，支持流式响应。请求使用来源 Key 的当前权限、额度、分组和用量归属。来源不可用、换组或型号下架时拒绝相关请求，不切换来源。要纳入新型号需重新创建融合 Key。删除融合 Key 时保留普通 Key，删除普通 Key 时只移除相关映射。

`GET /v1/models?include_protocols=1` 为每个文字模型提供 `supported_protocols`，取值为 `chat_completions`、`responses`、`messages` 和 `gemini`。复合分组同时检查显式路由的端点和目标平台。融合 Key 的临时凭证在此查询中还能读取对应的 `source_key_id`，用于核对本人用量。长期凭证不返回该编号。原生 Gemini 目录排除不支持其接口的来源。渠道读取失败时，融合目录在短缓存期内继续报告读取错误。

融合请求禁用备用分组、Messages 的分组型号替换和显式生图，保留来源渠道及账号原有的公开别名映射。普通 Key 仍遵循原分组设置。

[路由测试](../backend/internal/repository/fusion_key_test.go)覆盖归属、同名冲突、事务回滚、临时凭证、模型列表、分组授权、来源限额和删除。[PostgreSQL 集成测试](../backend/internal/repository/api_key_repo_integration_test.go)复用同一组场景。额度测试使用模拟请求，未调用真实上游。

### 临时调用凭证与接入协议（v0.2.22-fork.17）

登录用户通过 `POST /api/v1/keys/:id/temporary` 为自己的有效 API Key 获取临时凭证。响应只包含 `credential` 和 `expires_at`。临时凭证最长有效 15 分钟，且不超过原 Key 的到期时间。原 Key 的完整值仍只在首次创建成功时返回。

[签发服务](../backend/internal/service/temporary_key.go)用凭证摘要在 Redis 中关联用户、原 Key 和登录会话。[模型鉴权](../backend/internal/server/middleware/api_key_auth.go)及 [Gemini 鉴权](../backend/internal/server/middleware/api_key_auth_google.go)仅允许临时凭证用于模型发现和文字调用接口。每次鉴权都读取原 Key 的当前权限、分组和额度。退出签发会话、撤销全部会话、改密或更换登录邮箱后，客户端需重新获取凭证。临时请求耗尽额度时，[用量结算](../backend/internal/service/gateway_usage_billing.go)按原 Key 编号清除对应认证缓存。

[模型广场](../backend/internal/handler/model_plaza_handler.go)提供分组的 Messages 开关和 Claude Code 使用限制，供客户端标注可用的接入协议。

[凭证生命周期测试](../backend/internal/repository/temporary_key_test.go)覆盖用户归属、有效期、额度、停用、删除和会话撤销。[接口范围测试](../backend/internal/server/middleware/api_key_auth_test.go)覆盖两种鉴权入口对用量查询和媒体接口的限制。[缓存测试](../backend/internal/service/api_key_service_cache_test.go)检查原 Key 和临时凭证触发额度耗尽时清除同一条缓存。

### 网页会话、邮箱验证和 API Key 可见范围（v0.2.22-fork.16）

- [登录服务](../backend/internal/service/auth_service.go)对每个设备使用独立的 Redis 会话。退出后，该会话的访问和续期凭据同时失效。旧版本签发的会话需要重新登录，独立 API Key 不受网页退出影响。
- [邮件缓存](../backend/internal/repository/email_cache.go)在发信入队前按用途和邮箱限制重发，间隔为 5 分钟。验证码有效期为 15 分钟，成功校验后只能消费一次。换绑凭据与当前用户关联，恢复链接与账户和密码版本关联。注册和换绑发码不披露地址是否已被占用。
- [API Key 接口](../backend/internal/handler/api_key_handler.go)只在创建成功的首次响应中提供完整值。列表、详情、嵌套用量、管理查询和幂等重放仅显示尾号。查不到的记录和不属于当前账户的记录统一返回 404。
- [模型鉴权](../backend/internal/server/middleware/api_key_auth.go)与 [Gemini 鉴权](../backend/internal/server/middleware/api_key_auth_google.go)只接受请求头中的凭据。过期密钥不能查询用量、账单或任务，额度耗尽但身份有效的密钥仍可查询本人数据。来源限制拒绝时不返回地址。
- 公开设置和首屏数据省略内部构建版本。新建 OpenAI 分组时，管理端默认选中接受 Messages 输入，已有分组保留原设置。

[会话与验证码测试](../backend/internal/repository/session_email_test.go)覆盖撤销后续期、并发重发、用途隔离、过期和一次性消费。[密钥响应测试](../backend/internal/handler/dto/key_visibility_test.go)核对响应脱敏。真实邮件送达和部署环境的入口代理配置需单独验证。

### 按付款时间切换文字兑换码退款条件（v0.2.22-fork.15）

[正式版 v0.2.22-fork.15](https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.15) 包含[退款资格校验与配置](https://github.com/Syh1906/sub2api/commit/692e72d291741ba523e5769461493404c98e9aaf)。

运营方可在所有支付服务实例设置环境变量 `TEXT_VOUCHER_UNREDEEMED_FROM`，使用含时区的 RFC 3339 时间。重启后，付款时间达到该时刻的文字订单仅在购买后 14 天内且兑换码未兑换时可申请全额退款。已兑换但尚未消费的订单同样不可退。此前付款的订单仍按整笔积分未消费判断。未配置时沿用原规则，格式错误时启动失败。已受理的退款继续按原流程处理，无需数据库迁移。

[列表和详情](../backend/internal/service/text_purchase_detail.go)返回 `voucher.refund_requires_unredeemed` 标明本单是否适用新规则，`refund_eligible` 表示当前资格。新规则下已兑换的订单返回 `reason=redeemed`。[申请退款](../backend/internal/service/text_purchase_refund.go)在锁定购买者和订单后重新判断，条件不符时返回 HTTP 409 和 `REFUND_INELIGIBLE`，不冻结兑换码或扣除余额。[边界测试](../backend/internal/service/text_purchase_time_test.go)和 [PostgreSQL 交易测试](../backend/internal/payment/integration/text_purchase_postgres_test.go)覆盖生效时刻、14 天期限、旧单、新单和兑换与退款并发。测试使用模拟商户。

### 日文与繁体中文通知邮件（v0.2.22-fork.14）

[正式版 v0.2.22-fork.14](https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.14) 包含[通知语言同步和模板](https://github.com/Syh1906/sub2api/commit/847ca6aeabd81b1e5ba7e5a99d89a3b3c226f5f3)及[首屏配置修复](https://github.com/Syh1906/sub2api/commit/5eaf246418354ed80b49ba730554a2756fe53d02)。服务端注入的页面配置与公开接口共用同一语言同步标记。

[通知邮件服务](../backend/internal/service/notification_email_service.go)为 13 类内置事件增加日文和繁体中文模板。保留原有英文、中文模板和自定义内容。验证码与密码重置沿用请求语言，通过常规登录流程签发令牌或创建订单时记录收件人语言，供未指定语言的后续通知使用。公开设置中的 `notification_locale_supported` 表示支持语言同步。已登录客户端可在切换语言后向 `PUT /api/v1/user/notification-locale` 提交 `{"locale":"ja"}` 更新本人的通知偏好，支持 `en`、`zh`、`zh-CN`、`zh-TW` 和 `ja`。无匹配项时使用英文。限额告警的日、周和总限额标签，以及定时报表的标题和表头，都按收件人语言显示。错误原文和自定义字段保持不变。管理员可在[邮件模板编辑器](../frontend/src/views/admin/settings/EmailTemplateEditor.vue)切换新增语种。无需数据库迁移。

合并上游时核对事件清单、占位符和模板键，确保简繁体模板可以分别保存。[语言与变量测试](../backend/internal/service/notification_locales_test.go)、邮件队列、登录相关测试及前端类型检查已通过。本机模拟 SMTP 收件箱已核对日文验证码、日英繁三种重置邮件的标题和链接，按收件人偏好发送的繁中余额提醒、切换后的日文余额提醒，以及日文和繁中的日、周、总限额告警。定时报表测试覆盖四种报表名称、明细表头和错误原文。预览测试覆盖报表主题和限额标签。外部邮箱投递尚未验证。

### 仪表盘与 API Key 用量的查询时区

用户和管理员按日期查询仪表盘时，区间包含结束日，以当地次日零点为上界。纽约在 2026 年 3 月 8 日和 11 月 1 日分别统计 23 小时和 25 小时。返回的结束日期保留用户所选日期。趋势缓存按时区区分，小时和日期按查询时区分组。只有查询时区和服务端一致时才复用服务端的预汇总数据。查询其他时区时从用量明细汇总，长区间查询可能更慢。

`GET /v1/usage` 的模型统计和每日用量均使用 `timezone`。未指定时沿用服务端时区。累计指标中的今日用量、额度重置与支付结算规则不变。详见[管理员日期范围](../backend/internal/handler/admin/dashboard_handler.go)、[用户仪表盘](../backend/internal/handler/usage_handler.go)、[模型统计](../backend/internal/handler/gateway_handler.go)和[趋势查询](../backend/internal/repository/usage_log_repo_trend.go)。

[修复提交](https://github.com/Syh1906/sub2api/commit/71e1b8f96e5ad02efa59fcf2081ea5d3a04bfe55)基于 `v0.2.22-fork.12`，目标版本为 `v0.2.22-fork.13`，无需数据库迁移。处理器和仓储单元测试覆盖夏令时切换、日期回显、查询时区和预汇总参数。仓储使用模拟数据库验证 SQL，未在 PostgreSQL 上验证执行计划或查询耗时。

### 复合分组的账号统计定价

复合分组把请求分流到具体平台后，账号统计按该平台和最终上游模型匹配渠道自定义价格。此前使用分组类型 `composite` 匹配价格，已为具体平台配置的规则可能被跳过，统计成本因而回落到模型默认价。普通分组继续使用自身的平台；该修复只影响新生成的账号统计成本，历史记录和客户扣费沿用原值。

此项在 `d861ccb5` 后修复。回归用例覆盖异步结算保留分流平台、同名模型在不同平台配置不同价格，以及普通分组的价格选择。[账号统计计价](../backend/internal/service/account_stats_pricing.go) · [回归用例](../backend/internal/service/account_stats_pricing_test.go)

### 运营请求编号精确查询

管理员在请求明细中输入客户看到的请求编号或原计费编号，均可定位对应记录。返回值沿用运营编号，便于核对用量和扣费。客户列表仍按本人的可见编号查询。此变更无需数据库迁移。[运营查询](../backend/internal/repository/ops_repo_request_details.go)

### 插件上传验证

管理员可先通过 `GET /api/v1/admin/plugins/upload-policy` 获取本机允许的插件包字节数。此接口和上传入口使用同一会话及二次验证规则，使客户端能在发送大文件前完成验证。上传接口仍校验权限和实际大小。[插件管理接口](../backend/internal/handler/admin/plugin_handler.go)

### 站点设置的局部更新

管理员可通过 `PATCH /api/v1/admin/settings/site` 单独保存 `custom_menu_items`。空数组清空导航。完整设置与局部更新共用菜单校验，保留已有菜单 ID，新增项未指定 ID 时由服务分配。校验失败时本次修改均不写入。[局部更新测试](../backend/internal/handler/admin/setting_handler_site_test.go)

管理员可通过 `PATCH /api/v1/admin/settings/site` 在同一次请求中修改 `registration_enabled`、`site_name`、`site_subtitle`、`frontend_url`、`api_base_url`、`doc_url`、`contact_info`、`model_plaza_enabled` 或 `model_plaza_require_auth`。注册和模型广场开关使用 JSON 布尔值，文本字段使用字符串。传入空字符串可清空相应文本；省略的字段保留数据库原值。原生管理表单继续使用整组保存接口，并在提交时省略比对后未编辑的站点字段。

服务先校验全部字段，再用一条数据库语句写入提交的键。其他设置的值和更新时间都会保留。隔离 PostgreSQL 回归覆盖一位管理员正在保存会话绑定、另一位同时保存注册开关的情况。无需数据库迁移。[字段校验与写入](../backend/internal/service/setting_site.go) · [并发保存用例](../backend/internal/integration/site_settings_postgres_test.go)

同一接口也接受登录协议、客户默认值、注册与找回密码开关、备用模型、可见功能、表格分页和 SMTP 字段。布尔开关使用 JSON 布尔值，分页选项与邮箱后缀使用数组，协议文档使用含 `id`、`title`、`content_md` 的对象数组。只有部署已配置对应密钥或 WebAuthn 来源时才能打开 TOTP 或通行密钥。SMTP 密码省略或传空字符串均保留原值。原生设置页比较加载时和提交时的值，也会省略未编辑的这些字段。[字段类型与校验](../backend/internal/service/setting_sections.go)

局部更新也支持邀请返利的启停、比例、冻结时长、有效期和单个受邀用户上限，以及风控入口、会话封禁时长和例外用户 ID。任一字段不合法时整次修改拒绝。管理端返利流水的 `currency` 随实付金额返回，币种与原订单一致，非订单记录省略该字段。[设置校验](../backend/internal/service/setting_sections.go) · [返利查询](../backend/internal/repository/affiliate_repo.go)

### 数据库备份恢复

恢复程序在同一事务内执行备份 SQL。任一 SQL 出错即停止并向任务回报失败。备份工具应匹配目标 PostgreSQL 大版本，例如 18 版工具生成的 `transaction_timeout` 设置无法在 16 版数据库执行。恢复时可从备份中的已知业务值与恢复后的回读核对结果。[恢复程序](../backend/internal/repository/backup_pg_dumper.go) · [失败回执测试](../backend/internal/repository/backup_pg_dumper_test.go)

### 会话撤销、兑换记录与用量清理

用户撤销所有会话后，原访问凭据和刷新凭据均失效。迁移 259 为已有账户设置初始会话版本 0，正常升级保留这些账户的现有会话。撤销时数据库仅递增该账户的版本，新的登录凭据使用新版本。[会话撤销](../backend/internal/service/auth_service.go) · [数据库迁移](../backend/migrations/259_user_session_version.sql)

管理员删除兑换码时，数据库同时检查该码的领取状态和领取记录。单笔删除已领取的码返回冲突，批量回执只统计实际删除的行。CSV 保留兑换面额的小数精度，每次最多导出 10000 条，超过时可缩小筛选范围重新导出。[条件删除](../backend/internal/repository/redeem_code_repo.go) · [导出检查](../backend/internal/handler/admin/redeem_export_handler_test.go)

用量清理从所选时区的起始日零点开始，到结束日的下一天零点前为止。夏令时切换日也按该地的实际日期计算。[用量清理](../backend/internal/handler/admin/usage_handler.go)

### 公开站名的配置状态

公开设置、首屏注入数据和管理员设置响应增加只读布尔字段 `site_name_configured`。新安装或清空站名时该字段为 `false`，`site_name` 仍返回内置名称 `Sub2API`。已存储的非空站名均为 `true`，包括与内置名称完全相同的值。设置客户端可据此展示自己的默认站名。现有数据无需迁移，修改其他设置时应省略 `site_name` 以保留原值。[公开设置](../backend/internal/service/setting_public.go) · [管理端部分更新用例](../backend/internal/handler/admin/setting_handler_partial_payload_test.go)

### 普通 OpenAI 分组的标准视频任务

运营者可通过账号管理 API，在使用自定义 `base_url` 的 OpenAI API Key 账号的 `credentials.openai_capabilities` 中加入 `standard_videos`。上游须接受标准 `/v1/videos`，并在成功结果中返回整数 `usage.completion_tokens`。分组须允许媒体生成，并为对应模型在分组或渠道价目中配置固定的每输出 token 单价。方舟原生账号继续使用 `seedance` 和原生任务路径。

客户可用 JSON 或 multipart 表单提交 `model`、`prompt`，并可指定 `seconds`、`size`。创建返回的任务 ID 绑定客户、Key、分组和原上游账号，绑定保留七天。首次查询到成功（含下载、删除前的状态查询）时，服务按创建时的模型输出单价和供应商报告的用量结算。客户从未查询的任务不会由后台自动结算。排队、运行、失败和过期均无成功用量扣费；成功响应缺少有效用量时返回 502。创建遇到不确定的上游响应时，不自动重新提交。

标准视频的扣费、额度和用量明细在同一数据库事务内提交。临时写入失败时可以继续查询原任务。恢复后仅扣一次，明细显示实际扣除的金额。已结算的任务按客户、Key、分组和上游账号校验归属，有效 Key 即使用完额度也可重查、下载或删除终态任务。普通模式仍执行用户和分组的每分钟请求上限。结算凭据支持从归档读取，清理客户用量明细不影响任务有效期内的已付款读回。新任务和尚未结算的任务仍需通过消费准入。

客户可以从成功状态的 `video_url` 获取成品。标准 `GET /v1/videos/{id}/content` 要求上游提供二进制下载接口。标准 DELETE 支持删除已结束的任务；排队和运行状态返回 409。部分供应商使用同一条 DELETE 取消排队或删除已完成记录，客户在任务结束前应保留任务 ID 查询最终结果。

实现见[标准视频服务](../backend/internal/service/standard_video.go)和[网关路由](../backend/internal/server/routes/gateway.go)。Linux amd64 隔离验证覆盖成功、失败、过期、并发查询、跨客户访问、成品链接和终态删除。两个客户共用一个分组时，12,345 个输出 token 按每百万 token 计 2 个测试金额单位，账本产生一笔 0.02469，另一位客户的余额保持原值。

### Gemini 显式缓存续期结果未确认时的恢复

支持显式缓存的上游网关可能已经向供应商延长有效期，但无法确认结果。对 AxonHub 返回的 HTTP 502，sub2api 在 `error.status` 为 `UNKNOWN`、`google.rpc.ErrorInfo` 中的 `domain` 为 `axonhub` 且 `reason` 为 `GEMINI_CACHE_RENEWAL_OUTCOME_UNKNOWN` 时，保留原到期时间和恢复记录，并将网关响应返回客户端。

恢复记录仍有效时，同一缓存再次续期返回 409。后台接管后通过原账号操作原资源：原有效期仍有剩余时恢复到原期限，已到期时删除缓存。未确认的延期和这次恢复都不新增延期费用。连接中断继续使用原有恢复流程，上游明确拒绝时释放恢复记录。此项无需数据库迁移。[回归用例](../backend/internal/handler/gemini_cached_contents_billing_test.go) · [Issue #1](https://github.com/Syh1906/sub2api/issues/1)

### Gemini 显式缓存创建费用结算（v0.2.22-fork.11）

创建显式缓存时，上游返回实际 token 数之后，服务会结算本次输入费和所选有效期的存储费。旧版本在从预估金额切换到实际金额时过早释放数据库中的在途使用记录，可能出现创建成功、费用流水实扣为零。修复后，金额预留按实际报价替换，在途记录保留至计费任务完成。若余额不足以保存缓存，既有清理流程仍只结算已发生的输入费。回归覆盖正常创建和余额不足两种情况，无需数据库迁移。[创建计费回归](../backend/internal/handler/gemini_cached_contents_billing_test.go)

### Gemini 兼容渠道的单模型详情（v0.2.22-fork.10）

普通 Gemini 入口支持使用模型目录返回的完整名称读取详情，例如 `GET /v1beta/models/publisher/model-a`。分组白名单可以填写目录中的完整名称，也可以省略开头的 `models/`。合成路由使用包含发布者前缀的模型名，转发前逐段校验路径。读取自定义 Gemini 兼容渠道时，上游返回的 404 会传给客户端，即使请求的名字也在内置模型表中。本机已用可见范围不同的两个客户分组验证目录、详情、拒绝响应和用量。此项无需数据库迁移。[详情路由回归](../backend/internal/server/routes/gateway_test.go) · [兼容渠道响应回归](../backend/internal/handler/gemini_v1beta_handler_test.go)

### Stripe 原单恢复与双商户通知（v0.2.22-fork.10）

恢复待付单时，服务端先核对原商户绑定。即使加密收银会话保存了原公钥和付款意图，缺少绑定时也不返回这两项参数。客户端应以本次恢复响应为准，仅在服务端返回本单公钥后才使用设备上留存的原意图。

Stripe 通知使用付款意图中的订单编号选择验签商户。订单无法定位到唯一本地商户时，服务返回可重试的错误。双商户的签名、重复通知及账务结果通过[PostgreSQL 集成用例](../backend/internal/payment/integration/payment_precision_postgres_test.go)核对。

### 按原订单选择 Stripe 公开密钥（v0.2.22-fork.9 起）

创建、按购买标识重放或查询、恢复本人待付收银台时，响应的可选字段 `stripe_publishable_key` 对应该订单实际使用的 Stripe 实例。启用付款恢复签名时，新的 Stripe 会话将公开密钥和原付款意图一起保存。升级前的待付订单按原单记录的实例读取公开密钥；未保存付款意图的订单不会因恢复而重新下单。客户端应将同笔订单的公开密钥和付款意图配对，缺少对应密钥时提示核对渠道配置。站点的支付配置接口保留原有字段供既有调用方使用。此项不需要数据库迁移。[双商户回归用例](../backend/internal/service/payment_stripe_checkout_test.go)

### 三位小数支付币种的实付金额（v0.2.22-fork.7 起）

[迁移 258](../backend/migrations/258_payment_order_pay_amount_precision.sql) 将订单实付列从两位小数扩至三位，保留原有 18 位整数范围。升级会保留历史订单已存金额，早期舍入的第三位无法从数据库还原。订单积分面额和退款扣回的积分继续按现有账务精度记录，渠道退款按原单实付和支付币种换算。

[PostgreSQL 集成用例](../backend/internal/payment/integration/payment_precision_postgres_test.go) 覆盖直接支付 KWD 12.345，以及本金 KWD 12.000 加手续费 KWD 0.345。两笔订单均核对渠道请求、数据库回读、恢复原付款意图、签名通知、重放及错误金额。全额退款退回 KWD 12.345，第二笔扣回半数积分时退回 KWD 6.173。测试使用本地模拟 Stripe。

v0.2.22-fork.8 同步修正运营支付统计。总额、当日金额、均价、按天和按方式汇总、客户排行均按支付币种的小数位数返回。两笔 KWD 12.345 和 12.344 的合计为 24.689，均价为 12.345。[统计回归用例](../backend/internal/service/payment_stats_test.go)

### 原单恢复、在途消费与退款核对（v0.2.22-fork.6）

登录客户可在本人待付原单继续尚未发送的收银请求。服务在发往 Creem 前保存发送状态，收到链接后保存商户收银台编号。回执中断时，运营凭商户编号查询原收银台，核对购买标识、商品与数量后恢复链接；若商户确认未创建，可登记凭证关闭原单。已发送而结果未知的旧单也使用这一路径。Creem 回跳用 `local_order_id` 携带本站编号；付款交付仍依赖验签通知。新购买的退款期从签名成交快照中的已付款订单更新时间起算。旧单可凭同笔通知将原履约时间校正到更早的付款时间。[原单恢复](../backend/internal/service/text_checkout.go)

客户申请退回已兑换积分时，服务先核对本人是否仍有余额计费请求在途。迁移 256 让请求获准、异步结算与退款通过同一客户行排序。正常长请求会续期，失联登记仅在过期后由退款回收；已被回收的登记无法再扣款。未兑换的购买仍可单独退款。退款已批准但尚未派发时，运营可续办；明确拒绝时退回本单权益。商户交易仍显示已付款时，运营需取得本次退款最终失败或未受理的凭证，才能通过 `POST /api/v1/admin/payment/orders/:id/refund/resolve-failure` 登记并解冻。系统再次核对原交易、金额及申请时间，并记录操作人。[退款核对](../backend/internal/service/text_refund_reconciliation.go)

客户与运营的订单列表提供兑换状态，只有购买者详情提供仍可领取的兑换码。运营可在 `GET /api/v1/admin/payment/orders/:id/usage` 分页读取请求编号、结算时间及该请求从本单扣除的积分。迁移 257 保留历史已用合计，将新的单条及批量结算逐请求分配；没有请求编号的余额调减另行累计。升级已有实例时应先停止旧版接收新请求，让在途计费完成，再切换所有处理退款和计费的进程。[订单明细](../backend/internal/service/text_purchase_detail.go) · [消费归属迁移](../backend/migrations/257_text_purchase_usage.sql)

PostgreSQL 18 与模拟商户覆盖原单断点、通知延迟、退款拒绝和回执丢失、请求在途、跨单消费、防重及新旧数据。真实收退款需使用商户沙箱独立核验。[交易集成用例](../backend/internal/payment/integration/text_purchase_postgres_test.go)

### 单次购买、兑换交付与原单退款（v0.2.22-fork.5）

支持通过 Creem 托管结账购买文字积分兑换码。后端环境使用 `CREEM_MODE`（`test` 或 `prod`）、`CREEM_API_KEY`、`CREEM_WEBHOOK_SECRET`，按金额分别配置 `CREEM_PRODUCT_10`、`CREEM_PRODUCT_20`、`CREEM_PRODUCT_50`、`CREEM_PRODUCT_100`。商品须为对应面额的美元一次性商品。支付总开关启用且该档配置齐全时，登录客户可通过 `GET /api/v1/payment/text-offers` 查看可售档位。创建走原支付订单接口，类型为 `text_voucher`，方式为 `creem`。商户通知入口为 `POST /api/v1/payment/webhook/creem`，需订阅 `checkout.completed` 和 `refund.created`。

付款通知经签名、订单关联及金额核对后，同一笔购买签发一个归购买者所有的兑换码。客户从本人订单详情取码，使用原有兑换入口后才入账。迁移 255 记录每笔购买的已兑换和已用积分。账户余额下降时先消耗普通余额，接着按兑换时间从早到晚分配至购买记录。冻结余额与可用余额互转不会重复计算。历史未关联的余额作为普通余额处理。商品只适用于运营方已配置为仅提供文字服务的客户范围，模型权限仍由实际分组配置决定。

付款后 14 天内、整笔积分未消耗的客户可申请全额退款。申请冻结该笔权益；运营确认后根据原交易编号请求退款，未兑码失效，已兑未用积分只收回该笔。收到明确失败结果时退回冻结的权益，回执未知时仅查询原交易。外部商户自行退款、发生争议或部分退款时须人工对账。PostgreSQL 隔离测试使用模拟商户，验证签名、重复通知、本人兑换、多笔购买消费、超期、未兑及已兑退款、回执中断和兑换退款并发。[交易测试](../backend/internal/payment/integration/text_purchase_postgres_test.go)

### 支付订单防重与收银台恢复（v0.2.22-fork.5）

登录客户创建订单时可携带 `Idempotency-Key`。同一客户重复提交同一购买内容时返回原单，改换金额、方式或套餐会返回冲突。未携带标识的原有客户端可照常下单。迁移 254 为购买标识摘要建立客户内唯一约束，并为需要恢复的客户端支付参数预留加密列，既有订单可保留空值。

`GET /api/v1/payment/orders/purchase` 使用当前客户身份和原请求头查询，`GET /api/v1/payment/orders/:id/checkout` 读取本人的收银台。收银信息中的 `purchase_recovery` 和客户订单中的 `checkout_recovery` 用于识别服务端能力。待付且未过期的订单可恢复已有链接或二维码。支持签名密钥的实例在创建 SDK 会话时加密保存客户侧参数，更换设备后仍须满足支付商自身的有效期和使用条件。终态和过期订单只返回订单结果。服务端不因读取恢复接口再向支付商下单。已在 SQLite 检查并发创建、内容冲突、本人查询及终态收银限制，并用 PostgreSQL 18 验证迁移保留旧订单及客户内唯一约束。[订单恢复实现](../backend/internal/service/payment_checkout_recovery.go) · [定向测试](../backend/internal/service/payment_checkout_recovery_test.go)

### 带来源的模型基础参考价（v0.2.22-fork.4）

管理员通过 `GET /api/v1/admin/channels/model-reference-price?model=…` 查看指定型号的厂商目录参考。精确匹配且引用对应厂商资料时返回 `data.reference`，内含模型名、来源链接及有依据的每 Token 美元单价；未找到时为 null。模型广场的对应条目可含同一份 `vendor_reference`。原有查价接口及扣费逻辑继续提供既有行为。

服务在应用运营价覆盖前保留参考字段，按精确目录键查找。缺失的价格字段不返回，厂商列出的零值保留为 0；运营自建条目和通用系列回退不能作为厂商参考。已核对 [GPT-4.1 的标准文本价格](https://developers.openai.com/api/docs/models/gpt-4.1)，为随附目录中相应两条记录补充来源。实现与回归用例见 [价格读取](../backend/internal/service/vendor_price_reference.go)、[参考价测试](../backend/internal/service/vendor_price_reference_test.go)。无数据库迁移。

### 原生请求编号、翻页与 Key 写入核对（2026-11-19，v0.2.22-fork.3）

- 客户请求追踪以响应头 `X-Client-Request-Id` 查询常规网关及原生文本补全的新增成功记录。用量详情的 `customer_request_id` 与追踪列表一致，原 `request_id` 保留计费编号，重复的客户编号不合并扣费。迁移 252 为 `usage_logs` 增加可空字段。历史记录保留可以从原编号确定的值，旧原生记录只能使用已存的计费编号。
- 客户请求列表返回 `next_cursor`，下一页传入 `after` 与原筛选条件。按时间、记录类型与记录主键定位下一条，新增在列表顶部的请求不会挤动继续向后读取的位置。原有分页参数仍可使用。
- 管理员可通过 `GET /api/v1/admin/api-keys/:id/access` 核对单把 Key 的 ID、所属用户 ID、总额度、已用额度和状态。迁移 253 为仅改额度的操作增加持久缓存清理任务，沿用现有处理器；按请求累计用量不会触发该任务。
- [v0.2.22-fork.3](https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.3) 的 [Linux amd64 发布](https://github.com/Syh1906/sub2api/actions/runs/44345806587)已完成，源码提交 `2a9457bb1ae5d6a35a80e9c759c6ebaf2440000c`，镜像索引摘要 `sha256:9339eb5c7a7ef4a1425e2c868e3a1d7c0879886a81bf4dc68bbdf9820f86fef2`。该提交的 Linux 单元与集成测试、前端、静态检查、发布脚本检查及安全扫描均已通过。
- 按摘要启动正式镜像完成两项迁移，隔离 PostgreSQL 与模拟文本上游验证了响应头精确查询、不同客户的记录隔离、两笔独立记账、插入新请求后继续翻页、同刻混合分页、单 Key 核对与额度更新任务。后续同步上游时需保留独立计费编号、历史编号解释与额度缓存失效规则。

### 管理员 Key 额度、启停与用户请求记录（2026-11-18，v0.2.22-fork.2）

- 管理员通过既有 `PUT /api/v1/admin/api-keys/:id` 指定 `quota` 或正数 `quota_increase`，同时提交刚读取的 `expected_quota`。额度已变化时返回 409，客户端应重新读取。零总额度代表不限额，只有有限额度允许增量调整。启停使用 `status=active|inactive`。分组和限流重置沿用原接口，独立于额度调整。操作进入现有管理员审计。
- 总额度变更与扣量按同一条 Key 记录串行保存，历史消耗保持原值。重新启用时重新判断有效期和剩余额度；额度、状态成功更新后清除该 Key 的鉴权缓存。
- 已登录用户通过 `GET /api/v1/usage/requests` 查询自己的成功与失败记录。支持 `request_id` 精确匹配、日期、客户请求的模型、状态及分页，默认最近七天。列表以 `kind` 和 `id` 定位现有详情，时间相同的记录次序固定。失败记录继续遵循用户错误查看开关。没有采集耗时的记录返回空值。成功用量和失败日志各自沿用原有保留期限。
- [v0.2.22-fork.2](https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.2) 的 [Linux amd64 发布](https://github.com/Syh1906/sub2api/actions/runs/44306627042)已完成，源码为 `2f6ffa8ba439ad17b32e6671a358f955a204d746`，镜像索引摘要为 `sha256:ccfb3cb156fa4629c82a9179f21a20c1f5098a7d93c493489516d0455e0bb140`。本次 Go 单元与集成测试、静态检查、安全扫描均通过。GitHub 的 macOS 运行机未能分配，脚本作业未执行。
- 本机候选源码和按摘要拉取的正式镜像分别用两个隔离用户、PostgreSQL 和模拟模型服务验证。并发两次对同一基数加额只成功一次，停用、到期和额度耗尽均在实际模型入口拒绝；按响应头编号查询、同一时刻跨页、错误隐藏和跨用户详情检查通过。
- 代码位于 `internal/service/admin_api_key_access.go`、`internal/handler/user_requests.go` 和 `internal/repository/ops_repo_request_details.go`（相对 `backend/`）。没有数据库迁移。

### 原生标准客户端端点（2026-11-18，v0.2.22-fork.1）

- 新增旧版 Completions、标准音频、Moderations、Rerank 与 Decisions 的固定原生入口和根路径别名。复用客户身份、分组权限、并发、调度、余额与用量记账；不引入独立账本。
- 音频上传保留文件字节，音频响应保留媒体类型。Completions 保留原生文本/流式结构。音频与审核要求明确按次价格，Token 计费要求合法上游用量；不默认免费或估算伪造用量。
- 归属：`backend/internal/handler/openai_native_protocol.go`、`backend/internal/service/openai_native_protocol.go`、`openai_native_forward.go`，以及账号能力、路由和现有记账入口。无数据库迁移；接口与配置见[原生扩展协议](native-protocols.md)。
- 定向验证通过：7 个端点的原生转发、Completions SSE 与截断、multipart 文件/模型映射、音频/文本媒体类型、无身份拒绝、根路径与 `/v1` 模型白名单、按 Token/按次价格和计费来源、缺失价格/用量拒绝、上游 400 保留。合成账务测试中两次独立执行各扣 0.25，余额缓存 100 → 99.5；重复客户端编号不能合并账单，队列溢出仍执行必要记账。
- 验证使用 `GOMAXPROCS=2`、`go -C backend test -p=1 -tags=unit ./internal/service ./internal/handler ./internal/server/routes -run TestNativeProtocol` 及受影响的既有记账队列用例，使用合成上游和账务存储替身。没有真实模型/费用，也不把测试替身视为数据库整体联调。
- 审核的默认模型也进入白名单；拒绝重复或大小写歧义的路由和流式字段。Completions 需有输入和输出用量，自定义 Token 价格要明确对应方向；Rerank 与 Decisions 只读输入计量字段。
- 标准语音合成支持增量二进制或 SSE，转录与翻译可按上游能力转发 SSE。按次记账以对应音频完成事件或正常二进制结束为准，断流不扣费。归属：`backend/internal/service/openai_native_audio.go`、原生处理器及 HTTP 错误收尾。隔离 HTTP 与 PostgreSQL 已核对取消后成功、缺终止、二进制截断、Key 额度及订阅窗口；未涉及真实供应商、迁移或发布。
- 实现提交 `de5e184c2`，流式传输与用量修复提交 `887dd88da`。真实供应商能力与费用须按实际渠道另验。
- [v0.2.22-fork.1](https://github.com/Syh1906/sub2api/releases/tag/v0.2.22-fork.1) 已由[精简发布流程](https://github.com/Syh1906/sub2api/actions/runs/44226423818)发布；源码 `bf2e98ec9404b9cce46deb3a7d72696ab965c01a` 的 [CI](https://github.com/Syh1906/sub2api/actions/runs/44224610094) 通过。Linux amd64 镜像 `ghcr.io/syh1906/sub2api@sha256:e01cc225d8e49199fbedb73646d561e43f9edaada5eaed7a70252f7853e1fcb7` 已按摘要拉取并核对源码标签。隔离 PostgreSQL 实测：一笔文本生成和两笔语音各只记一次，客户端收到首段后离开而上游正常完成的语音仍按次计费。未部署到生产。
- 同步上游时逐项核对是否已提供等价端点，特别注意原生流式输出、multipart 模型映射、渠道价格来源、缺失用量处理和重复请求编号不能漏扣费。

后续每项功能或修复记录以下内容：

- 目的与可观察的行为差异，包括影响的接口、配置、权限或计费语义。
- 涉及模块与主要文件，相关提交和已发布版本；未发布时明确标注。
- 数据结构或迁移影响；无影响时简要说明。
- 实际验证范围、结果与尚未验证的条件，不用模拟结果替代真实服务验证。
- 与上游实现的关系，以及下一次同步时需要保留、调整或重新核对的内容。

公开条目不得包含私有调用方标识、私有链接、本机路径、内部部署信息或凭据；公共引用须指向克隆后可用的仓库文件或可访问的公开资料。

## 后续同步核对

本 fork 的 `v<上游版本>-fork.N` 发布标签默认走已有的精简流程：只发布 Linux amd64 镜像到自己的 GHCR 和对应的 GitHub Release，不向 Docker Hub 发布、也不发送通知。手动发布仍可按工作流参数选择目标。同步上游后保留此标签规则，发布不会自动部署到运行实例。

联调优先复用已验证且包含所需改动的镜像摘要。需要新镜像时，仅为实际使用的服务发布目标平台快照；当前工作流仅构建 Linux amd64。其他平台或正式版有明确交付需求时单独安排。手动运行[快照工作流](../.github/workflows/snapshot.yml)：使用默认分支已通过 CI 的完整提交和本 fork 已发布的基线，排除数据库迁移差异。成功后从该运行的 `snapshot.json` 取固定摘要。快照不更新正式标签或 Release。

同步前检查当前分歧与台账中的自有改动，确认目标分支或tag。可以快进时保持原历史；需要合并时逐项解决冲突，不以覆盖已有改动代替整合。

同步涉及数据库、依赖、鉴权、账务或协议行为时，分别核对对应变更与必要验证。若上游已覆盖本fork功能，记录证据及后续处理，不仅凭相似标题删除旧实现。每次同步后更新本表的基线和同步记录；发布或部署结果另按实际完成情况记录。
