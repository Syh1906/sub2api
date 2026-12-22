package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"go.uber.org/zap"
)

var followClientProtocolResponsesAllowedHeaders = map[string]bool{
	"accept":                  true,
	"accept-language":         true,
	"content-type":            true,
	"openai-beta":             true,
	"originator":              true,
	"user-agent":              true,
	"x-codex-beta-features":   true,
	"x-codex-installation-id": true,
	"x-codex-turn-metadata":   true,
	"x-codex-turn-state":      true,
	responsesLiteHeaderKey:    true,
}

var followClientProtocolStrippedSessionHeaders = []string{
	"AH-Trace-Id",
	"AH-Thread-Id",
	"AH-Session-Id",
	BillingTransactionIDHeader,
	"Session-Id",
	"Session_id",
	"Conversation-Id",
	"Conversation_id",
	"Thread-Id",
	"X-Codex-Window-Id",
	"X-Claude-Code-Session-Id",
	"X-Grok-Conv-Id",
}

// hashFollowClientProtocolIdentifier 将来源 Key ID 与客户原始会话或缓存标识
// 混合为稳定、定长（32 位十六进制）的隔离标识，避免明文长前缀超出上游字段限制。
// 原始标识为空时返回空串，绝不将无会话请求强行归入同一会话。
func hashFollowClientProtocolIdentifier(sourceKeyID int64, raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(fmt.Sprintf("k%d:%s", sourceKeyID, raw)))
	return hex.EncodeToString(sum[:16])
}

func firstNonEmptyRequestHeader(headers http.Header, names ...string) string {
	if headers == nil {
		return ""
	}
	for _, name := range names {
		if value := strings.TrimSpace(headers.Get(name)); value != "" {
			return value
		}
	}
	return ""
}

// applyFollowClientProtocolSessionIsolation 对跟随客户端协议的出站请求做来源 Key 级隔离：
//   - 先剥离客户端可能伪造的内部追踪头与未隔离会话头；
//   - 仅当客户端提供了会话/缓存标识时写入 AH-Trace-Id，独立 Thread-Id 同步写入 AH-Thread-Id；
//   - 请求体已有 prompt_cache_key 时用 sjson 局部替换为哈希隔离值，缺失时不主动注入；
//   - 仅 Responses 路径透传隔离后的 Session-Id / X-Codex-Window-Id，Chat 路径不发送这些会话头。
func applyFollowClientProtocolSessionIsolation(
	c *gin.Context,
	body []byte,
	inboundProtocol string,
	outboundHeaders http.Header,
) ([]byte, error) {
	if outboundHeaders != nil {
		for _, header := range followClientProtocolStrippedSessionHeaders {
			outboundHeaders.Del(header)
		}
	}

	var incoming http.Header
	if c != nil && c.Request != nil {
		incoming = c.Request.Header
	}
	sourceKeyID := getAPIKeyIDFromContext(c)

	rawSessionID := firstNonEmptyRequestHeader(incoming, "Session-Id", "Session_id")
	rawConversationID := firstNonEmptyRequestHeader(incoming, "Conversation-Id", "Conversation_id")
	rawClaudeSessionID := firstNonEmptyRequestHeader(incoming, "X-Claude-Code-Session-Id")
	rawWindowID := firstNonEmptyRequestHeader(incoming, "X-Codex-Window-Id")
	rawThreadID := firstNonEmptyRequestHeader(incoming, "Thread-Id")

	promptCacheResult := gjson.GetBytes(body, "prompt_cache_key")
	rawPromptCacheKey := ""
	if promptCacheResult.Exists() && promptCacheResult.Type == gjson.String {
		rawPromptCacheKey = strings.TrimSpace(promptCacheResult.String())
	}

	updatedBody := body
	if rawPromptCacheKey != "" {
		isolatedCacheKey := hashFollowClientProtocolIdentifier(sourceKeyID, rawPromptCacheKey)
		nextBody, err := sjson.SetBytes(updatedBody, "prompt_cache_key", isolatedCacheKey)
		if err != nil {
			return body, fmt.Errorf("isolate prompt_cache_key: %w", err)
		}
		updatedBody = nextBody
	}

	if outboundHeaders == nil {
		return updatedBody, nil
	}

	rawTraceSeed := firstNonEmpty(rawSessionID, rawConversationID, rawClaudeSessionID, rawWindowID, rawPromptCacheKey)
	if rawTraceSeed != "" {
		outboundHeaders.Set("AH-Trace-Id", hashFollowClientProtocolIdentifier(sourceKeyID, rawTraceSeed))
	}
	if rawThreadID != "" {
		outboundHeaders.Set("AH-Thread-Id", hashFollowClientProtocolIdentifier(sourceKeyID, rawThreadID))
	}

	if inboundProtocol == APIProtocolResponses {
		if rawSessionID != "" {
			outboundHeaders.Set("Session-Id", hashFollowClientProtocolIdentifier(sourceKeyID, rawSessionID))
		}
		if rawWindowID != "" {
			outboundHeaders.Set("X-Codex-Window-Id", hashFollowClientProtocolIdentifier(sourceKeyID, rawWindowID))
		}
	}

	return updatedBody, nil
}

