package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newFollowClientProtocolTestAccount(baseURL string, enabled bool) *Account {
	extra := map[string]any{}
	if enabled {
		extra[OpenAIFollowClientProtocolExtraKey] = true
	}
	return &Account{
		ID:       9101,
		Name:     "aggregate-openai-test",
		Platform: PlatformOpenAI,
		Type:     AccountTypeAPIKey,
		Status:   StatusActive,
		Credentials: map[string]any{
			"api_key":  "upstream-internal-key",
			"base_url": baseURL,
		},
		Extra: extra,
	}
}

func newFollowClientProtocolTestService(t *testing.T, rateLimitSvc *RateLimitService) *OpenAIGatewayService {
	t.Helper()
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Security.URLAllowlist.AllowPrivateHosts = true
	pricingSvc := newTestPricingServiceWithModels(map[string]*LiteLLMModelPricing{
		"test-model":     {InputCostPerToken: 1.0 / 1e6, OutputCostPerToken: 2.0 / 1e6},
		"standard-model": {InputCostPerToken: 1.0 / 1e6, OutputCostPerToken: 2.0 / 1e6},
	})
	billingSvc := NewBillingService(cfg, pricingSvc)
	return &OpenAIGatewayService{
		cfg:                    cfg,
		httpUpstream:           &plainHTTPUpstream{client: http.DefaultClient},
		rateLimitService:       rateLimitSvc,
		billingService:         billingSvc,
		resolver:               NewModelPricingResolver(nil, billingSvc),
		followClientSettlement: NewFollowClientSettlementTracker(FollowClientSettlementOptions{}),
		followClientCatalog:    NewFollowClientCatalogSync(nil),
	}
}

type plainHTTPUpstream struct {
	client *http.Client
}

func (p *plainHTTPUpstream) Do(req *http.Request, _ string, _ int64, _ int) (*http.Response, error) {
	return p.client.Do(req)
}

func (p *plainHTTPUpstream) DoWithTLS(req *http.Request, _ string, _ int64, _ int, _ *tlsfingerprint.Profile) (*http.Response, error) {
	return p.client.Do(req)
}

func TestAccount_IsOpenAIFollowClientProtocolEnabled(t *testing.T) {
	apiKeyAcc := newFollowClientProtocolTestAccount("http://127.0.0.1:8080", true)
	require.True(t, apiKeyAcc.IsOpenAIFollowClientProtocolEnabled())
	require.Equal(t, APIProtocolChatCompletions, resolveUpstreamProtocol(apiKeyAcc, APIProtocolChatCompletions, "gpt-test", nil))
	require.Equal(t, APIProtocolResponses, resolveUpstreamProtocol(apiKeyAcc, APIProtocolResponses, "gpt-test", nil))

	// Even when probe says responses_supported=false or responses_mode=force_chat_completions,
	// follow-client-protocol still follows the inbound protocol and remains eligible for Responses capability.
	apiKeyAcc.Extra["openai_responses_supported"] = false
	apiKeyAcc.Extra["openai_responses_mode"] = "force_chat_completions"
	require.Equal(t, APIProtocolResponses, resolveUpstreamProtocol(apiKeyAcc, APIProtocolResponses, "gpt-test", nil))
	require.Equal(t, APIProtocolChatCompletions, resolveUpstreamProtocol(apiKeyAcc, APIProtocolChatCompletions, "gpt-test", nil))
	require.True(t, apiKeyAcc.SupportsOpenAIEndpointCapability(OpenAIEndpointCapabilityResponses))

	// Disabled or non-APIKey accounts must return false.
	disabledAcc := newFollowClientProtocolTestAccount("http://127.0.0.1:8080", false)
	require.False(t, disabledAcc.IsOpenAIFollowClientProtocolEnabled())

	oauthAcc := &Account{
		Platform: PlatformOpenAI,
		Type:     AccountTypeOAuth,
		Extra:    map[string]any{OpenAIFollowClientProtocolExtraKey: true},
	}
	require.False(t, oauthAcc.IsOpenAIFollowClientProtocolEnabled())
}

