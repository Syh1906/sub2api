package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/pkg/proxyurl"
	"go.uber.org/zap"
)

// BillingTransactionIDHeader 是 Sub 向上游聚合网关传递的单笔交易编号请求头，
// 与多轮会话粘性头 AH-Trace-Id 完全独立。
const BillingTransactionIDHeader = "X-Billing-Transaction-Id"

const (
	defaultFollowClientInFlightTTL     = 10 * time.Minute
	defaultFollowClientReconcileMaxAge = 30 * time.Minute
	defaultFollowClientReconcileBase   = 5 * time.Second
	defaultFollowClientReconcileMax    = 2 * time.Minute
)

// FollowClientInFlightKVStore 抽象轻量在途记录存储（生产走 Redis 短 TTL，测试可走内存实现）。
type FollowClientInFlightKVStore interface {
	Set(ctx context.Context, key string, value []byte, ttl time.Duration) error
	Get(ctx context.Context, key string) ([]byte, bool, error)
	Delete(ctx context.Context, key string) error
	ListPrefix(ctx context.Context, prefix string) (map[string][]byte, error)
}

// MemoryFollowClientInFlightKVStore 提供线程安全的内存实现，用于单元测试与无 Redis 降级。
type MemoryFollowClientInFlightKVStore struct {
	mu    sync.RWMutex
	items map[string]memoryKVItem
}

type memoryKVItem struct {
	data      []byte
	expiresAt time.Time
}

func NewMemoryFollowClientInFlightKVStore() *MemoryFollowClientInFlightKVStore {
	return &MemoryFollowClientInFlightKVStore{
		items: make(map[string]memoryKVItem),
	}
}

func (m *MemoryFollowClientInFlightKVStore) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	var exp time.Time
	if ttl > 0 {
		exp = time.Now().Add(ttl)
	}
	cp := append([]byte(nil), value...)
	m.items[key] = memoryKVItem{data: cp, expiresAt: exp}
	return nil
}

func (m *MemoryFollowClientInFlightKVStore) Get(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.RLock()
	item, ok := m.items[key]
	m.mu.RUnlock()
	if !ok {
		return nil, false, nil
	}
	if !item.expiresAt.IsZero() && time.Now().After(item.expiresAt) {
		m.mu.Lock()
		delete(m.items, key)
		m.mu.Unlock()
		return nil, false, nil
	}
	return append([]byte(nil), item.data...), true, nil
}

func (m *MemoryFollowClientInFlightKVStore) Delete(_ context.Context, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.items, key)
	return nil
}

func (m *MemoryFollowClientInFlightKVStore) ListPrefix(_ context.Context, prefix string) (map[string][]byte, error) {
	now := time.Now()
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string][]byte)
	for k, item := range m.items {
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if !item.expiresAt.IsZero() && now.After(item.expiresAt) {
			continue
		}
		out[k] = append([]byte(nil), item.data...)
	}
	return out, nil
}

// FollowClientBillingContext 只保存重建原账单所需的字段，不保存客户凭据或请求正文。
type FollowClientBillingContext struct {
	SubscriptionID   int64   `json:"subscription_id,omitempty"`
	SubscriptionType string  `json:"subscription_type,omitempty"`
	Platform         string  `json:"platform,omitempty"`
	QuotaPlatform    string  `json:"quota_platform,omitempty"`
	Quota            float64 `json:"quota,omitempty"`
	RateLimit5h      float64 `json:"rate_limit_5h,omitempty"`
	RateLimit1d      float64 `json:"rate_limit_1d,omitempty"`
	RateLimit7d      float64 `json:"rate_limit_7d,omitempty"`
	FreeFast         bool    `json:"free_fast,omitempty"`
	LongContext      *bool   `json:"long_context,omitempty"`
	ClientRequestID  *string `json:"client_request_id,omitempty"`
	ServiceTier      *string `json:"service_tier,omitempty"`
	ReasoningEffort  *string `json:"reasoning_effort,omitempty"`
}