func (s *OpenAIGatewayService) forwardFollowClientProtocolChatCompletions(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
	defaultMappedModel string,
) (*OpenAIForwardResult, error) {
	startTime := time.Now()

	originalModel := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	if originalModel == "" {
		writeChatCompletionsError(c, http.StatusBadRequest, "invalid_request_error", "model is required")
		return nil, fmt.Errorf("missing model in request")
	}
	clientStream := gjson.GetBytes(body, "stream").Bool()

	apiKey := getAPIKeyFromContext(c)
	if s.enforceFollowClientAbuseLimit(c, apiKey) {
		return nil, errors.New("source key rate limited due to repeated high-output disconnects")
	}
	pricingAt, ok := openAIPricingAtFromContext(ctx)
	if !ok {
		pricingAt = startTime
	}
	pricingVerdict, gateErr := s.enforceFollowClientProtocolPricingGate(ctx, c, originalModel, apiKey, pricingAt, false)
	if gateErr != nil {
		return nil, gateErr
	}

	// 跟随客户端协议聚合账号不改写对外模型名，由上游聚合网关维护供应商映射。
	billingModel := originalModel
	upstreamModel := originalModel
	SetOpsUpstreamModel(c, upstreamModel)

	upstreamBody := body
	if clientStream {
		var usageErr error
		upstreamBody, usageErr = ensureOpenAIChatStreamUsage(upstreamBody)
		if usageErr != nil {
			return nil, fmt.Errorf("enable stream usage: %w", usageErr)
		}
	}

	token, tokenKind, err := s.getRequestCredential(ctx, c, account)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("account %d missing %s credential", account.ID, tokenKind)
	}

	targetURL, err := s.openAIChatCompletionsTargetURL(account)
	if err != nil {
		return nil, err
	}
	SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")

	headers := make(http.Header)
	headers.Set("Content-Type", "application/json")
	headers.Set("Authorization", "Bearer "+token)
	if clientStream {
		headers.Set("Accept", "text/event-stream")
	} else {
		headers.Set("Accept", "application/json")
	}
	if c != nil && c.Request != nil {
		for key, values := range c.Request.Header {
			if openaiCCRawAllowedHeaders[strings.ToLower(strings.TrimSpace(key))] {
				for _, v := range values {
					headers.Add(key, v)
				}
			}
		}
	}
	if customUA := account.GetOpenAIUserAgent(); customUA != "" {
		headers.Set("User-Agent", customUA)
	}
	account.ApplyHeaderOverrides(headers)

	upstreamBody, err = applyFollowClientProtocolSessionIsolation(c, upstreamBody, APIProtocolChatCompletions, headers)
	if err != nil {
		return nil, err
	}
	// 强制覆盖出站交易编号，丢弃客户端可能伪造的同名头，并在即将发往上游前写入短 TTL 在途记录。
	txID := GenerateBillingTransactionID()
	headers.Set(BillingTransactionIDHeader, txID)
	upstreamCtx, cancelUpstream := context.WithCancel(ctx)
	defer cancelUpstream()

	upstreamReq, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, targetURL, bytes.NewReader(upstreamBody))
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	upstreamReq = upstreamReq.WithContext(WithHTTPUpstreamProfile(upstreamReq.Context(), HTTPUpstreamProfileOpenAI))
	upstreamReq.Header = headers

	inFlightRec, err := s.beginFollowClientProtocolInFlight(ctx, c, account, apiKey, txID, originalModel, "/v1/chat/completions", body, clientStream, pricingAt, pricingVerdict)
	if err != nil {
		writeFollowClientRejection(c, http.StatusServiceUnavailable, "billing_unavailable", "Could not reserve the billing transaction")
		return nil, err
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	upstreamStart := time.Now()
	resp, err := s.doOpenAIUpstream(upstreamReq, proxyURL, account)
	SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(upstreamStart).Milliseconds())
	if err != nil {
		s.moveFollowClientProtocolPending(ctx, inFlightRec, "transport_error")
		return nil, s.handleFollowClientProtocolTransportError(ctx, c, account, err, true)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusRequestTimeout {
			s.moveFollowClientProtocolPending(ctx, inFlightRec, "upstream_outcome_unknown")
		} else {
			s.followClientSettlement.CompleteSettled(ctx, txID)
		}
		return nil, s.handleFollowClientProtocolErrorResponse(ctx, c, account, resp, true)
	}

	reasoningEffort := extractOpenAIReasoningEffortFromBody(upstreamBody, upstreamModel, billingModel, originalModel)
	serviceTier := extractOpenAIServiceTierFromBody(upstreamBody)

	var result *OpenAIForwardResult
	if clientStream {
		result, err = s.streamFollowClientProtocolChat(c, resp, cancelUpstream, account, originalModel, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime, &inFlightRec)
	} else {
		result, err = s.bufferFollowClientProtocolChat(c, resp, account, originalModel, billingModel, upstreamModel, reasoningEffort, serviceTier, startTime)
	}
	snapshotCopy := inFlightRec.PricingSnapshot
	if result != nil {
		result.RequestID = txID
		result.UpstreamEndpoint = "/v1/chat/completions"
		result.PricingSnapshot = &snapshotCopy
	}
	deferred := s.finalizeFollowClientProtocolInFlight(ctx, inFlightRec, result, err)
	if deferred && result != nil {
		result.DeferBillingToReconciler = true
	}
	return result, err
}