func TestFollowClientProtocol_ChatCompletions_PreservesUnknownParamsAndIsolatesSession(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var gotPath string
	var gotHeaders http.Header
	var gotBody []byte

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)

		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Request-Id", "up-chat-1")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":12,"completion_tokens":4,"total_tokens":16}}`))
	}))
	defer upstream.Close()

	svc := newFollowClientProtocolTestService(t, nil)
	account := newFollowClientProtocolTestAccount(upstream.URL, true)

	t.Run("non-stream preserves unknown params without injecting stream_options", func(t *testing.T) {
		rawBody := []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}],"logprobs":true,"top_logprobs":3,"x_custom_param":{"nested":"keep-me","arr":[1,2]},"prompt_cache_key":"raw-cache-1"}`)

		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawBody))
		c.Request.Header.Set("Content-Type", "application/json")
		c.Request.Header.Set("Conversation-Id", "conv-shared")
		c.Request.Header.Set("Session-Id", "sess-shared")
		c.Request.Header.Set("Thread-Id", "thread-shared")
		c.Request.Header.Set("X-Codex-Window-Id", "win-shared")
		c.Request.Header.Set("AH-Trace-Id", "spoofed-trace")
		c.Request.Header.Set("AH-Thread-Id", "spoofed-thread")
		c.Set("api_key", &APIKey{ID: 42})

		res, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, rawBody, "", "")
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Equal(t, "/v1/chat/completions", gotPath)
		require.Equal(t, "Bearer upstream-internal-key", gotHeaders.Get("Authorization"))

		// Unknown params preserved verbatim, stream_options NOT added on non-stream.
		require.True(t, gjson.GetBytes(gotBody, "logprobs").Bool())
		require.EqualValues(t, 3, gjson.GetBytes(gotBody, "top_logprobs").Int())
		require.Equal(t, "keep-me", gjson.GetBytes(gotBody, "x_custom_param.nested").String())
		require.False(t, gjson.GetBytes(gotBody, "stream_options").Exists())

		// prompt_cache_key replaced with source-key-hashed 32-char value.
		expectedCacheKey := hashFollowClientProtocolIdentifier(42, "raw-cache-1")
		require.Len(t, expectedCacheKey, 32)
		require.Equal(t, expectedCacheKey, gjson.GetBytes(gotBody, "prompt_cache_key").String())

		// AH-Trace-Id and AH-Thread-Id isolated by source key; spoofed values replaced.
		require.Equal(t, hashFollowClientProtocolIdentifier(42, "sess-shared"), gotHeaders.Get("AH-Trace-Id"))
		require.Equal(t, hashFollowClientProtocolIdentifier(42, "thread-shared"), gotHeaders.Get("AH-Thread-Id"))

		// Chat path must NOT send Session-Id or X-Codex-Window-Id to upstream.
		require.Empty(t, gotHeaders.Get("Session-Id"))
		require.Empty(t, gotHeaders.Get("Session_id"))
		require.Empty(t, gotHeaders.Get("X-Codex-Window-Id"))
		require.Empty(t, gotHeaders.Get("Conversation-Id"))

		// Usage extracted properly.
		require.Equal(t, 12, res.Usage.InputTokens)
		require.Equal(t, 4, res.Usage.OutputTokens)
	})

	t.Run("different source key produces isolated hash and stateless request stays empty", func(t *testing.T) {
		rawBody := []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}],"prompt_cache_key":"raw-cache-1"}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawBody))
		c.Request.Header.Set("Conversation-Id", "conv-shared")
		c.Set("api_key", &APIKey{ID: 99})

		_, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, rawBody, "", "")
		require.NoError(t, err)
		require.NotEqual(t, hashFollowClientProtocolIdentifier(42, "raw-cache-1"), gjson.GetBytes(gotBody, "prompt_cache_key").String())
		require.Equal(t, hashFollowClientProtocolIdentifier(99, "raw-cache-1"), gjson.GetBytes(gotBody, "prompt_cache_key").String())
		require.Equal(t, hashFollowClientProtocolIdentifier(99, "conv-shared"), gotHeaders.Get("AH-Trace-Id"))

		// Stateless request (no session/conversation/thread/cache key): headers stay empty, prompt_cache_key not added.
		statelessBody := []byte(`{"model":"test-model","messages":[{"role":"user","content":"stateless"}]}`)
		rec2 := httptest.NewRecorder()
		c2, _ := gin.CreateTestContext(rec2)
		c2.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(statelessBody))
		c2.Set("api_key", &APIKey{ID: 99})

		_, err = svc.ForwardAsChatCompletions(c2.Request.Context(), c2, account, statelessBody, "", "")
		require.NoError(t, err)
		require.Empty(t, gotHeaders.Get("AH-Trace-Id"))
		require.Empty(t, gotHeaders.Get("AH-Thread-Id"))
		require.False(t, gjson.GetBytes(gotBody, "prompt_cache_key").Exists())
	})
}