// FollowClientInFlightRecord 是请求发出前写入短 TTL 存储的轻量在途记录。
type FollowClientInFlightRecord struct {
	Billing             FollowClientBillingContext          `json:"billing"`
	ConfirmedUsage      *OpenAIUsage                        `json:"confirmed_usage,omitempty"`
	TransactionID       string                              `json:"transaction_id"`
	SourceAPIKeyID      int64                               `json:"source_api_key_id"`
	UserID              int64                               `json:"user_id"`
	GroupID             int64                               `json:"group_id"`
	AccountID           int64                               `json:"account_id"`
	UpstreamBaseURL     string                              `json:"upstream_base_url"`
	InboundEndpoint     string                              `json:"inbound_endpoint"`
	RequestPayloadHash  string                              `json:"request_payload_hash"`
	Stream              bool                                `json:"stream"`
	PricingSnapshot     FollowClientProtocolPricingSnapshot `json:"pricing_snapshot"`
	CreatedAt           time.Time                           `json:"created_at"`
	ObservedOutputBytes int64                               `json:"observed_output_bytes,omitempty"`
	ObservedOutputRunes int64                               `json:"observed_output_runes,omitempty"`
}

// PendingReconciliationRecord 是独立于 usage_logs 的待核对记录（绝不写入 0 token usage_logs 占位行）。
type PendingReconciliationRecord struct {
	InFlight             FollowClientInFlightRecord `json:"in_flight"`
	Reason               string                     `json:"reason"`
	Attempts             int                        `json:"attempts"`
	NextCheckAt          time.Time                  `json:"next_check_at"`
	CreatedAt            time.Time                  `json:"created_at"`
	ManualReviewRequired bool                       `json:"manual_review_required"`
	TerminalStatus       string                     `json:"terminal_status,omitempty"`
	SettledOutputFloor   int                        `json:"settled_output_floor,omitempty"`
}

// UpstreamBillingReceipt 对应上游只读回执接口 GET /v1/billing/receipts/{correlation_id} 的响应体。
type UpstreamBillingReceipt struct {
	CorrelationID     string                       `json:"correlation_id"`
	RequestID         int                          `json:"request_id"`
	Status            string                       `json:"status"`
	Confirmed         bool                         `json:"confirmed"`
	ModelID           string                       `json:"model_id"`
	Format            string                       `json:"format"`
	Stream            bool                         `json:"stream"`
	ResultExecutionID *int                         `json:"result_execution_id,omitempty"`
	ClientStatusCode  *int                         `json:"client_status_code,omitempty"`
	UsageSource       string                       `json:"usage_source"`
	Usage             *UpstreamBillingReceiptUsage `json:"usage,omitempty"`
}

type UpstreamBillingReceiptUsage struct {
	PromptTokens        int64    `json:"prompt_tokens"`
	CompletionTokens    int64    `json:"completion_tokens"`
	TotalTokens         int64    `json:"total_tokens"`
	CachedTokens        int64    `json:"cached_tokens,omitempty"`
	CacheCreationTokens int64    `json:"cache_creation_tokens,omitempty"`
	ReasoningTokens     int64    `json:"reasoning_tokens,omitempty"`
	TotalCost           *float64 `json:"total_cost,omitempty"`
}

// ErrUpstreamReceiptNotFound 表示上游明确返回 404（未收到该交易编号的请求）。
var ErrUpstreamReceiptNotFound = errors.New("upstream billing receipt not found")

// UpstreamReceiptFetcher 抽象按交易编号查询上游只读回执的能力。
type UpstreamReceiptFetcher interface {
	FetchReceipt(ctx context.Context, baseURL, apiKey, transactionID string) (*UpstreamBillingReceipt, error)
}

// HTTPUpstreamReceiptFetcher 通过标准 HTTP GET 查询上游 /v1/billing/receipts/{correlation_id}。
type HTTPUpstreamReceiptFetcher struct {
	Client *http.Client
}

func newFollowClientHTTPClient(proxyURL string, timeout time.Duration) (*http.Client, error) {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	client := &http.Client{Timeout: timeout}
	_, parsed, err := proxyurl.Parse(proxyURL)
	if err != nil {
		return nil, errors.New("invalid account proxy URL")
	}
	if parsed == nil {
		return client, nil
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, fmt.Errorf("unexpected default transport type %T", http.DefaultTransport)
	}
	transport := base.Clone()
	transport.Proxy = http.ProxyURL(parsed)
	client.Transport = transport
	return client, nil
}