func (s *OpenAIGatewayService) forwardFollowClientProtocolResponses(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	body []byte,
) (*OpenAIForwardResult, error) {
	startTime := time.Now()

	beginUpstreamResponseModelObservation(c)
	ClearActualOpenAIUpstreamEndpoint(c)
	SetActualOpenAIUpstreamEndpoint(c, openAIResponsesUpstreamEndpoint)

	reqModel := strings.TrimSpace(gjson.GetBytes(body, "model").String())
	reqStream := gjson.GetBytes(body, "stream").Bool()

	apiKey := getAPIKeyFromContext(c)
	if s.enforceFollowClientAbuseLimit(c, apiKey) {
		return nil, errors.New("source key rate limited due to repeated high-output disconnects")
	}
	imageIntent := IsImageGenerationIntent("/v1/responses", reqModel, body)
	pricingAt, ok := openAIPricingAtFromContext(ctx)
	if !ok {
		pricingAt = startTime
	}
	pricingVerdict, gateErr := s.enforceFollowClientProtocolPricingGate(ctx, c, reqModel, apiKey, pricingAt, imageIntent)
	if gateErr != nil {
		return nil, gateErr
	}
	if imageIntent && !GroupAllowsImageGeneration(apiKeyGroup(apiKey)) {
		MarkOpsClientBusinessLimited(c, OpsClientBusinessLimitedReasonLocalFeatureGate)
		c.JSON(http.StatusForbidden, gin.H{
			"error": gin.H{
				"type":    "permission_error",
				"message": ImageGenerationPermissionMessage(),
			},
		})
		return nil, errors.New("image generation disabled for group")
	}
	imageBillingModel := ""
	imageSizeTier := ""
	imageInputSize := ""
	if imageIntent {
		imageCfg, imageCfgErr := resolveOpenAIResponsesImageBillingConfigDetailedFromBody(body, reqModel)
		if imageCfgErr != nil {
			setOpsUpstreamError(c, http.StatusBadRequest, imageCfgErr.Error(), "")
			c.JSON(http.StatusBadRequest, gin.H{
				"error": gin.H{
					"type":    "invalid_request_error",
					"message": imageCfgErr.Error(),
					"param":   "size",
				},
			})
			return nil, imageCfgErr
		}
		imageBillingModel = imageCfg.Model
		imageSizeTier = imageCfg.SizeTier
		imageInputSize = imageCfg.InputSize
	}

	// 跟随客户端协议聚合账号不改写对外模型名，由上游聚合网关维护供应商映射。
	upstreamModel := reqModel
	upstreamBody := body
	SetOpsUpstreamModel(c, upstreamModel)

	token, tokenKind, err := s.getRequestCredential(ctx, c, account)
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("account %d missing %s credential", account.ID, tokenKind)
	}

	targetURL := openaiPlatformAPIURL
	if baseURL := account.GetOpenAIBaseURL(); baseURL != "" {
		validatedURL, validateErr := s.validateUpstreamBaseURL(baseURL)
		if validateErr != nil {
			return nil, validateErr
		}
		targetURL = buildOpenAIResponsesURLForPlatform(account.Platform, validatedURL)
	}
	targetURL = appendOpenAIResponsesRequestPathSuffix(targetURL, openAIResponsesRequestPathSuffix(c))

	headers := make(http.Header)
	allowTimeoutHeaders := s.isOpenAIPassthroughTimeoutHeadersAllowed()
	if c != nil && c.Request != nil {
		for key, values := range c.Request.Header {
			lower := strings.ToLower(strings.TrimSpace(key))
			if isOpenAIPassthroughTimeoutHeader(lower) {
				if !allowTimeoutHeaders {
					continue
				}
			} else if !followClientProtocolResponsesAllowedHeaders[lower] {
				continue
			}
			for _, v := range values {
				headers.Add(key, v)
			}
		}
	}
	headers.Del("Authorization")
	headers.Del("X-Api-Key")
	headers.Del("X-Goog-Api-Key")
	headers.Set("Authorization", "Bearer "+token)
	if headers.Get("Content-Type") == "" {
		headers.Set("Content-Type", "application/json")
	}
	if isOpenAIResponsesCompactPath(c) {
		headers.Set("Accept", "application/json")
	} else if headers.Get("Accept") == "" {
		if reqStream {
			headers.Set("Accept", "text/event-stream")
		} else {
			headers.Set("Accept", "application/json")
		}
	}
	if customUA := account.GetOpenAIUserAgent(); customUA != "" {
		headers.Set("User-Agent", customUA)
	}
	account.ApplyHeaderOverrides(headers)

	upstreamBody, err = applyFollowClientProtocolSessionIsolation(c, upstreamBody, APIProtocolResponses, headers)
	if err != nil {
		return nil, err
	}
	txID := GenerateBillingTransactionID()
	headers.Set(BillingTransactionIDHeader, txID)
	upstreamCtx, cancelUpstream := context.WithCancel(ctx)
	defer cancelUpstream()

	upstreamReq, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, targetURL, bytes.NewReader(upstreamBody))
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	upstreamReq = upstreamReq.WithContext(WithHTTPUpstreamProfile(upstreamReq.Context(), HTTPUpstreamProfileOpenAI))
	upstreamReq.Header = headers

	inFlightRec, err := s.beginFollowClientProtocolInFlight(ctx, c, account, apiKey, txID, reqModel, openAIResponsesUpstreamEndpoint, body, reqStream, pricingAt, pricingVerdict)
	if err != nil {
		writeFollowClientRejection(c, http.StatusServiceUnavailable, "billing_unavailable", "Could not reserve the billing transaction")
		return nil, err
	}

	if c != nil {
		c.Set("openai_passthrough", true)
	}

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}

	upstreamStart := time.Now()
	resp, err := s.doOpenAIUpstream(upstreamReq, proxyURL, account)
	SetOpsLatencyMs(c, OpsUpstreamLatencyMsKey, time.Since(upstreamStart).Milliseconds())
	if err != nil {
		s.moveFollowClientProtocolPending(ctx, inFlightRec, "transport_error")
		return nil, s.handleFollowClientProtocolTransportError(ctx, c, account, err, false)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode >= 400 {
		if resp.StatusCode >= 500 || resp.StatusCode == http.StatusConflict || resp.StatusCode == http.StatusRequestTimeout {
			s.moveFollowClientProtocolPending(ctx, inFlightRec, "upstream_outcome_unknown")
		} else {
			s.followClientSettlement.CompleteSettled(ctx, txID)
		}
		return nil, s.handleFollowClientProtocolErrorResponse(ctx, c, account, resp, false)
	}

	reasoningEffort := extractOpenAIReasoningEffortFromBody(upstreamBody, upstreamModel)
	serviceTier := extractOpenAIServiceTierFromBody(upstreamBody)

	var (
		usage            OpenAIUsage
		firstTokenMs     *int
		responseID       string
		imageCount       int
		imageOutputSizes []string
		clientDisconnect bool
	)
	snapshotCopy := inFlightRec.PricingSnapshot
	if reqStream || isEventStreamResponse(resp.Header) {
		streamRes, streamErr := s.streamFollowClientProtocolResponses(ctx, c, resp, cancelUpstream, account, reqModel, upstreamModel, startTime, &inFlightRec)
		if streamRes != nil {
			usage = streamRes.usage
			firstTokenMs = streamRes.firstTokenMs
			responseID = streamRes.responseID
			imageCount = streamRes.imageCount
			imageOutputSizes = streamRes.imageOutputSizes
			clientDisconnect = streamRes.clientDisconnected
		}
		if streamErr != nil {
			res := s.buildFollowClientProtocolResponsesResult(c, resp, txID, reqModel, upstreamModel, reasoningEffort, serviceTier, reqStream, clientDisconnect, startTime, usage, firstTokenMs, responseID, imageCount, imageSizeTier, imageInputSize, imageOutputSizes, imageBillingModel)
			res.PricingSnapshot = &snapshotCopy
			deferred := s.finalizeFollowClientProtocolInFlight(ctx, inFlightRec, res, streamErr)
			if deferred {
				res.DeferBillingToReconciler = true
			}
			return res, streamErr
		}
	} else {
		bufRes, bufErr := s.bufferFollowClientProtocolResponses(c, resp, reqModel, upstreamModel)
		if bufErr != nil {
			s.moveFollowClientProtocolPending(ctx, inFlightRec, "read_response_error")
			return nil, bufErr
		}
		usage = bufRes.usage
		responseID = bufRes.responseID
		imageCount = bufRes.imageCount
		imageOutputSizes = bufRes.imageOutputSizes
	}

	s.bindHTTPResponseAccount(ctx, c, account, responseID)
	res := s.buildFollowClientProtocolResponsesResult(c, resp, txID, reqModel, upstreamModel, reasoningEffort, serviceTier, reqStream, clientDisconnect, startTime, usage, firstTokenMs, responseID, imageCount, imageSizeTier, imageInputSize, imageOutputSizes, imageBillingModel)
	res.PricingSnapshot = &snapshotCopy
	deferred := s.finalizeFollowClientProtocolInFlight(ctx, inFlightRec, res, nil)
	if deferred {
		res.DeferBillingToReconciler = true
	}
	return res, nil
}