func TestFollowClientProtocol_ChatCompletions_StreamInjectsIncludeUsageOnly(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var gotBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-s1\",\"object\":\"chat.completion.chunk\",\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hello\"}}]}\n\n"))
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-s1\",\"object\":\"chat.completion.chunk\",\"model\":\"test-model\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5,\"total_tokens\":15}}\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer upstream.Close()

	svc := newFollowClientProtocolTestService(t, nil)
	account := newFollowClientProtocolTestAccount(upstream.URL, true)

	rawBody := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"hi"}],"future_vendor_flag":"v1"}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawBody))
	c.Set("api_key", &APIKey{ID: 7})

	res, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, rawBody, "", "")
	require.NoError(t, err)
	require.NotNil(t, res)
	require.True(t, gjson.GetBytes(gotBody, "stream_options.include_usage").Bool())
	require.Equal(t, "v1", gjson.GetBytes(gotBody, "future_vendor_flag").String())
	require.Equal(t, 10, res.Usage.InputTokens)
	require.Equal(t, 5, res.Usage.OutputTokens)
	require.Contains(t, rec.Body.String(), `"content":"hello"`)
}

func TestFollowClientProtocol_Responses_PreservesUnknownParamsAndForwardsIsolatedSessionHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var gotPath string
	var gotHeaders http.Header
	var gotBody []byte

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotHeaders = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)

		if gjson.GetBytes(gotBody, "stream").Bool() {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"resp_stream_1\",\"status\":\"in_progress\"}}\n\n"))
			_, _ = w.Write([]byte("event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"hi\"}\n\n"))
			_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_stream_1\",\"status\":\"completed\",\"usage\":{\"input_tokens\":20,\"output_tokens\":6,\"total_tokens\":26}}}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"resp_sync_1","object":"response","status":"completed","model":"test-model","output":[],"usage":{"input_tokens":18,"output_tokens":7,"total_tokens":25}}`))
	}))
	defer upstream.Close()

	svc := newFollowClientProtocolTestService(t, nil)
	account := newFollowClientProtocolTestAccount(upstream.URL, true)

	t.Run("non-stream responses keeps unknown fields and isolates session headers", func(t *testing.T) {
		rawBody := []byte(`{"model":"test-model","input":"hello","store":false,"parallel_tool_calls":true,"custom_unknown_option":{"mode":"raw"},"prompt_cache_key":"pc-resp-1"}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(rawBody))
		c.Request.Header.Set("Session-Id", "resp-sess-1")
		c.Request.Header.Set("X-Codex-Window-Id", "resp-win-1")
		c.Request.Header.Set("Thread-Id", "resp-thread-1")
		c.Set("api_key", &APIKey{ID: 108})

		res, err := svc.Forward(c.Request.Context(), c, account, rawBody)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, "/v1/responses", gotPath)

		// Unknown params & fields direct-provider normalizers usually touch are preserved untouched.
		require.Equal(t, "raw", gjson.GetBytes(gotBody, "custom_unknown_option.mode").String())
		require.True(t, gjson.GetBytes(gotBody, "parallel_tool_calls").Bool())
		require.False(t, gjson.GetBytes(gotBody, "store").Bool())
		require.Equal(t, hashFollowClientProtocolIdentifier(108, "pc-resp-1"), gjson.GetBytes(gotBody, "prompt_cache_key").String())

		// Isolated headers present on Responses path.
		require.Equal(t, hashFollowClientProtocolIdentifier(108, "resp-sess-1"), gotHeaders.Get("AH-Trace-Id"))
		require.Equal(t, hashFollowClientProtocolIdentifier(108, "resp-thread-1"), gotHeaders.Get("AH-Thread-Id"))
		require.Equal(t, hashFollowClientProtocolIdentifier(108, "resp-sess-1"), gotHeaders.Get("Session-Id"))
		require.Equal(t, hashFollowClientProtocolIdentifier(108, "resp-win-1"), gotHeaders.Get("X-Codex-Window-Id"))
		require.Empty(t, gotHeaders.Get("Session_id"))

		require.Equal(t, "resp_sync_1", res.ResponseID)
		require.Equal(t, 18, res.Usage.InputTokens)
		require.Equal(t, 7, res.Usage.OutputTokens)
	})

	t.Run("stream responses extracts usage and leaves headers empty when stateless", func(t *testing.T) {
		rawBody := []byte(`{"model":"test-model","stream":true,"input":"hello","extra_flag":123}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(rawBody))
		c.Set("api_key", &APIKey{ID: 108})

		res, err := svc.Forward(c.Request.Context(), c, account, rawBody)
		require.NoError(t, err)
		require.NotNil(t, res)
		require.Equal(t, "/v1/responses", gotPath)
		require.EqualValues(t, 123, gjson.GetBytes(gotBody, "extra_flag").Int())
		require.Empty(t, gotHeaders.Get("AH-Trace-Id"))
		require.Empty(t, gotHeaders.Get("Session-Id"))
		require.Empty(t, gotHeaders.Get("X-Codex-Window-Id"))
		require.Equal(t, "resp_stream_1", res.ResponseID)
		require.Equal(t, 20, res.Usage.InputTokens)
		require.Equal(t, 6, res.Usage.OutputTokens)
	})
}