func (f *HTTPUpstreamReceiptFetcher) FetchReceipt(
	ctx context.Context,
	baseURL, apiKey, transactionID string,
) (*UpstreamBillingReceipt, error) {
	client := f.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmedBase == "" {
		return nil, errors.New("upstream base URL is empty")
	}
	parsedBase, err := url.Parse(trimmedBase)
	if err != nil || (parsedBase.Scheme != "http" && parsedBase.Scheme != "https") || parsedBase.Host == "" {
		return nil, fmt.Errorf("invalid upstream base URL: %q", baseURL)
	}
	if !strings.HasSuffix(trimmedBase, "/v1") {
		trimmedBase += "/v1"
	}
	endpoint := trimmedBase + "/billing/receipts/" + url.PathEscape(strings.TrimSpace(transactionID))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	req.Header.Set("Accept", "application/json")

	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrUpstreamReceiptNotFound
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 2048))
		return nil, fmt.Errorf("upstream receipt status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var receipt UpstreamBillingReceipt
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&receipt); err != nil {
		return nil, fmt.Errorf("decode upstream receipt: %w", err)
	}
	return &receipt, nil
}

// ReconcileOutcome 描述单次补查执行后的终态或退避状态。
type ReconcileOutcome string

const (
	ReconcileOutcomeSettledActual      ReconcileOutcome = "settled_actual"
	ReconcileOutcomeSettledPartial     ReconcileOutcome = "settled_partial"
	ReconcileOutcomeSettledOutputFloor ReconcileOutcome = "settled_output_floor"
	ReconcileOutcomeClosedUnbilled     ReconcileOutcome = "closed_unbilled"
	ReconcileOutcomeBackoffRetry       ReconcileOutcome = "backoff_retry"
	ReconcileOutcomeManualReview       ReconcileOutcome = "manual_review"
)

// ReconcileSettleFunc 是补查确认终态后执行一次去重结算的回调。
// 结算必须沿用 pending.InFlight.TransactionID（作为 request_id）、RequestPayloadHash 与事前 PricingSnapshot。
type ReconcileSettleFunc func(ctx context.Context, record FollowClientInFlightRecord, usage OpenAIUsage, usageSource string) error

// DisconnectAbuseMonitor 跟踪同一来源 Key 下「高输出中途断流无 usage」的频次与输出量，
// 用于第二层断流风控限流，防止末尾主动断连套利。
type DisconnectAbuseMonitor struct {
	mu                sync.Mutex
	window            time.Duration
	maxAbortsInWindow int
	minOutputTokens   int
	eventsBySourceKey map[int64][]time.Time
}

func NewDisconnectAbuseMonitor(window time.Duration, maxAbortsInWindow, minOutputTokens int) *DisconnectAbuseMonitor {
	if window <= 0 {
		window = 10 * time.Minute
	}
	if maxAbortsInWindow <= 0 {
		maxAbortsInWindow = 5
	}
	if minOutputTokens <= 0 {
		minOutputTokens = 200
	}
	return &DisconnectAbuseMonitor{
		window:            window,
		maxAbortsInWindow: maxAbortsInWindow,
		minOutputTokens:   minOutputTokens,
		eventsBySourceKey: make(map[int64][]time.Time),
	}
}