func (s *OpenAIGatewayService) buildFollowClientProtocolResponsesResult(
	c *gin.Context,
	resp *http.Response,
	txID, reqModel, upstreamModel string,
	reasoningEffort, serviceTier *string,
	reqStream, clientDisconnect bool,
	startTime time.Time,
	usage OpenAIUsage,
	firstTokenMs *int,
	responseID string,
	imageCount int,
	imageSizeTier, imageInputSize string,
	imageOutputSizes []string,
	imageBillingModel string,
) *OpenAIForwardResult {
	forwardResult := &OpenAIForwardResult{
		RequestID:                     txID,
		UpstreamHeaders:               resp.Header,
		ResponseID:                    responseID,
		Usage:                         usage,
		Model:                         reqModel,
		UpstreamModel:                 upstreamModel,
		UpstreamEndpoint:              openAIResponsesUpstreamEndpoint,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
		ReasoningEffort:               reasoningEffort,
		Stream:                        reqStream,
		ClientDisconnect:              clientDisconnect,
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  firstTokenMs,
	}
	if imageCount > 0 {
		forwardResult.ImageCount = imageCount
		forwardResult.ImageSize = imageSizeTier
		forwardResult.ImageInputSize = imageInputSize
		forwardResult.ImageOutputSizes = imageOutputSizes
		forwardResult.BillingModel = imageBillingModel
	}
	return forwardResult
}

