package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"go.uber.org/zap"
)

const (
	followClientReconcileInterval   = 15 * time.Second
	followClientCatalogSyncInterval = 60 * time.Second
)

// FollowClientCatalogProvider 抽象分组级跟随客户端协议可售目录读取能力，
// 供模型广场、融合 Key 目录与客户端模型列表共享同一份已同步快照。
type FollowClientCatalogProvider interface {
	FollowClientCatalogSellableModels(ctx context.Context, group *Group) ([]UpstreamDeliverableModel, bool)
}

var _ FollowClientCatalogProvider = (*OpenAIGatewayService)(nil)

// StartFollowClientBackgroundWorkers 启动跟随客户端协议聚合链路的后台恢复、退避补查与定时目录同步。
// 进程重启后先执行一次在途恢复，再按固定间隔推进待核对队列和聚合目录快照。
func (s *OpenAIGatewayService) StartFollowClientBackgroundWorkers(ctx context.Context) {
	if s == nil {
		return
	}
	s.followClientWorkerMu.Lock()
	if s.followClientWorkerStop != nil {
		s.followClientWorkerMu.Unlock()
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	workerCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	s.followClientWorkerStop = cancel
	s.followClientWorkerDone = done
	s.followClientWorkerMu.Unlock()

	// 首次接收流量前先登记聚合组。远程目录拉取较慢时，补查仍可独立运行。
	var initial []Account
	if s.followClientCatalog != nil && s.accountRepo != nil {
		accounts, err := s.accountRepo.ListSchedulableByPlatform(workerCtx, PlatformOpenAI)
		if err != nil {
			logger.L().Warn("load initial catalog groups", zap.Error(err))
		} else {
			initial = accounts
			s.followClientCatalog.prepareGroups(initial)
		}
	}
	catalogDone := make(chan struct{})
	go func() {
		defer close(catalogDone)
		if s.followClientCatalog == nil {
			return
		}
		if initial != nil {
			s.followClientCatalog.refresh(workerCtx, initial)
		}
		initial = nil
		ticker := time.NewTicker(followClientCatalogSyncInterval)
		defer ticker.Stop()
		for {
			select {
			case <-workerCtx.Done():
				return
			case <-ticker.C:
				s.syncFollowClientCatalogOnce(workerCtx)
			}
		}
	}()
	go func() {
		defer close(done)
		defer func() { <-catalogDone }()
		ticker := time.NewTicker(followClientReconcileInterval)
		defer ticker.Stop()
		recovering := s.followClientSettlement != nil
		for {
			if recovering {
				_, err := s.followClientSettlement.RecoverOrphanedInFlight(workerCtx)
				recovering = err != nil
				if err != nil {
					logger.L().Warn("recover in-flight transactions", zap.Error(err))
				}
			}
			s.reconcileDueFollowClientPending(workerCtx)
			select {
			case <-workerCtx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
}

// StopFollowClientBackgroundWorkers 停止跟随客户端协议的后台补查与目录同步 worker。
func (s *OpenAIGatewayService) StopFollowClientBackgroundWorkers() {
	if s == nil {
		return
	}
	s.followClientWorkerMu.Lock()
	cancel := s.followClientWorkerStop
	done := s.followClientWorkerDone
	s.followClientWorkerStop = nil
	s.followClientWorkerDone = nil
	s.followClientWorkerMu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-time.After(3 * time.Second):
		}
	}
}

func (s *OpenAIGatewayService) reconcileDueFollowClientPending(ctx context.Context) {
	if s == nil || s.followClientSettlement == nil || s.accountRepo == nil {
		return
	}
	if err := s.followClientSettlement.retryPendingWrites(ctx); err != nil {
		logger.L().Warn("retry pending billing records", zap.Error(err))
	}
	pendingList, err := s.followClientSettlement.ListPending(ctx)
	if err != nil {
		logger.L().Warn("follow-client-protocol list pending reconciliation failed", zap.Error(err))
		return
	}
	now := s.followClientSettlement.now()
	for _, item := range pendingList {
		if ctx.Err() != nil {
			return
		}
		if item.ManualReviewRequired || now.Before(item.NextCheckAt) {
			continue
		}
		account, accErr := s.accountRepo.GetByID(ctx, item.InFlight.AccountID)
		if accErr != nil || account == nil {
			if accErr == nil {
				accErr = fmt.Errorf("missing upstream account %d", item.InFlight.AccountID)
			}
			_, err := s.followClientSettlement.scheduleNextReconcile(ctx, &item, accErr)
			logger.L().Warn("reconciliation account unavailable", zap.Error(err))
			continue
		}
		internalKey := strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
		if item.InFlight.ConfirmedUsage == nil && (internalKey == "" || account.GetOpenAIBaseURL() != item.InFlight.UpstreamBaseURL) {
			_, err := s.followClientSettlement.scheduleNextReconcile(ctx, &item, errors.New("original receipt endpoint unavailable"))
			logger.L().Warn("reconciliation endpoint unavailable", zap.Error(err))
			continue
		}
		proxyURL := ""
		if account.ProxyID != nil && account.Proxy != nil {
			proxyURL = strings.TrimSpace(account.Proxy.URL())
		}
		fetcher := &HTTPUpstreamReceiptFetcher{}
		if item.InFlight.ConfirmedUsage == nil {
			client, clientErr := newFollowClientHTTPClient(proxyURL, 10*time.Second)
			if clientErr != nil {
				_, err := s.followClientSettlement.scheduleNextReconcile(ctx, &item, clientErr)
				logger.L().Warn("reconciliation client unavailable", zap.Error(err))
				continue
			}
			fetcher.Client = client
		}
		if _, err := s.followClientSettlement.ReconcileOnce(ctx, item.InFlight.TransactionID, internalKey, fetcher, s.settleFollowClientReconciledUsage); err != nil {
			logger.L().Warn("reconcile pending transaction", zap.String("transaction_id", item.InFlight.TransactionID), zap.Error(err))
		}
	}
}

func (s *OpenAIGatewayService) settleFollowClientReconciledUsage(
	ctx context.Context,
	rec FollowClientInFlightRecord,
	usage OpenAIUsage,
	_ string,
) error {
	if s.accountRepo == nil || s.userRepo == nil || s.followClientSettlement == nil {
		return errors.New("reconciliation dependencies unavailable")
	}
	account, err := s.accountRepo.GetByID(ctx, rec.AccountID)
	if err != nil {
		return err
	}
	user, err := s.userRepo.GetByID(ctx, rec.UserID)
	if err != nil {
		return err
	}
	b := rec.Billing
	if b.Platform == "" && rec.GroupID != 0 {
		return errors.New("missing original billing group")
	}
	apiKey := &APIKey{ID: rec.SourceAPIKeyID, UserID: rec.UserID, User: user,
		Quota: b.Quota, RateLimit5h: b.RateLimit5h, RateLimit1d: b.RateLimit1d, RateLimit7d: b.RateLimit7d}
	if rec.GroupID > 0 {
		apiKey.GroupID = &rec.GroupID
		apiKey.Group = &Group{ID: rec.GroupID, Platform: b.Platform, SubscriptionType: b.SubscriptionType,
			RateMultiplier: rec.PricingSnapshot.BaseMultiplier, FreeOpenAIFast: b.FreeFast,
			LongContextPricingEnabled: rec.PricingSnapshot.LongContextPricingEnabled}
	}
	var subscription *UserSubscription
	if apiKey.Group != nil && apiKey.Group.IsSubscriptionType() {
		if b.SubscriptionID <= 0 {
			return errors.New("missing original subscription")
		}
		subscription = &UserSubscription{ID: b.SubscriptionID, UserID: rec.UserID, GroupID: rec.GroupID}
	}
	if (apiKey.Quota > 0 || apiKey.HasRateLimits()) && s.followClientSettlement.quotaUpdater == nil {
		return errors.New("API key quota updater unavailable")
	}
	if b.ClientRequestID != nil {
		ctx = context.WithValue(ctx, ctxkey.ClientRequestID, *b.ClientRequestID)
	}
	result := &OpenAIForwardResult{
		RequestID:               rec.TransactionID,
		Model:                   rec.PricingSnapshot.RequestedModel,
		UpstreamModel:           rec.PricingSnapshot.RequestedModel,
		UpstreamEndpoint:        rec.InboundEndpoint,
		Usage:                   usage,
		Stream:                  rec.Stream,
		ServiceTier:             b.ServiceTier,
		ReasoningEffort:         b.ReasoningEffort,
		PricingSnapshot:         &rec.PricingSnapshot,
		followClientTransaction: &rec,
	}
	return s.recordOpenAIUsage(ctx, &OpenAIRecordUsageInput{
		atomicReceipt: true,
		Result:        result, APIKey: apiKey, User: user, Account: account, Subscription: subscription,
		APIKeyService: s.followClientSettlement.quotaUpdater, QuotaPlatform: b.QuotaPlatform,
		InboundEndpoint: rec.InboundEndpoint, UpstreamEndpoint: rec.InboundEndpoint,
		RequestPayloadHash: rec.RequestPayloadHash, PricingAt: rec.PricingSnapshot.PricingAt,
		ChannelUsageFields: ChannelUsageFields{OriginalModel: rec.PricingSnapshot.RequestedModel},
	})
}

func (s *OpenAIGatewayService) syncFollowClientCatalogOnce(ctx context.Context) {
	if s == nil || s.followClientCatalog == nil || s.accountRepo == nil {
		return
	}
	accounts, err := s.accountRepo.ListSchedulableByPlatform(ctx, PlatformOpenAI)
	if err != nil {
		logger.L().Warn("follow-client-protocol catalog sync failed to list OpenAI accounts", zap.Error(err))
		return
	}
	s.followClientCatalog.refresh(ctx, accounts)
}