// RecordAndCheck 记录一次无 usage 的已输出断流；当来源 Key 在窗口内的高输出断流次数达到阈值时返回 true。
func (m *DisconnectAbuseMonitor) RecordAndCheck(sourceKeyID int64, estimatedOutputTokens int, now time.Time) bool {
	if m == nil || sourceKeyID <= 0 || estimatedOutputTokens < m.minOutputTokens {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-m.window)

	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneExpiredLocked(cutoff)
	history := m.eventsBySourceKey[sourceKeyID]
	kept := history[:0]
	for _, ts := range history {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	kept = append(kept, now)
	m.eventsBySourceKey[sourceKeyID] = kept
	return len(kept) >= m.maxAbortsInWindow
}

// IsBlocked 判断指定来源 Key 当前是否处于高输出断流风控窗口限流中。
func (m *DisconnectAbuseMonitor) IsBlocked(sourceKeyID int64, now time.Time) bool {
	if m == nil || sourceKeyID <= 0 {
		return false
	}
	if now.IsZero() {
		now = time.Now()
	}
	cutoff := now.Add(-m.window)

	m.mu.Lock()
	defer m.mu.Unlock()
	history := m.eventsBySourceKey[sourceKeyID]
	if len(history) == 0 {
		return false
	}
	kept := history[:0]
	for _, ts := range history {
		if ts.After(cutoff) {
			kept = append(kept, ts)
		}
	}
	if len(kept) == 0 {
		delete(m.eventsBySourceKey, sourceKeyID)
		return false
	}
	m.eventsBySourceKey[sourceKeyID] = kept
	return len(kept) >= m.maxAbortsInWindow
}

func (m *DisconnectAbuseMonitor) pruneExpiredLocked(cutoff time.Time) {
	if len(m.eventsBySourceKey) < 256 {
		return
	}
	for k, history := range m.eventsBySourceKey {
		kept := history[:0]
		for _, ts := range history {
			if ts.After(cutoff) {
				kept = append(kept, ts)
			}
		}
		if len(kept) == 0 {
			delete(m.eventsBySourceKey, k)
		} else {
			m.eventsBySourceKey[k] = kept
		}
	}
}

// EstimateConservativeOutputTokens 根据实际已下发给客户端的输出字符数与字节数
// 计算保守下界输出 Token 数（仅针对输出侧，绝不对无证据输入做全价盲算）。
func EstimateConservativeOutputTokens(observedBytes, observedRunes int64) int {
	if observedBytes <= 0 && observedRunes <= 0 {
		return 0
	}
	// 保守下界：按每 4 个 Unicode 字符约 1 个输出 token 向下取整，至少 1 token（仅在确有实际输出时）。
	base := observedRunes / 4
	if base == 0 && observedBytes >= 4 {
		base = observedBytes / 6
	}
	if base <= 0 {
		return 1
	}
	return int(base)
}

const (
	followClientInFlightKeyPrefix = "sub2api:billing:inflight:"
	followClientPendingKeyPrefix  = "sub2api:billing:pending:"
)

// FollowClientSettlementTracker 管理跟随客户端协议链路的在途短 TTL 记录、
// 优雅停机排空、独立待核对队列与退避补查结算。
type FollowClientSettlementTracker struct {
	inFlightStore                FollowClientInFlightKVStore
	pendingStore                 FollowClientInFlightKVStore
	inFlightTTL                  time.Duration
	reconcileMaxAge              time.Duration
	disconnectOutputFloorBilling bool
	quotaUpdater                 APIKeyQuotaUpdater
	abuseMonitor                 *DisconnectAbuseMonitor
	drained                      chan struct{}
	activeMu                     sync.Mutex
	activeTransactions           map[string]*PendingReconciliationRecord
	nowFunc                      func() time.Time
}

type FollowClientSettlementOptions struct {
	QuotaUpdater                 APIKeyQuotaUpdater
	InFlightStore                FollowClientInFlightKVStore
	PendingStore                 FollowClientInFlightKVStore
	InFlightTTL                  time.Duration
	ReconcileMaxAge              time.Duration
	DisconnectOutputFloorBilling bool
	AbuseMonitor                 *DisconnectAbuseMonitor
}

func NewFollowClientSettlementTracker(opts FollowClientSettlementOptions) *FollowClientSettlementTracker {
	inFlight := opts.InFlightStore
	if inFlight == nil {
		inFlight = NewMemoryFollowClientInFlightKVStore()
	}
	pending := opts.PendingStore
	if pending == nil {
		pending = NewMemoryFollowClientInFlightKVStore()
	}
	ttl := opts.InFlightTTL
	if ttl <= 0 {
		ttl = defaultFollowClientInFlightTTL
	}
	maxAge := opts.ReconcileMaxAge
	if maxAge <= 0 {
		maxAge = defaultFollowClientReconcileMaxAge
	}
	abuse := opts.AbuseMonitor
	if abuse == nil {
		abuse = NewDisconnectAbuseMonitor(10*time.Minute, 5, 200)
	}
	return &FollowClientSettlementTracker{
		inFlightStore:                inFlight,
		pendingStore:                 pending,
		inFlightTTL:                  ttl,
		reconcileMaxAge:              maxAge,
		disconnectOutputFloorBilling: opts.DisconnectOutputFloorBilling,
		quotaUpdater:                 opts.QuotaUpdater,
		abuseMonitor:                 abuse,
		activeTransactions:           make(map[string]*PendingReconciliationRecord),
		nowFunc:                      time.Now,
	}
}

func (t *FollowClientSettlementTracker) now() time.Time {
	if t != nil && t.nowFunc != nil {
		return t.nowFunc()
	}
	return time.Now()
}

// GenerateBillingTransactionID 生成单笔独立的交易编号（35 字符，无明文客户信息）。
func GenerateBillingTransactionID() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return fmt.Sprintf("tx_%d", time.Now().UnixNano())
	}
	return "tx_" + hex.EncodeToString(raw[:])
}