func TestFollowClientProtocol_429And5xxNeverCooldownOrRetry_Only401And403TriggerAuthHandling(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var statusToReturn atomic.Int32
	var bodyToReturn atomic.Value
	bodyToReturn.Store(`{"error":{"type":"rate_limit_error","message":"model overloaded"}}`)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(int(statusToReturn.Load()))
		body, ok := bodyToReturn.Load().(string)
		if !ok {
			t.Error("expected a string response body")
			return
		}
		_, _ = w.Write([]byte(body))
	}))
	defer upstream.Close()

	accountRepo := &recordingAccountRepo{}
	rateLimitSvc := NewRateLimitService(accountRepo, nil, &config.Config{}, nil, nil)
	svc := newFollowClientProtocolTestService(t, rateLimitSvc)
	account := newFollowClientProtocolTestAccount(upstream.URL, true)

	for _, status := range []int{http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable} {
		t.Run("chat_"+http.StatusText(status), func(t *testing.T) {
			statusToReturn.Store(int32(status))
			bodyToReturn.Store(`{"error":{"type":"upstream_error","message":"single model busy"}}`)

			rawBody := []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawBody))
			c.Set("api_key", &APIKey{ID: 1})

			_, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, rawBody, "", "")
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.False(t, errors.As(err, &failoverErr), "must not return UpstreamFailoverError for duplicate retry")
			require.Equal(t, status, rec.Code)
			require.Contains(t, rec.Body.String(), "single model busy")
			require.Zero(t, accountRepo.rateLimitCalls.Load(), "must not cooldown aggregate account on single-model 429/5xx")
			require.Zero(t, accountRepo.errorCalls.Load(), "must not disable aggregate account on single-model 429/5xx")
			require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
		})

		t.Run("responses_"+http.StatusText(status), func(t *testing.T) {
			statusToReturn.Store(int32(status))
			bodyToReturn.Store(`{"error":{"type":"upstream_error","message":"single model busy"}}`)

			rawBody := []byte(`{"model":"test-model","input":"hi"}`)
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(rawBody))
			c.Set("api_key", &APIKey{ID: 1})

			_, err := svc.Forward(c.Request.Context(), c, account, rawBody)
			require.Error(t, err)
			var failoverErr *UpstreamFailoverError
			require.False(t, errors.As(err, &failoverErr), "must not return UpstreamFailoverError for duplicate retry")
			require.Equal(t, status, rec.Code)
			require.Zero(t, accountRepo.rateLimitCalls.Load())
			require.Zero(t, accountRepo.errorCalls.Load())
			require.False(t, svc.isOpenAIAccountRuntimeBlocked(account))
		})
	}

	t.Run("internal auth 401 triggers account error handling and sanitizes downstream status to 502", func(t *testing.T) {
		statusToReturn.Store(http.StatusUnauthorized)
		bodyToReturn.Store(`{"error":{"type":"authentication_error","message":"invalid internal api key"}}`)

		rawBody := []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}]}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawBody))
		c.Set("api_key", &APIKey{ID: 1})

		_, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, rawBody, "", "")
		require.Error(t, err)
		require.Equal(t, http.StatusBadGateway, rec.Code)
		require.NotContains(t, rec.Body.String(), "invalid internal api key")
		require.GreaterOrEqual(t, accountRepo.errorCalls.Load(), int32(1), "401 internal auth failure must trigger account auth error handling")
	})
}