func (s *OpenAIGatewayService) handleFollowClientProtocolTransportError(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	err error,
	isChat bool,
) error {
	if isClientCanceledTransportError(ctx, err) || errors.Is(err, context.Canceled) {
		return err
	}
	safeErr := sanitizeUpstreamErrorMessage(err.Error())
	setOpsUpstreamError(c, 0, safeErr, "")
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: 0,
		Passthrough:        true,
		Kind:               "request_error",
		Message:            safeErr,
	})
	if c != nil && !IsResponseCommitted(c) {
		MarkResponseCommitted(c)
		if isChat {
			writeChatCompletionsError(c, http.StatusBadGateway, "api_error", "Upstream gateway unreachable")
		} else {
			writeOpenAIPassthroughErrorEnvelope(c, http.StatusBadGateway, nil, "Upstream gateway unreachable")
		}
	}
	return fmt.Errorf("follow-client-protocol upstream transport error: %w", err)
}

func (s *OpenAIGatewayService) handleFollowClientProtocolErrorResponse(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	resp *http.Response,
	isChat bool,
) error {
	respBody, upstreamMsg := s.readOpenAIUpstreamError(resp)
	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(respBody), maxBytes)
	}
	setOpsUpstreamError(c, resp.StatusCode, upstreamMsg, upstreamDetail)
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:              opsUpstreamProxyID(account),
		ProxyName:            opsUpstreamProxyName(account),
		Platform:             account.Platform,
		AccountID:            account.ID,
		AccountName:          account.Name,
		UpstreamStatusCode:   resp.StatusCode,
		UpstreamRequestID:    resp.Header.Get("x-request-id"),
		Passthrough:          true,
		Kind:                 "http_error",
		Message:              upstreamMsg,
		Detail:               upstreamDetail,
		UpstreamResponseBody: upstreamDetail,
	})

	// 仅上游内部鉴权失效（401/403）允许走账号级错误处置并向客户返回净化后的 502；
	// 其余 429/5xx/4xx 绝不冷却或禁用聚合账号，也不返回 UpstreamFailoverError 触发重复重试。
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		_ = s.handleOpenAIAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody)
		if c != nil && !IsResponseCommitted(c) {
			MarkResponseCommitted(c)
			if isChat {
				writeChatCompletionsError(c, http.StatusBadGateway, "upstream_error", "Upstream authentication failed")
			} else {
				writeSanitizedOpenAIPassthroughError(c, resp.StatusCode, resp.Header)
			}
		}
		return fmt.Errorf("upstream authentication error: %d", resp.StatusCode)
	}

	if c != nil && !IsResponseCommitted(c) {
		MarkResponseCommitted(c)
		writeOpenAIPassthroughErrorHeaders(c.Writer.Header(), resp.Header)
		if len(bytes.TrimSpace(respBody)) > 0 && json.Valid(respBody) {
			c.Data(resp.StatusCode, "application/json; charset=utf-8", respBody)
		} else {
			msg := upstreamMsg
			if msg == "" {
				msg = fmt.Sprintf("Upstream error: %d", resp.StatusCode)
			}
			errType := "api_error"
			switch resp.StatusCode {
			case http.StatusBadRequest:
				errType = "invalid_request_error"
			case http.StatusNotFound:
				errType = "not_found_error"
			case http.StatusTooManyRequests:
				errType = "rate_limit_error"
			}
			if isChat {
				writeChatCompletionsError(c, resp.StatusCode, errType, msg)
			} else {
				writeOpenAIPassthroughErrorEnvelope(c, resp.StatusCode, resp.Header, msg)
			}
		}
	}
	return fmt.Errorf("upstream error: %d", resp.StatusCode)
}

func (s *OpenAIGatewayService) enforceFollowClientAbuseLimit(c *gin.Context, apiKey *APIKey) bool {
	if s == nil || s.followClientSettlement == nil || apiKey == nil || apiKey.ID <= 0 {
		return false
	}
	if !s.followClientSettlement.IsSourceKeyAbuseBlocked(apiKey.ID) {
		return false
	}
	writeFollowClientRejection(c, http.StatusTooManyRequests, "rate_limit_exceeded", "Rate limit exceeded due to repeated high-output stream disconnects")
	return true
}

func (s *OpenAIGatewayService) enforceFollowClientProtocolPricingGate(
	ctx context.Context,
	c *gin.Context,
	requestedModel string,
	apiKey *APIKey,
	pricingAt time.Time,
	isImageRoute bool,
) (DeterministicPricingVerdict, error) {
	verdict := DeterministicPricingVerdict{Reason: "pricing_service_unavailable"}
	if s != nil && s.billingService != nil {
		verdict = s.CheckFollowClientProtocolDeterministicPricingAt(ctx, requestedModel, apiKey, pricingAt, isImageRoute)
	}
	if verdict.Allowed {
		return verdict, nil
	}
	writeFollowClientRejection(c, http.StatusUnprocessableEntity, "model_pricing_unavailable",
		fmt.Sprintf("Model %q has no deterministic pricing configured for this group", requestedModel))
	return verdict, fmt.Errorf("%w: %s (%s)", ErrFollowClientProtocolPricingUnavailable, requestedModel, verdict.Reason)
}

// 排队期间若已经发送 SSE 心跳，HTTP 状态码已固定，错误也要按事件帧交付。
func writeFollowClientRejection(c *gin.Context, status int, code, message string) {
	if c == nil || IsResponseCommitted(c) {
		return
	}
	MarkResponseCommitted(c)
	if c.Writer.Written() {
		_, _ = c.Writer.WriteString(buildChatStreamErrorSSE(code, message))
		c.Writer.Flush()
		return
	}
	c.JSON(status, gin.H{"error": gin.H{"code": code, "type": code, "message": message}})
}

