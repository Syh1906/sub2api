package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"
)

// 分隔符不在自定义 API Key 的允许字符内。
const temporaryKeyPrefix = "sk-tmp."
const temporaryKeyLifetime = 15 * time.Minute

type TemporaryKeyBinding struct {
	Fusion         bool `json:",omitempty"`
	UserID         int64
	KeyID          int64
	SessionID      string
	SessionVersion int64
}

type TemporaryKey struct {
	Credential string    `json:"credential"`
	ExpiresAt  time.Time `json:"expires_at"`
}

type temporaryKeyStore interface {
	StoreTemporaryKey(context.Context, string, TemporaryKeyBinding, time.Duration) error
	ReadTemporaryKey(context.Context, string) (*TemporaryKeyBinding, error)
}

type ownedKeyReader interface {
	GetOwnedKeyForAuth(context.Context, int64, int64) (*APIKey, error)
}

type fusionKeyReader interface {
	IsFusionKeyID(context.Context, int64, int64) (bool, error)
}

func IsTemporaryKey(key string) bool { return strings.HasPrefix(key, temporaryKeyPrefix) }

func (s *APIKeyService) ownedKey(ctx context.Context, userID, keyID int64) (*APIKey, error) {
	reader, ok := s.apiKeyRepo.(ownedKeyReader)
	if !ok {
		return nil, ErrAPIKeyAuthOverloaded
	}
	key, err := reader.GetOwnedKeyForAuth(ctx, userID, keyID)
	if err != nil {
		return nil, err
	}
	if key.User == nil {
		return nil, ErrAPIKeyNotFound
	}
	// 与网页登录使用同一有效版本，改密和换绑邮箱也会撤销临时凭证。
	normalizeLoadedUserTokenVersion(key.User)
	key.User.PasswordHash = ""
	return key, nil
}

func (s *APIKeyService) IssueTemporaryKey(ctx context.Context, binding TemporaryKeyBinding) (*TemporaryKey, error) {
	store, ok := s.cache.(temporaryKeyStore)
	if !ok {
		return nil, ErrAPIKeyAuthOverloaded
	}
	if binding.SessionID == "" {
		return nil, ErrTokenRevoked
	}
	key, err := s.ownedKey(ctx, binding.UserID, binding.KeyID)
	if err != nil {
		return nil, err
	}
	if key.User.TokenVersion != binding.SessionVersion {
		return nil, ErrTokenRevoked
	}
	if !key.IsActive() {
		return nil, ErrAPIKeyNotFound
	}
	if key.IsQuotaExhausted() {
		return nil, ErrAPIKeyQuotaExhausted
	}
	ttl := temporaryKeyLifetime
	if key.ExpiresAt != nil {
		ttl = min(ttl, time.Until(*key.ExpiresAt))
	}
	if ttl < time.Millisecond {
		return nil, ErrAPIKeyExpired
	}
	if key.GroupID == nil {
		reader, ok := s.apiKeyRepo.(fusionKeyReader)
		if !ok {
			return nil, ErrAPIKeyAuthOverloaded
		}
		binding.Fusion, err = reader.IsFusionKeyID(ctx, binding.UserID, binding.KeyID)
		if err != nil {
			return nil, err
		}
	}
	var buf [32]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return nil, err
	}
	token := temporaryKeyPrefix + hex.EncodeToString(buf[:])
	expires := time.Now().Add(ttl)
	if err := store.StoreTemporaryKey(ctx, s.authCacheKey(token), binding, ttl); err != nil {
		return nil, err
	}
	return &TemporaryKey{Credential: token, ExpiresAt: expires}, nil
}

// 每次请求重新核对会话和原 Key，临时凭证不进入长期 Key 的认证缓存。
func (s *APIKeyService) resolveTemporaryKey(ctx context.Context, token string) (*APIKey, error) {
	if len(token) != len(temporaryKeyPrefix)+64 {
		return nil, ErrAPIKeyNotFound
	}
	store, ok := s.cache.(temporaryKeyStore)
	if !ok {
		return nil, ErrAPIKeyAuthOverloaded
	}
	binding, err := store.ReadTemporaryKey(ctx, s.authCacheKey(token))
	if err != nil {
		return nil, err
	}
	key, err := s.ownedKey(ctx, binding.UserID, binding.KeyID)
	if err != nil {
		return nil, err
	}
	if key.User.TokenVersion != binding.SessionVersion {
		return nil, ErrAPIKeyNotFound
	}
	key.fusion = binding.Fusion
	key.Key = token
	s.compileAPIKeyIPRules(key)
	return key, nil
}