// BeginInFlight 在发出上游请求前写入短 TTL 在途记录并计入停机排空等待组。
func (t *FollowClientSettlementTracker) BeginInFlight(ctx context.Context, rec FollowClientInFlightRecord) error {
	if t == nil || strings.TrimSpace(rec.TransactionID) == "" {
		return nil
	}
	if rec.CreatedAt.IsZero() {
		rec.CreatedAt = t.now()
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if err := t.inFlightStore.Set(ctx, followClientInFlightKeyPrefix+rec.TransactionID, data, t.inFlightTTL); err != nil {
		return err
	}
	t.rememberActive(rec.TransactionID, nil)
	return nil
}

func (t *FollowClientSettlementTracker) rememberActive(id string, pending *PendingReconciliationRecord) {
	t.activeMu.Lock()
	defer t.activeMu.Unlock()
	if len(t.activeTransactions) == 0 {
		t.drained = make(chan struct{})
	}
	t.activeTransactions[id] = pending
}

func (t *FollowClientSettlementTracker) finishActive(txID string) {
	t.activeMu.Lock()
	if _, exists := t.activeTransactions[txID]; exists {
		delete(t.activeTransactions, txID)
		if len(t.activeTransactions) == 0 {
			close(t.drained)
		}
	}
	t.activeMu.Unlock()
}

// CompleteSettled 在正常结算完成后立即清理在途记录并释放停机排空计数。
func (t *FollowClientSettlementTracker) CompleteSettled(ctx context.Context, txID string) {
	if t == nil || strings.TrimSpace(txID) == "" {
		return
	}
	billingCtx, cancel := detachedBillingContext(ctx)
	defer cancel()
	if err := t.inFlightStore.Delete(billingCtx, followClientInFlightKeyPrefix+txID); err != nil {
		logger.L().Warn("remove settled transaction", zap.String("transaction_id", txID), zap.Error(err))
	}
	t.finishActive(txID)
}

// MoveToPendingReconciliation 将结果不明或进程恢复的在途记录转入独立待核对存储（不写 0 token usage_logs）。
func (t *FollowClientSettlementTracker) MoveToPendingReconciliation(
	ctx context.Context,
	rec FollowClientInFlightRecord,
	reason string,
) error {
	if t == nil || strings.TrimSpace(rec.TransactionID) == "" {
		return nil
	}
	now := t.now()
	pending := PendingReconciliationRecord{
		InFlight:    rec,
		Reason:      reason,
		Attempts:    0,
		NextCheckAt: now.Add(defaultFollowClientReconcileBase),
		CreatedAt:   now,
	}
	// 请求取消后也要限时交接。暂时无法持久化时保留已观察到的用量，后台继续交接。
	billingCtx, cancel := detachedBillingContext(ctx)
	defer cancel()
	if err := t.storePending(billingCtx, &pending); err != nil {
		t.rememberActive(rec.TransactionID, &pending)
		return err
	}
	return nil
}

func (t *FollowClientSettlementTracker) storePending(ctx context.Context, p *PendingReconciliationRecord) error {
	data, err := json.Marshal(p)
	if err != nil {
		return err
	}
	id := p.InFlight.TransactionID
	if err := t.pendingStore.Set(ctx, followClientPendingKeyPrefix+id, data, 24*time.Hour); err != nil {
		return err
	}
	t.CompleteSettled(ctx, id)
	return nil
}

func (t *FollowClientSettlementTracker) retryPendingWrites(ctx context.Context) error {
	t.activeMu.Lock()
	var pending []*PendingReconciliationRecord
	for _, p := range t.activeTransactions {
		if p != nil {
			pending = append(pending, p)
		}
	}
	t.activeMu.Unlock()
	for _, p := range pending {
		if err := t.storePending(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

// RecoverOrphanedInFlight 在进程重启恢复时扫描残留的短 TTL 在途记录并转入独立待核对存储。
func (t *FollowClientSettlementTracker) RecoverOrphanedInFlight(ctx context.Context) (int, error) {
	if t == nil {
		return 0, nil
	}
	entries, err := t.inFlightStore.ListPrefix(ctx, followClientInFlightKeyPrefix)
	if err != nil {
		return 0, err
	}
	recovered := 0
	for _, raw := range entries {
		var rec FollowClientInFlightRecord
		if err := json.Unmarshal(raw, &rec); err != nil || rec.TransactionID == "" {
			continue
		}
		t.activeMu.Lock()
		_, active := t.activeTransactions[rec.TransactionID]
		t.activeMu.Unlock()
		if active {
			continue
		}
		// 写待核对记录与删除在途记录之间可能重启。已保存的用量和退避进度优先。
		_, pending, err := t.GetPending(ctx, rec.TransactionID)
		if err != nil {
			return recovered, err
		}
		if pending {
			t.CompleteSettled(ctx, rec.TransactionID)
			continue
		}
		if err := t.MoveToPendingReconciliation(ctx, rec, "restart_recovery"); err != nil {
			return recovered, err
		}
		recovered++
	}
	return recovered, nil
}

// Drain 供服务优雅停机调用，等待全部在途请求结算或转入待核对存储完成。
func (t *FollowClientSettlementTracker) Drain(ctx context.Context) error {
	if t == nil {
		return nil
	}
	if err := t.retryPendingWrites(ctx); err != nil {
		return err
	}
	t.activeMu.Lock()
	done := t.drained
	t.activeMu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// GetPending 读取指定交易编号的待核对记录。
func (t *FollowClientSettlementTracker) GetPending(ctx context.Context, txID string) (*PendingReconciliationRecord, bool, error) {
	if t == nil {
		return nil, false, nil
	}
	raw, ok, err := t.pendingStore.Get(ctx, followClientPendingKeyPrefix+txID)
	if err != nil || !ok {
		return nil, false, err
	}
	var rec PendingReconciliationRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, false, err
	}
	return &rec, true, nil
}

// ListPending 列出全部待核对记录，供后台退避补查循环扫描。
func (t *FollowClientSettlementTracker) ListPending(ctx context.Context) ([]PendingReconciliationRecord, error) {
	if t == nil || t.pendingStore == nil {
		return nil, nil
	}
	items, err := t.pendingStore.ListPrefix(ctx, followClientPendingKeyPrefix)
	if err != nil {
		return nil, err
	}
	out := make([]PendingReconciliationRecord, 0, len(items))
	for _, raw := range items {
		var rec PendingReconciliationRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			continue
		}
		out = append(out, rec)
	}
	return out, nil
}

// IsSourceKeyAbuseBlocked 检查来源 Key 是否命中第二层高输出断流风控限流。
func (t *FollowClientSettlementTracker) IsSourceKeyAbuseBlocked(sourceKeyID int64) bool {
	if t == nil || t.abuseMonitor == nil {
		return false
	}
	return t.abuseMonitor.IsBlocked(sourceKeyID, t.now())
}

// HandleConfirmedDisconnectWithoutUsage 执行第二层断流结案：
//   - 不对无证据输入做全价盲算；
//   - 记录已实际下发给客户端的输出观测值，并在开启输出下界计费时仅按输出保守下界一次结算；
//   - 更新同来源 Key 的高输出断流风控计数；
//   - 直接终态结案，不堆积人工核对队列。
func (t *FollowClientSettlementTracker) HandleConfirmedDisconnectWithoutUsage(
	ctx context.Context,
	rec FollowClientInFlightRecord,
	settle ReconcileSettleFunc,
) (ReconcileOutcome, bool, error) {
	estimatedOut := EstimateConservativeOutputTokens(rec.ObservedOutputBytes, rec.ObservedOutputRunes)
	riskTriggered := false
	if t != nil && t.abuseMonitor != nil {
		riskTriggered = t.abuseMonitor.RecordAndCheck(rec.SourceAPIKeyID, estimatedOut, t.now())
	}
	logger.L().Info("confirmed disconnect without reported usage",
		zap.String("transaction_id", rec.TransactionID), zap.Int64("output_bytes", rec.ObservedOutputBytes),
		zap.Int64("output_runes", rec.ObservedOutputRunes), zap.Int("estimated_output_tokens", estimatedOut),
		zap.Bool("estimate_billing", t.disconnectOutputFloorBilling))
	if t.disconnectOutputFloorBilling && estimatedOut > 0 && settle != nil {
		usage := OpenAIUsage{
			InputTokens:  0,
			OutputTokens: estimatedOut,
		}
		if err := settle(ctx, rec, usage, "output_floor"); err != nil {
			return ReconcileOutcomeBackoffRetry, riskTriggered, err
		}
		t.CompleteSettled(ctx, rec.TransactionID)
		if err := t.pendingStore.Delete(ctx, followClientPendingKeyPrefix+rec.TransactionID); err != nil {
			return ReconcileOutcomeBackoffRetry, riskTriggered, err
		}
		return ReconcileOutcomeSettledOutputFloor, riskTriggered, nil
	}
	if t != nil {
		t.CompleteSettled(ctx, rec.TransactionID)
		if err := t.pendingStore.Delete(ctx, followClientPendingKeyPrefix+rec.TransactionID); err != nil {
			return ReconcileOutcomeBackoffRetry, riskTriggered, err
		}
	}
	return ReconcileOutcomeClosedUnbilled, riskTriggered, nil
}

// ReconcileOnce 按交易编号向上游只读回执接口执行一次退避补查并推进状态机。
func (t *FollowClientSettlementTracker) ReconcileOnce(
	ctx context.Context,
	txID, internalAPIKey string,
	fetcher UpstreamReceiptFetcher,
	settle ReconcileSettleFunc,
) (ReconcileOutcome, error) {
	if t == nil || settle == nil {
		return ReconcileOutcomeBackoffRetry, errors.New("settlement tracker or ledger unavailable")
	}
	pending, ok, err := t.GetPending(ctx, txID)
	if err != nil {
		return ReconcileOutcomeBackoffRetry, err
	}
	if !ok {
		return ReconcileOutcomeClosedUnbilled, nil
	}

	if pending.ManualReviewRequired {
		return ReconcileOutcomeManualReview, nil
	}
	// 已有可靠的响应时，只重试写账，不再依赖上游回执或重发推理请求。
	commit := func(usage OpenAIUsage, source string) (ReconcileOutcome, error) {
		if err := settle(ctx, pending.InFlight, usage, source); err != nil {
			return t.scheduleNextReconcile(ctx, pending, err)
		}
		if err := t.pendingStore.Delete(ctx, followClientPendingKeyPrefix+txID); err != nil {
			return ReconcileOutcomeBackoffRetry, err
		}
		if source == "partial" {
			return ReconcileOutcomeSettledPartial, nil
		}
		return ReconcileOutcomeSettledActual, nil
	}
	if usage := pending.InFlight.ConfirmedUsage; usage != nil {
		return commit(*usage, "actual")
	}
	if fetcher == nil {
		return t.scheduleNextReconcile(ctx, pending, errors.New("billing receipt lookup unavailable"))
	}
	receipt, fetchErr := fetcher.FetchReceipt(ctx, pending.InFlight.UpstreamBaseURL, internalAPIKey, txID)
	if errors.Is(fetchErr, ErrUpstreamReceiptNotFound) && pending.Reason == "transport_error" && pending.InFlight.ObservedOutputBytes == 0 {
		// 只有尚未收到响应的交易才可能未到达上游。有交付证据时不能根据 404 销账。
		if err := t.pendingStore.Delete(ctx, followClientPendingKeyPrefix+txID); err != nil {
			return ReconcileOutcomeBackoffRetry, err
		}
		return ReconcileOutcomeClosedUnbilled, nil
	}
	if fetchErr != nil {
		return t.scheduleNextReconcile(ctx, pending, fetchErr)
	}
	if receipt == nil || receipt.CorrelationID != txID {
		return t.scheduleNextReconcile(ctx, pending, errors.New("billing receipt transaction mismatch"))
	}
	if !receipt.Confirmed || receipt.Status == "in_progress" {
		return t.scheduleNextReconcile(ctx, pending, nil)
	}
	if u := receipt.Usage; u != nil {
		if (receipt.UsageSource != "actual" && receipt.UsageSource != "partial") || u.PromptTokens < 0 || u.CompletionTokens < 0 ||
			u.CacheCreationTokens < 0 || u.CachedTokens < 0 || u.CachedTokens+u.CacheCreationTokens > u.PromptTokens ||
			(u.PromptTokens == 0 && u.CompletionTokens == 0) {
			return t.scheduleNextReconcile(ctx, pending, errors.New("incomplete billing receipt usage"))
		}
		return commit(OpenAIUsage{
			InputTokens: int(u.PromptTokens), OutputTokens: int(u.CompletionTokens),
			CacheReadInputTokens: int(u.CachedTokens), CacheCreationInputTokens: int(u.CacheCreationTokens),
		}, receipt.UsageSource)
	}
	if receipt.UsageSource != "none" || (receipt.Status != "canceled" && receipt.Status != "failed") {
		return t.scheduleNextReconcile(ctx, pending, nil)
	}
	if pending.Reason != "client_disconnect_without_usage" {
		return ReconcileOutcomeClosedUnbilled, t.pendingStore.Delete(ctx, followClientPendingKeyPrefix+txID)
	}
	outcome, riskTriggered, err := t.HandleConfirmedDisconnectWithoutUsage(ctx, pending.InFlight, settle)
	if err != nil {
		return t.scheduleNextReconcile(ctx, pending, err)
	}
	if riskTriggered {
		logger.L().Warn("follow-client-protocol high-output disconnect risk threshold reached",
			zap.Int64("source_api_key_id", pending.InFlight.SourceAPIKeyID),
			zap.String("transaction_id", txID),
			zap.Int64("observed_output_bytes", pending.InFlight.ObservedOutputBytes),
		)
	}
	return outcome, err
}

func (t *FollowClientSettlementTracker) scheduleNextReconcile(
	ctx context.Context,
	pending *PendingReconciliationRecord,
	cause error,
) (ReconcileOutcome, error) {
	now := t.now()
	pending.Attempts++
	outcome, ttl := ReconcileOutcomeBackoffRetry, 24*time.Hour
	if now.Sub(pending.CreatedAt) >= t.reconcileMaxAge {
		pending.ManualReviewRequired = true
		outcome, ttl = ReconcileOutcomeManualReview, 7*24*time.Hour
	} else {
		backoff := defaultFollowClientReconcileBase * (1 << min(pending.Attempts-1, 5))
		pending.NextCheckAt = now.Add(min(backoff, defaultFollowClientReconcileMax))
	}
	data, err := json.Marshal(pending)
	if err == nil {
		err = t.pendingStore.Set(ctx, followClientPendingKeyPrefix+pending.InFlight.TransactionID, data, ttl)
	}
	if err != nil {
		return ReconcileOutcomeBackoffRetry, errors.Join(cause, err)
	}
	return outcome, cause
}

func observeStreamOutputText(payload string, bytesAcc, runesAcc *int64) {
	if payload == "" || bytesAcc == nil || runesAcc == nil {
		return
	}
	*bytesAcc += int64(len(payload))
	*runesAcc += int64(utf8.RuneCountInString(payload))
}