func (s *OpenAIGatewayService) beginFollowClientProtocolInFlight(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	apiKey *APIKey,
	txID, requestedModel, inboundEndpoint string,
	rawBody []byte,
	stream bool,
	pricingAt time.Time,
	verdict DeterministicPricingVerdict,
) (FollowClientInFlightRecord, error) {
	if s.followClientSettlement == nil {
		return FollowClientInFlightRecord{}, errors.New("billing transaction store unavailable")
	}
	var sourceKeyID, userID, groupID int64
	if apiKey != nil {
		sourceKeyID = apiKey.ID
		userID = apiKey.UserID
		if apiKey.GroupID != nil {
			groupID = *apiKey.GroupID
		} else if apiKey.Group != nil {
			groupID = apiKey.Group.ID
		}
	}
	billing := FollowClientBillingContext{
		ClientRequestID: usageClientRequestID(ctx),
		QuotaPlatform:   QuotaPlatform(ctx, apiKey),
		LongContext:     openAILongContextBillingGate(account),
		ServiceTier:     extractOpenAIServiceTierFromBody(rawBody),
		ReasoningEffort: extractOpenAIReasoningEffortFromBody(rawBody, requestedModel),
	}
	if apiKey != nil {
		billing.Quota = apiKey.Quota
		billing.RateLimit5h, billing.RateLimit1d, billing.RateLimit7d = apiKey.RateLimit5h, apiKey.RateLimit1d, apiKey.RateLimit7d
		if g := apiKey.Group; g != nil {
			billing.Platform, billing.SubscriptionType, billing.FreeFast = g.Platform, g.SubscriptionType, g.FreeOpenAIFast
			if g.IsSubscriptionType() {
				var sub *UserSubscription
				if c != nil {
					v, _ := c.Get("subscription")
					sub, _ = v.(*UserSubscription)
				}
				if sub == nil || sub.ID <= 0 {
					return FollowClientInFlightRecord{}, errors.New("subscription ID required for billing")
				}
				billing.SubscriptionID = sub.ID
			}
		}
	}
	rec := FollowClientInFlightRecord{
		Billing:            billing,
		TransactionID:      txID,
		SourceAPIKeyID:     sourceKeyID,
		UserID:             userID,
		GroupID:            groupID,
		AccountID:          account.ID,
		UpstreamBaseURL:    account.GetOpenAIBaseURL(),
		InboundEndpoint:    inboundEndpoint,
		RequestPayloadHash: HashUsageRequestPayload(rawBody),
		Stream:             stream,
		PricingSnapshot:    verdict.Snapshot,
		CreatedAt:          pricingAt,
	}
	if err := s.followClientSettlement.BeginInFlight(ctx, rec); err != nil {
		return FollowClientInFlightRecord{}, fmt.Errorf("save billing transaction before dispatch: %w", err)
	}
	return rec, nil
}

func (s *OpenAIGatewayService) moveFollowClientProtocolPending(ctx context.Context, rec FollowClientInFlightRecord, reason string) {
	if s == nil || s.followClientSettlement == nil {
		return
	}
	if err := s.followClientSettlement.MoveToPendingReconciliation(ctx, rec, reason); err != nil {
		logger.L().Warn("follow-client-protocol failed to enqueue pending reconciliation",
			zap.String("transaction_id", rec.TransactionID),
			zap.String("reason", reason),
			zap.Error(err),
		)
	}
}

func (s *OpenAIGatewayService) finalizeFollowClientProtocolInFlight(
	ctx context.Context,
	rec FollowClientInFlightRecord,
	res *OpenAIForwardResult,
	forwardErr error,
) bool {
	if s == nil || s.followClientSettlement == nil {
		return false
	}
	if res != nil && (res.Usage.InputTokens > 0 || res.Usage.OutputTokens > 0 ||
		res.Usage.CacheReadInputTokens > 0 || res.Usage.CacheCreationInputTokens > 0 || res.ImageCount > 0) {
		// 异步扣款仍可能失败。仅在账单和用量写入成功后才释放在途记录。
		res.followClientTransaction = &rec
		return false
	}
	if res != nil {
		// 跟随协议只用于 API Key 账号。用量迟到时，保留已返回的实际服务等级。
		tier := ResolveBillingServiceTier(optionalStringValue(res.ServiceTier), res.UpstreamResponseServiceTier)
		if tier.Downgraded {
			rec.Billing.ServiceTier = &tier.Billing
		}
		rec.Billing.ReasoningEffort = res.ReasoningEffort
	}
	reason := "response_without_usage"
	switch {
	case res != nil && res.ClientDisconnect:
		reason = "client_disconnect_without_usage"
	case forwardErr != nil:
		reason = "stream_or_upstream_unknown"
	case res != nil && res.Stream:
		reason = "stream_ended_without_usage"
	}
	s.moveFollowClientProtocolPending(ctx, rec, reason)
	return true
}