func TestFollowClientProtocol_ToggleOffRestoresStandardBehavior(t *testing.T) {
	gin.SetMode(gin.TestMode)

	var gotPath string
	var gotBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		if strings.HasSuffix(r.URL.Path, "/responses") {
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"model\":\"test-model\",\"output\":[{\"type\":\"message\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"ok\"}]}],\"usage\":{\"input_tokens\":5,\"output_tokens\":2,\"total_tokens\":7}}}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"id":"chatcmpl-1","object":"chat.completion","model":"test-model","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":5,"completion_tokens":2,"total_tokens":7}}`))
	}))
	defer upstream.Close()

	svc := newFollowClientProtocolTestService(t, nil)
	account := newFollowClientProtocolTestAccount(upstream.URL, false)
	rawBody := []byte(`{"model":"test-model","messages":[{"role":"user","content":"hi"}],"x_custom_unknown":"dropped-when-off"}`)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawBody))
	c.Set("api_key", &APIKey{ID: 1})

	_, err := svc.ForwardAsChatCompletions(c.Request.Context(), c, account, rawBody, "", "")
	require.NoError(t, err)
	// Standard default OpenAI APIKey converts Chat Completions to /v1/responses and drops unknown fields.
	require.Equal(t, "/v1/responses", gotPath)
	require.False(t, gjson.GetBytes(gotBody, "x_custom_unknown").Exists())
}

func TestFollowClientProtocol_ClientDisconnectCancelsUpstreamImmediately(t *testing.T) {
	gin.SetMode(gin.TestMode)

	upstreamStarted := make(chan struct{})
	upstreamCanceled := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher, _ := w.(http.Flusher)
		_, _ = w.Write([]byte("data: {\"id\":\"chatcmpl-c1\",\"object\":\"chat.completion.chunk\",\"model\":\"test-model\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"first\"}}]}\n\n"))
		if flusher != nil {
			flusher.Flush()
		}
		close(upstreamStarted)
		<-r.Context().Done()
		close(upstreamCanceled)
	}))
	defer upstream.Close()

	svc := newFollowClientProtocolTestService(t, nil)
	account := newFollowClientProtocolTestAccount(upstream.URL, true)

	reqCtx, cancel := context.WithCancel(context.Background())
	defer cancel()

	rawBody := []byte(`{"model":"test-model","stream":true,"messages":[{"role":"user","content":"long"}]}`)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(rawBody)).WithContext(reqCtx)
	c.Set("api_key", &APIKey{ID: 55})

	done := make(chan error, 1)
	go func() {
		_, err := svc.ForwardAsChatCompletions(reqCtx, c, account, rawBody, "", "")
		done <- err
	}()

	<-upstreamStarted
	cancel()

	select {
	case <-upstreamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream request was not canceled promptly after client disconnect")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("forward did not exit after client disconnect")
	}
}

type recordingAccountRepo struct {
	AccountRepository
	rateLimitCalls atomic.Int32
	errorCalls     atomic.Int32
}

func (r *recordingAccountRepo) SetRateLimited(_ context.Context, _ int64, _ time.Time) error {
	r.rateLimitCalls.Add(1)
	return nil
}

func (r *recordingAccountRepo) SetError(_ context.Context, _ int64, _ string) error {
	r.errorCalls.Add(1)
	return nil
}

func (r *recordingAccountRepo) SetTempUnschedulable(_ context.Context, _ int64, _ time.Time, _ string) error {
	r.rateLimitCalls.Add(1)
	return nil
}

func (r *recordingAccountRepo) ClearRateLimit(_ context.Context, _ int64) error { return nil }
func (r *recordingAccountRepo) ClearTempUnschedulable(_ context.Context, _ int64) error {
	return nil
}
