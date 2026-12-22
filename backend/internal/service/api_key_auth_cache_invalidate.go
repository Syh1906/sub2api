package service

import (
	"context"
	"log/slog"
)

// 临时凭证和融合 Key 的计费记录属于来源 Key，按来源编号清理认证缓存。
func (s *APIKeyService) invalidateExhaustedKey(ctx context.Context, key *APIKey) {
	if !IsTemporaryKey(key.Key) && !key.IsFusion() {
		s.InvalidateAuthCacheByKey(ctx, key.Key)
		return
	}
	original, owner, err := s.apiKeyRepo.GetKeyAndOwnerID(ctx, key.ID)
	if err != nil || owner != key.UserID {
		slog.Warn("cannot resolve exhausted API key for cache invalidation", "key_id", key.ID, "error", err)
		return
	}
	s.InvalidateAuthCacheByKey(ctx, original)
}

// InvalidateAuthCacheByKey 清除指定 API Key 的认证缓存
func (s *APIKeyService) InvalidateAuthCacheByKey(ctx context.Context, key string) {
	if key == "" {
		return
	}
	cacheKey := s.authCacheKey(key)
	s.deleteAuthCache(ctx, cacheKey)
}

// InvalidateAuthCacheByUserID 清除用户相关的 API Key 认证缓存
func (s *APIKeyService) InvalidateAuthCacheByUserID(ctx context.Context, userID int64) {
	if userID <= 0 {
		return
	}
	keys, err := s.apiKeyRepo.ListKeysByUserID(ctx, userID)
	if err != nil {
		return
	}
	s.deleteAuthCacheByKeys(ctx, keys)
}

// InvalidateAuthCacheByGroupID 清除分组相关的 API Key 认证缓存
func (s *APIKeyService) InvalidateAuthCacheByGroupID(ctx context.Context, groupID int64) {
	if groupID <= 0 {
		return
	}
	keys, err := s.apiKeyRepo.ListKeysByGroupID(ctx, groupID)
	if err != nil {
		return
	}
	s.deleteAuthCacheByKeys(ctx, keys)
}

func (s *APIKeyService) deleteAuthCacheByKeys(ctx context.Context, keys []string) {
	if len(keys) == 0 {
		return
	}
	for _, key := range keys {
		if key == "" {
			continue
		}
		s.deleteAuthCache(ctx, s.authCacheKey(key))
	}
}