func observeFollowClientChatPayloadText(payload string, bytesAcc, runesAcc *int64) {
	if bytesAcc == nil || runesAcc == nil {
		return
	}
	choices := gjson.Get(payload, "choices")
	if !choices.IsArray() {
		return
	}
	choices.ForEach(func(_, choice gjson.Result) bool {
		if deltaContent := choice.Get("delta.content").String(); deltaContent != "" {
			observeStreamOutputText(deltaContent, bytesAcc, runesAcc)
		}
		if deltaReasoning := choice.Get("delta.reasoning_content").String(); deltaReasoning != "" {
			observeStreamOutputText(deltaReasoning, bytesAcc, runesAcc)
		}
		if toolCalls := choice.Get("delta.tool_calls"); toolCalls.IsArray() {
			toolCalls.ForEach(func(_, tc gjson.Result) bool {
				if args := tc.Get("function.arguments").String(); args != "" {
					observeStreamOutputText(args, bytesAcc, runesAcc)
				}
				return true
			})
		}
		return true
	})
}

func (s *OpenAIGatewayService) streamFollowClientProtocolChat(
	c *gin.Context,
	resp *http.Response,
	cancelUpstream context.CancelFunc,
	account *Account,
	originalModel, billingModel, upstreamModel string,
	reasoningEffort, serviceTier *string,
	startTime time.Time,
	inFlightRec *FollowClientInFlightRecord,
) (*OpenAIForwardResult, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	requestID := resp.Header.Get("x-request-id")
	writeStreamHeaders := s.newStreamHeaderWriter(c, resp.Header)
	scanner := s.newUpstreamSSEScanner(resp.Body)

	var usage OpenAIUsage
	var firstTokenMs *int
	clientDisconnected := false

	for scanner.Scan() {
		line := scanner.Text()
		var observedPayload string
		if payload, ok := extractOpenAISSEDataLine(line); ok {
			trimmed := strings.TrimSpace(payload)
			if trimmed != "" && trimmed != "[DONE]" {
				observedPayload = payload
				observer.ObserveOpenAI([]byte(payload), strings.TrimSpace(gjson.Get(payload, "type").String()))
				usageOnly := isOpenAIChatUsageOnlyStreamChunk(payload)
				if u := extractCCStreamUsage(payload); u != nil {
					usage = *u
				}
				if firstTokenMs == nil && !usageOnly {
					elapsed := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &elapsed
				}
			}
		}
		if upstreamModel != originalModel {
			line = s.replaceModelInSSELine(line, upstreamModel, originalModel)
		}
		writeStreamHeaders()
		if _, werr := c.Writer.WriteString(line + "\n"); werr != nil {
			clientDisconnected = true
			if cancelUpstream != nil {
				cancelUpstream()
			}
			_ = resp.Body.Close()
			logger.L().Debug("follow-client-protocol chat stream: client disconnected; canceled upstream",
				zap.Error(werr),
				zap.String("request_id", requestID),
				zap.Int64("account_id", account.ID),
			)
			break
		}
		c.Writer.Flush()
		if inFlightRec != nil && observedPayload != "" {
			observeFollowClientChatPayloadText(observedPayload, &inFlightRec.ObservedOutputBytes, &inFlightRec.ObservedOutputRunes)
		}
	}

	clientDisconnected = clientDisconnected || errors.Is(c.Request.Context().Err(), context.Canceled)
	result := &OpenAIForwardResult{
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		ReasoningEffort:               reasoningEffort,
		ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
		Stream:                        true,
		ClientDisconnect:              clientDisconnected,
		Duration:                      time.Since(startTime),
		FirstTokenMs:                  firstTokenMs,
	}

	if scanErr := scanner.Err(); scanErr != nil && !clientDisconnected && !errors.Is(scanErr, context.Canceled) {
		return result, fmt.Errorf("read upstream chat stream: %w", scanErr)
	}
	return result, nil
}

func (s *OpenAIGatewayService) bufferFollowClientProtocolChat(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	originalModel, billingModel, upstreamModel string,
	reasoningEffort, serviceTier *string,
	startTime time.Time,
) (*OpenAIForwardResult, error) {
	requestID := resp.Header.Get("x-request-id")
	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		if !errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
			writeChatCompletionsError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
		}
		return nil, fmt.Errorf("read upstream body: %w", err)
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveOpenAI(respBody, strings.TrimSpace(gjson.GetBytes(respBody, "type").String()))

	var usage OpenAIUsage
	if parsedUsage, ok := extractOpenAIUsageFromJSONBytes(respBody); ok {
		usage = parsedUsage
	}
	if upstreamModel != originalModel {
		respBody = s.replaceModelInResponseBody(respBody, upstreamModel, originalModel)
	}

	if s.responseHeaderFilter != nil {
		responseheaders.WriteFilteredHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	}
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	c.Data(resp.StatusCode, contentType, respBody)

	return &OpenAIForwardResult{
		RequestID:                     requestID,
		UpstreamHeaders:               resp.Header,
		Usage:                         usage,
		Model:                         originalModel,
		BillingModel:                  billingModel,
		UpstreamModel:                 upstreamModel,
		UpstreamResponseModel:         observedUpstreamResponseModel(c),
		UpstreamResponseModelConflict: observedUpstreamResponseModelConflict(c),
		UpstreamResponseServiceTier:   observedUpstreamResponseServiceTier(c),
		ReasoningEffort:               reasoningEffort,
		ServiceTier:                   resolvedOpenAIUpstreamServiceTier(c, serviceTier),
		Stream:                        false,
		Duration:                      time.Since(startTime),
	}, nil
}

type followClientProtocolResponsesOutcome struct {
	usage              OpenAIUsage
	firstTokenMs       *int
	responseID         string
	imageCount         int
	imageOutputSizes   []string
	clientDisconnected bool
}

func (s *OpenAIGatewayService) streamFollowClientProtocolResponses(
	ctx context.Context,
	c *gin.Context,
	resp *http.Response,
	cancelUpstream context.CancelFunc,
	account *Account,
	originalModel, upstreamModel string,
	startTime time.Time,
	inFlightRec *FollowClientInFlightRecord,
) (*followClientProtocolResponsesOutcome, error) {
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	writeOpenAIPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")
	if v := resp.Header.Get("x-request-id"); v != "" {
		c.Header("x-request-id", v)
	}

	scanner := s.newUpstreamSSEScanner(resp.Body)
	usage := &OpenAIUsage{}
	imageCounter := newOpenAIImageOutputCounter()
	ttftMode := s.openAITTFTMode(ctx)
	var firstTokenMs *int
	responseID := ""
	currentEventType := ""
	clientDisconnected := false

	for scanner.Scan() {
		line := scanner.Text()
		var deliveredDeltaText string
		if strings.HasPrefix(line, "event:") {
			currentEventType = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		} else if payload, ok := extractOpenAISSEDataLine(line); ok {
			trimmed := strings.TrimSpace(payload)
			if trimmed != "" && trimmed != "[DONE]" {
				dataBytes := []byte(trimmed)
				eventType := currentEventType
				if eventType == "" && gjson.ValidBytes(dataBytes) {
					eventType = strings.TrimSpace(gjson.GetBytes(dataBytes, "type").String())
				}
				observer.ObserveOpenAI(dataBytes, eventType)
				s.parseSSEUsageBytesWithType(dataBytes, eventType, usage)
				imageCounter.AddSSEData(dataBytes)
				if responseID == "" {
					if id := extractOpenAIResponseIDFromJSONBytes(dataBytes); id != "" {
						responseID = id
					}
				}
				if firstTokenMs == nil && openAIStreamDataStartsTTFT(trimmed, eventType, false, ttftMode) {
					elapsed := int(time.Since(startTime).Milliseconds())
					firstTokenMs = &elapsed
				}
				if strings.HasSuffix(eventType, ".delta") {
					deliveredDeltaText = gjson.GetBytes(dataBytes, "delta").String()
				}
			}
			currentEventType = ""
		} else if line == "" {
			currentEventType = ""
		}

		if upstreamModel != originalModel {
			line = s.replaceModelInSSELine(line, upstreamModel, originalModel)
		}
		if _, werr := c.Writer.WriteString(line + "\n"); werr != nil {
			clientDisconnected = true
			if cancelUpstream != nil {
				cancelUpstream()
			}
			_ = resp.Body.Close()
			logger.L().Debug("follow-client-protocol responses stream: client disconnected; canceled upstream",
				zap.Error(werr),
				zap.Int64("account_id", account.ID),
			)
			break
		}
		c.Writer.Flush()
		if inFlightRec != nil && deliveredDeltaText != "" {
			observeStreamOutputText(deliveredDeltaText, &inFlightRec.ObservedOutputBytes, &inFlightRec.ObservedOutputRunes)
		}
	}

	clientDisconnected = clientDisconnected || errors.Is(c.Request.Context().Err(), context.Canceled)
	outcome := &followClientProtocolResponsesOutcome{
		usage:              *usage,
		firstTokenMs:       firstTokenMs,
		responseID:         responseID,
		imageCount:         imageCounter.Count(),
		imageOutputSizes:   imageCounter.Sizes(),
		clientDisconnected: clientDisconnected,
	}
	if scanErr := scanner.Err(); scanErr != nil && !clientDisconnected && !errors.Is(scanErr, context.Canceled) {
		return outcome, fmt.Errorf("read upstream responses stream: %w", scanErr)
	}
	return outcome, nil
}

func (s *OpenAIGatewayService) bufferFollowClientProtocolResponses(
	c *gin.Context,
	resp *http.Response,
	originalModel, upstreamModel string,
) (*followClientProtocolResponsesOutcome, error) {
	body, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		return nil, err
	}
	observer := upstreamResponseModelObserverFromContext(c)
	if observer == nil {
		observer = beginUpstreamResponseModelObservation(c)
	}
	observer.ObserveOpenAI(body, strings.TrimSpace(gjson.GetBytes(body, "type").String()))

	var usage OpenAIUsage
	if parsedUsage, ok := extractOpenAIUsageFromJSONBytes(body); ok {
		usage = parsedUsage
	}
	if upstreamModel != originalModel {
		body = s.replaceModelInResponseBody(body, upstreamModel, originalModel)
	}

	writeOpenAIPassthroughResponseHeaders(c.Writer.Header(), resp.Header, s.responseHeaderFilter)
	contentType := resp.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/json"
	}
	c.Data(resp.StatusCode, contentType, body)

	return &followClientProtocolResponsesOutcome{
		usage:            usage,
		responseID:       extractOpenAIResponseIDFromJSONBytes(body),
		imageCount:       countOpenAIResponseImageOutputsFromJSONBytes(body),
		imageOutputSizes: collectOpenAIResponseImageOutputSizesFromJSONBytes(body),
	}, nil
}
