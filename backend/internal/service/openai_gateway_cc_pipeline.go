package service

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/Wei-Shaw/sub2api/internal/pkg/logger"
	"github.com/Wei-Shaw/sub2api/internal/util/responseheaders"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"go.uber.org/zap"
)

// 本文件收敛三个 CC（Chat Completions）forwarder 之间重复的 HTTP 管线与 SSE
// 循环骨架（PR #3802 遗留项）：
//
//   - forwardAsRawChatCompletions          （原生 CC 直转）
//   - forwardResponsesViaRawChatCompletions（/v1/responses → CC 回退）
//   - forwardAnthropicViaRawChatCompletions（/v1/messages → CC 回退）
//
// 以及 messages / chat_completions 两条 Responses 主路径中逐字相同的错误处理块。
// 所有 helper 都是对既有内联代码的等价提取，不改变任何行为；各路径的差异
// （GLM effort 归一化、fast policy、Grok 分支、ClientDisconnect 语义等）仍留在
// 调用方，属于有意保留的行为差异，不在此强行统一。

// flushBeforeUpstreamRead 在扫描器向上游读取新数据之前调用 flush。
//
// bufio.Scanner 只在缓冲里没有完整行时才调用 Read，所以 flush 恰好发生在
// "要等上游下一批数据"之前：已经到达的行不会被延后写给客户端，而同一次读取里
// 到达的多行（data 行与事件间空行、一次到达的多个事件）合并成一次 flush，
// 不再每行一次写系统调用。
type flushBeforeUpstreamRead struct {
	r     io.Reader
	flush func()
}

func (f *flushBeforeUpstreamRead) Read(p []byte) (int, error) {
	f.flush()
	return f.r.Read(p)
}

// newUpstreamSSEScanner 构造读取上游 SSE 流的行扫描器，按配置放大单行上限。
func (s *OpenAIGatewayService) newUpstreamSSEScanner(r io.Reader) *bufio.Scanner {
	scanner := bufio.NewScanner(r)
	maxLineSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.RequestGateway().MaxLineSize > 0 {
		maxLineSize = s.cfg.RequestGateway().MaxLineSize
	}
	scanner.Buffer(make([]byte, 0, 64*1024), maxLineSize)
	return scanner
}

// newStreamHeaderWriter 返回幂等的 SSE 响应头写入闭包：首次调用时透传过滤后的
// 上游响应头并写入标准 SSE 头 + 200 状态码，后续调用为 no-op。延迟到首个事件
// 写出前才提交响应头，使上游早期失败仍可改走 failover 或非流式错误响应。
func (s *OpenAIGatewayService) newStreamHeaderWriter(c *gin.Context, upstream http.Header) func() {
	headersWritten := false
	return func() {
		if headersWritten {
			return
		}
		headersWritten = true
		if s.responseHeaderFilter != nil {
			responseheaders.WriteFilteredHeaders(c.Writer.Header(), upstream, s.responseHeaderFilter)
		}
		c.Writer.Header().Del("Content-Length")
		c.Writer.Header().Set("Content-Type", "text/event-stream")
		c.Writer.Header().Set("Cache-Control", "no-cache")
		c.Writer.Header().Set("Connection", "keep-alive")
		c.Writer.Header().Set("X-Accel-Buffering", "no")
		c.Writer.WriteHeader(http.StatusOK)
	}
}

// readOpenAIUpstreamError 读取上游错误体并把 resp.Body 回卷为可重读的副本
// （下游 handleXxxErrorResponse 需要再次读取），返回原始错误体与脱敏后的
// 上游错误消息。
func (s *OpenAIGatewayService) readOpenAIUpstreamError(resp *http.Response) ([]byte, string) {
	respBody, upstreamMsg, _ := s.readOpenAIUpstreamErrorWithCompleteness(resp)
	return respBody, upstreamMsg
}

func (s *OpenAIGatewayService) readOpenAIUpstreamErrorWithCompleteness(resp *http.Response) ([]byte, string, bool) {
	limit := openAIUpstreamErrorBodyReadLimitForConfig(nil)
	if s != nil {
		limit = openAIUpstreamErrorBodyReadLimitForConfig(s.cfg)
	}
	respBody, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	complete := readErr == nil && int64(len(respBody)) <= limit
	if int64(len(respBody)) > limit {
		respBody = respBody[:limit]
	}
	_ = resp.Body.Close()
	resp.Body = io.NopCloser(bytes.NewReader(respBody))

	upstreamMsg := strings.TrimSpace(extractUpstreamErrorMessage(respBody))
	upstreamMsg = sanitizeUpstreamErrorMessage(upstreamMsg)
	return respBody, upstreamMsg, complete
}

// failoverOpenAIUpstreamHTTPError 对 >=400 的上游响应做 failover 判定：命中时
// 记录 ops 事件、执行账号级错误处置并返回 *UpstreamFailoverError；未命中返回
// nil，调用方继续走各自端点格式的非 failover 错误处理链。
const openAICompatTempUnschedAttemptKey = "openai_compat_temp_unsched_attempt"

type openAICompatTempUnschedAttempt struct {
	response  *http.Response
	accountID int64
	memo      *tempUnschedAttemptMemo
}

func openAICompatTempUnschedContext(c *gin.Context, response *http.Response, account *Account) context.Context {
	ctx := c.Request.Context()
	value, _ := c.Get(openAICompatTempUnschedAttemptKey)
	checked, ok := value.(*openAICompatTempUnschedAttempt)
	if ok && checked.response == response && account != nil && checked.accountID == account.ID {
		return context.WithValue(ctx, tempUnschedAttemptMemoKey{}, checked.memo)
	}
	return ctx
}

func (s *OpenAIGatewayService) failoverOpenAIUpstreamHTTPError(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	resp *http.Response,
	respBody []byte,
	upstreamMsg string,
	upstreamModel string,
) *UpstreamFailoverError {
	shouldFailover := s.shouldFailoverOpenAIUpstreamResponse(account, resp.StatusCode, upstreamMsg, respBody)
	tempUnscheduled := false
	if c != nil && account != nil && account.Platform != PlatformGrok && !shouldFailover && !IsResponseCommitted(c) && s.rateLimitService != nil {
		// The compatibility error writer processes this same response next if
		// the threshold is pending. Share only this response's evaluation;
		// another upstream attempt must receive its own counter observation.
		memo := &tempUnschedAttemptMemo{}
		ctx = context.WithValue(ctx, tempUnschedAttemptMemoKey{}, memo)
		c.Set(openAICompatTempUnschedAttemptKey, &openAICompatTempUnschedAttempt{response: resp, accountID: account.ID, memo: memo})
		tempUnscheduled = s.rateLimitService.CheckErrorPolicy(ctx, account, resp.StatusCode, respBody, upstreamModel) == ErrorPolicyTempUnscheduled
		shouldFailover = tempUnscheduled
	}
	if account != nil && account.Platform == PlatformGrok {
		shouldFailover = s.shouldFailoverGrokUpstreamError(resp.StatusCode, respBody)
	}
	if account != nil && account.Platform == PlatformGrok {
		s.handleGrokAccountUpstreamError(withGrokTeamRateLimitModel(ctx, upstreamModel), account, resp.StatusCode, resp.Header, respBody)
	}
	if !shouldFailover {
		return nil
	}
	upstreamDetail := ""
	if s.cfg != nil && s.cfg.Gateway.LogUpstreamErrorBody {
		maxBytes := s.cfg.Gateway.LogUpstreamErrorBodyMaxBytes
		if maxBytes <= 0 {
			maxBytes = 2048
		}
		upstreamDetail = truncateString(string(respBody), maxBytes)
	}
	appendOpsUpstreamError(c, OpsUpstreamErrorEvent{
		ProxyID:            opsUpstreamProxyID(account),
		ProxyName:          opsUpstreamProxyName(account),
		Platform:           account.Platform,
		AccountID:          account.ID,
		AccountName:        account.Name,
		UpstreamStatusCode: resp.StatusCode,
		UpstreamRequestID:  resp.Header.Get("x-request-id"),
		Kind:               "failover",
		Message:            upstreamMsg,
		Detail:             upstreamDetail,
	})
	shouldDisable := tempUnscheduled
	if account.Platform != PlatformGrok && !tempUnscheduled {
		shouldDisable = s.handleOpenAIAccountUpstreamError(ctx, account, resp.StatusCode, resp.Header, respBody, upstreamModel)
	}
	return s.newOpenAIAccountFailoverError(
		account,
		resp.StatusCode,
		resp.Header,
		respBody,
		upstreamMsg,
		shouldDisable,
		!shouldDisable && account.IsPoolMode() && (account.IsPoolModeRetryableStatus(resp.StatusCode) || isOpenAITransientProcessingError(resp.StatusCode, upstreamMsg, respBody)),
	).WithGrokForbiddenPolicy(account)
}

// openAIChatCompletionsTargetURL 解析账号的（非 Grok）Chat Completions 上游端点。
func (s *OpenAIGatewayService) openAIChatCompletionsTargetURL(account *Account) (string, error) {
	baseURL := account.GetOpenAIBaseURL()
	if baseURL == "" {
		baseURL = "https://api.openai.com"
	}
	validatedURL, err := s.validateUpstreamBaseURL(baseURL)
	if err != nil {
		return "", fmt.Errorf("invalid base_url: %w", err)
	}
	return buildOpenAIChatCompletionsURL(validatedURL), nil
}

// resolveCCFallbackTarget 解析两条 CC 回退路径共用的账号凭证与上游端点
// （回退路径仅面向 APIKey 账号，凭证恒为 openai api_key）。
func (s *OpenAIGatewayService) resolveCCFallbackTarget(account *Account) (apiKey string, targetURL string, err error) {
	apiKey = strings.TrimSpace(account.GetOpenAIProtocolAPIKey())
	if apiKey == "" {
		return "", "", fmt.Errorf("account %d missing api_key", account.ID)
	}
	targetURL, err = s.openAIChatCompletionsTargetURL(account)
	if err != nil {
		return "", "", err
	}
	return apiKey, targetURL, nil
}

// sendCCUpstreamRequest 构建并发送 CC 上游请求：分离的上游 context、OpenAI HTTP
// profile、标准头（含流式 Accept 切换）、客户端 header 白名单透传、自定义 UA 与
// 账号级 header 覆写，最后经代理发出。传输层失败（DNS/TCP/TLS，无 HTTP 响应）
// 统一由 handleOpenAIUpstreamTransportError 归一为 failover。
//
// userAgent 为空时保留默认 UA；Grok 的默认 UA 兜底由调用方解析后传入。
func (s *OpenAIGatewayService) sendCCUpstreamRequest(
	ctx context.Context,
	c *gin.Context,
	account *Account,
	targetURL string,
	body []byte,
	stream bool,
	bearerToken string,
	userAgent string,
	grokCacheIdentity string,
) (*http.Response, error) {
	// DeepSeek thinking mode 要求历史 assistant 回传 reasoning_content。
	// Responses→CC 回退在加密-only / 缺 reasoning item 且缓存未命中时会漏掉该
	// 字段，上游 400 "The `reasoning_content` in the thinking mode must be
	// passed back to the API"。在共用出站点补空格占位，真实明文不覆盖。
	body = ensureDeepSeekChatReasoningPlaceholders(account, body)
	body = stripDisallowedMistralChatMessageExtras(account, body)
	// Mistral answers 400 for efforts outside the model allow-list. Every caller
	// already normalizes; this keeps any future CC send path safe as well.
	body = enforceMistralChatReasoningEffort(account, body)
	// Check after every conversion and account model mapping, including hidden
	// reasoning replay and the provider-specific placeholders added above.
	if err := s.checkAPIKeyLongContextBeforeSend(context.WithoutCancel(ctx), c, body, extractOpenAICodexTicketModel(body)); err != nil {
		return nil, err
	}
	upstreamCtx, releaseUpstreamCtx := detachUpstreamContext(ctx)
	upstreamReq, err := http.NewRequestWithContext(upstreamCtx, http.MethodPost, targetURL, bytes.NewReader(body))
	releaseUpstreamCtx()
	if err != nil {
		return nil, fmt.Errorf("build upstream request: %w", err)
	}
	// 记录本次实际选择的协议端点，供错误日志和用量日志在没有
	// OpenAIForwardResult（例如 503/传输失败）时使用。每次发送都覆盖，
	// 避免 Gin context 在账号 failover 尝试之间残留旧端点。
	SetActualOpenAIUpstreamEndpoint(c, "/v1/chat/completions")
	upstreamReq = upstreamReq.WithContext(WithHTTPUpstreamProfile(upstreamReq.Context(), HTTPUpstreamProfileOpenAI))
	upstreamReq.Header.Set("Content-Type", "application/json")
	upstreamReq.Header.Set("Authorization", "Bearer "+bearerToken)
	if stream {
		upstreamReq.Header.Set("Accept", "text/event-stream")
	} else {
		upstreamReq.Header.Set("Accept", "application/json")
	}

	// 透传白名单中的客户端 header。详见 openaiCCRawAllowedHeaders 的设计说明。
	for key, values := range c.Request.Header {
		lowerKey := strings.ToLower(key)
		if openaiCCRawAllowedHeaders[lowerKey] {
			for _, v := range values {
				upstreamReq.Header.Add(key, v)
			}
		}
	}
	if userAgent != "" {
		upstreamReq.Header.Set("user-agent", userAgent)
	}

	if account.Platform == PlatformGrok {
		if account.IsGrokOAuth() {
			applyGrokCLIHeaders(upstreamReq.Header)
		}
		applyGrokCacheHeaders(upstreamReq.Header, grokCacheIdentity)
	}
	applyOpenAIAPIKeyIdentityHeaders(upstreamReq.Header, account, s.codexIdentityOverrideUA(account))

	// 官方 OpenCode / Command Code 上游收敛为规范客户端 UA：客户端透传的编程库
	// UA 会命中其前置 Cloudflare bot 拦截（CF 1010/403），并被计入账号 403 strike。
	applyOpenCodeUpstreamUserAgent(account, targetURL, upstreamReq.Header)

	// 账号级请求头覆写：放在所有内置默认头（含 Grok CLI 身份头）之后应用，
	// 使配置值获得除共享传输层强制头之外的最高优先级。
	account.ApplyHeaderOverrides(upstreamReq.Header)
	applyOpenCodeSessionHeader(c, account, targetURL, upstreamReq.Header, body)

	proxyURL := ""
	if account.ProxyID != nil && account.Proxy != nil {
		proxyURL = account.Proxy.URL()
	}
	resp, err := s.doOpenAIUpstream(upstreamReq, proxyURL, account)
	if err != nil {
		return nil, s.handleOpenAIUpstreamTransportError(ctx, c, account, err, false)
	}
	return resp, nil
}

// ccIdleReader keeps the scanner, billing delimiters and downstream flush on
// the same goroutine. Only time blocked on an upstream read counts. Fragments
// without a complete SSE line share the previous line's remaining budget.
type ccIdleReader struct {
	body                io.ReadCloser
	interval, remaining time.Duration
	timer               *time.Timer
	closed              chan struct{}
}

func (s *OpenAIGatewayService) ccStreamReader(body io.ReadCloser) io.Reader {
	interval := anthropicNativeStreamInterval(s.cfg)
	if interval <= 0 {
		return body
	}
	return &ccIdleReader{body: body, interval: interval, remaining: interval, closed: make(chan struct{})}
}

func (r *ccIdleReader) Read(p []byte) (int, error) {
	start := time.Now()
	if r.timer == nil {
		r.timer = time.AfterFunc(r.remaining, func() {
			_ = r.body.Close()
			close(r.closed)
		})
	} else {
		r.timer.Reset(r.remaining)
	}
	n, err := r.body.Read(p)
	if !r.timer.Stop() {
		// Wait for Close before the caller's deferred cleanup. The close
		// itself can surface as EOF or cancellation, neither is the cause.
		<-r.closed
		return n, errAnthropicNativeStreamIdle
	}
	if bytes.IndexByte(p[:n], '\n') >= 0 {
		r.remaining = r.interval
	} else {
		r.remaining -= time.Since(start)
		if r.remaining <= 0 && err == nil {
			_ = r.body.Close()
			return n, errAnthropicNativeStreamIdle
		}
	}
	return n, err
}

func (s *OpenAIGatewayService) reportCCStreamIdle(c *gin.Context, account *Account, model, requestID, prefix string) {
	if c.Request == nil || c.Request.Context().Err() != nil {
		return
	}
	logger.L().Warn(prefix+": data interval timeout", zap.String("request_id", requestID),
		zap.String("model", model), zap.Duration("interval", anthropicNativeStreamInterval(s.cfg)))
	if s.rateLimitService != nil {
		s.rateLimitService.HandleStreamTimeout(c.Request.Context(), account, model)
	}
}

// ccStreamScanState 是 scanCCStream 返回的读取状态快照。
type ccStreamScanState struct {
	// Usage 为 include_usage chunk 中最近一次出现的用量（上游可能重复发送，
	// 总是保留最新值）；终态事件中的用量由调用方在 finalize 阶段自行覆盖。
	Usage OpenAIUsage
	// FirstTokenMs 为首个实际输出 chunk（排除 usage-only chunk）的到达时延。
	FirstTokenMs *int
	// SawDone 表示上游发出了 [DONE] 哨兵。
	SawDone bool
	// SemanticFailure is authoritative only after valid JSON and an SSE delimiter.
	SemanticFailure []byte
	// Err 为上游语义失败、读间隔超时或 scanner 读错误（客户端 context 取消会原样带出）。
	// 非 nil 时调用方必须跳过 finalize 并返回 usage-incomplete 错误，避免
	// 把上游截断伪装成正常收尾。
	Err error
}

// scanCCStream 驱动两条 CC 回退路径共享的 SSE 读循环：提取 data 行、在 [DONE]
// 哨兵处停止、保留最新 usage、记录首 token 时延，并把每个解析成功的 chunk 交给
// emit 回调做各自的协议转换与写出。读错误按既有约定过滤 context 取消类噪声后
// 记入 Warn 日志。
func (s *OpenAIGatewayService) scanCCStream(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	upstreamModel string,
	logPrefix string,
	requestID string,
	startTime time.Time,
	emit func(*apicompat.ChatCompletionsChunk),
	writePassthroughError func([]byte, int),
	wires ...*convertedCacheWire,
) ccStreamScanState {
	var st ccStreamScanState
	var wire *convertedCacheWire
	if len(wires) > 0 {
		wire = wires[0]
	}
	var pendingData strings.Builder
	stagingEvent := false
	eventBytes := 0

	scanner := s.newUpstreamSSEScanner(s.ccStreamReader(resp.Body))
	for scanner.Scan() {
		// ScanLines may return a final unterminated fragment after Close.
		if errors.Is(scanner.Err(), errAnthropicNativeStreamIdle) {
			break
		}
		line := scanner.Text()
		if eventType, ok := extractOpenAISSEEventLine(line); ok && eventType == "error" {
			stagingEvent = true
		}
		payload, isData := extractOpenAISSEDataLine(line)
		if isData {
			trimmed := strings.TrimSpace(payload)
			// Complete ordinary chunks retain their immediate per-line delivery.
			// A JSON fragment may be the start of a data-only multiline error;
			// retain it with all subsequent data until the SSE delimiter.
			if trimmed != "" && trimmed != "[DONE]" && (!gjson.Valid(payload) || gjson.Get(payload, "error").IsObject() || gjson.Get(payload, "type").String() == "error") {
				stagingEvent = true
			}
		}
		if stagingEvent {
			// Include framing bytes so even empty data lines have a fixed bound.
			if len(line)+1 > openAIFirstOutputStageMaxBytes-eventBytes {
				st.Err = errors.New("upstream error event exceeds size limit")
				return st
			}
			eventBytes += len(line) + 1
			if payload, ok := extractOpenAISSEDataLine(line); ok {
				_, _ = pendingData.WriteString(payload)
				_ = pendingData.WriteByte('\n')
			}
			if line != "" {
				continue
			}
			payload = pendingData.String()
			if gjson.Valid(payload) && gjson.Get(payload, "error").IsObject() {
				if u := extractCCStreamUsage(payload); u != nil {
					mergeOpenAIProtectionUsageEvidence(st.Usage, u)
					st.Usage = *u
				}
				markOpenAICyberPolicyEvent(c, []byte(payload), resp.StatusCode, &st.Usage)
				if clientPayload, status, matched := rewriteOpenAIForbiddenErrorForClient(c, account, []byte(payload), 0); matched {
					if writePassthroughError != nil {
						writePassthroughError(clientPayload, status)
					}
					st.Err = errOpenAIErrorPassthroughForwarded
					return st
				}
				st.SemanticFailure = []byte(payload)
				st.Err = errors.New("upstream semantic stream failure")
				return st
			}
			pendingData.Reset()
			stagingEvent, eventBytes = false, 0
			// Invalid/truncated events cannot hide a subsequent read reset.
			if !gjson.Valid(payload) {
				continue
			}
			// Multiline non-error chunks and usage use the same conversion path.
			isData = true
		}
		if !isData {
			continue
		}
		payload = strings.TrimSpace(payload)
		if payload == "" {
			continue
		}
		if payload == "[DONE]" {
			wire.chatTerminal("[DONE]")
			st.SawDone = true
			break
		}
		// 观察上游 CC chunk 回显的 model / service_tier（计费以回显为准）。
		// CC chunk 无 type 字段，按 untyped payload 观察（上游约束：只有终止
		// 事件与无类型 body 报告实际处理档位）。
		if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
			observer.ObserveOpenAI([]byte(payload), "")
		}

		if u := extractCCStreamUsage(payload); u != nil {
			mergeOpenAIProtectionUsageEvidence(st.Usage, u)
			st.Usage = *u
		}
		if wire != nil && !wire.rejected {
			if gjson.Get(payload, "error").IsObject() {
				wire.reject("unsuccessful_terminal")
			}
			choices := gjson.Get(payload, "choices").Array()
			wire.observeID(gjson.Get(payload, "id").String())
			wire.chatChoices(choices)
			node := gjson.Get(payload, "usage")
			if node.Exists() && node.Type != gjson.Null && !node.IsObject() {
				wire.reject("invalid_upstream_usage")
			}
			if node.IsObject() {
				// A progressive count in a content chunk can be superseded.
				// Only a finish chunk or the final usage-only chunk proves usage.
				if len(choices) == 0 || choices[0].Get("finish_reason").String() != "" {
					wire.check([]byte(payload), APIProtocolChatCompletions, "chat.completion.chunk", st.Usage)
				}
			}
			if wire.hasUsage && len(choices) > 0 && choices[0].Get("finish_reason").String() == "" {
				wire.reject("nonterminal_chat_usage")
			}
		}
		markOpenAICyberPolicyEvent(c, []byte(payload), resp.StatusCode, &st.Usage)
		if clientPayload, status, matched := rewriteOpenAIForbiddenErrorForClient(c, account, []byte(payload), 0); matched {
			if writePassthroughError != nil {
				writePassthroughError(clientPayload, status)
			}
			st.Err = errOpenAIErrorPassthroughForwarded
			return st
		}

		normalized, err := normalizeMistralChatResponse(account, []byte(payload), true)
		if err != nil {
			st.Err = err
			return st
		}
		var chunk apicompat.ChatCompletionsChunk
		if err := json.Unmarshal(normalized, &chunk); err != nil {
			if account != nil && account.Platform == PlatformMistral {
				st.Err = errMistralContent
				return st
			}
			logger.L().Warn(logPrefix+": failed to parse chat stream chunk",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
			continue
		}
		if st.FirstTokenMs == nil && !isOpenAIChatUsageOnlyStreamChunk(payload) && chatChunkStartsResponsesOutput(&chunk) {
			ms := int(time.Since(startTime).Milliseconds())
			st.FirstTokenMs = &ms
		}
		emit(&chunk)
	}

	if err := scanner.Err(); err != nil {
		if errors.Is(err, errAnthropicNativeStreamIdle) {
			s.reportCCStreamIdle(c, account, upstreamModel, requestID, logPrefix)
		} else if !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			logger.L().Warn(logPrefix+": stream read error",
				zap.Error(err),
				zap.String("request_id", requestID),
			)
		}
		st.Err = err
		if resetErr, handled := handleOpenAIHTTP2PeerReset(c, account, requestID, err); handled {
			st.Err = resetErr
		}
	}
	if !st.SawDone {
		wire.reject("missing_upstream_terminal")
	}
	return st
}

// logCCStreamMissingDoneSentinel 记录"上游未发 [DONE] 哨兵即结束"的 debug 日志。
func logCCStreamMissingDoneSentinel(logPrefix, requestID string) {
	logger.L().Debug(logPrefix+": upstream stream ended without done sentinel",
		zap.String("request_id", requestID),
	)
}

// readCCUpstreamJSONResponse 读取并解析 CC 非流式 JSON 响应，失败时以调用方
// 端点格式回写错误；成功时顺带提取 usage。
func (s *OpenAIGatewayService) readCCUpstreamJSONResponse(
	c *gin.Context,
	resp *http.Response,
	account *Account,
	writeError compatErrorWriter,
	wires ...*convertedCacheWire,
) (*apicompat.ChatCompletionsResponse, OpenAIUsage, error) {
	respBody, err := ReadUpstreamResponseBody(resp.Body, s.cfg, c, openAITooLargeError)
	if err != nil {
		if resetErr, handled := handleOpenAIHTTP2PeerReset(c, account, resp.Header.Get("x-request-id"), err); handled {
			return nil, OpenAIUsage{}, resetErr
		}
		if !errors.Is(err, ErrUpstreamResponseBodyTooLarge) {
			writeError(c, http.StatusBadGateway, "api_error", "Failed to read upstream response")
		}
		return nil, OpenAIUsage{}, fmt.Errorf("read upstream body: %w", err)
	}

	usage := OpenAIUsage{}
	if parsed, ok := extractOpenAIUsageFromJSONBytes(respBody); ok {
		usage = parsed
	}
	markOpenAICyberPolicyEvent(c, respBody, resp.StatusCode, &usage)
	if clientBody, status, matched := rewriteOpenAIForbiddenErrorForClient(c, account, respBody, 0); matched {
		MarkResponseCommitted(c)
		writeError(c, status, gjson.GetBytes(clientBody, "error.type").String(), gjson.GetBytes(clientBody, "error.message").String())
		return nil, usage, errOpenAIErrorPassthroughForwarded
	}
	if len(wires) > 0 && wires[0] != nil {
		wire := wires[0]
		if gjson.GetBytes(respBody, "error").IsObject() {
			wire.reject("unsuccessful_terminal")
		}
		wire.observeID(gjson.GetBytes(respBody, "id").String())
		wire.check(respBody, APIProtocolChatCompletions, "json", usage)
		wire.chatChoices(gjson.GetBytes(respBody, "choices").Array())
		wire.chatTerminal("json")
	}
	respBody, err = normalizeMistralChatResponse(account, respBody, true)
	if err != nil {
		writeError(c, http.StatusBadGateway, "api_error", "Failed to parse upstream response")
		return nil, OpenAIUsage{}, err
	}
	var ccResp apicompat.ChatCompletionsResponse
	if err := json.Unmarshal(respBody, &ccResp); err != nil {
		writeError(c, http.StatusBadGateway, "api_error", "Failed to parse upstream response")
		return nil, OpenAIUsage{}, fmt.Errorf("parse chat completions response: %w", err)
	}
	// 观察上游 CC JSON 回显的 model / service_tier（计费以回显为准）。
	// CC JSON 无 type 字段，按 untyped payload 观察（上游约束）。
	if observer := upstreamResponseModelObserverFromContext(c); observer != nil {
		observer.ObserveOpenAI(respBody, "")
	}

	return &ccResp, usage, nil
}

// Only pre-dispatch validation owns this marker. The shared writer also
// handles errors from an actual Chat Completions upstream.
func writeOpenAIResponsesInvalidRequest(c *gin.Context, message string) {
	MarkOpsRequestScopedError(c, "invalid_request_error")
	writeOpenAIResponsesFallbackError(c, http.StatusBadRequest, "invalid_request_error", message)
}

// Commit a single terminal response. A stream request still gets JSON until
// compact or slot-wait keepalive has actually committed SSE headers.
func writeOpenAIResponsesFallbackError(c *gin.Context, statusCode int, errType, message string) {
	MarkResponseCommitted(c)
	if StopOpenAICompactSSEKeepaliveCommitted(c) ||
		(c.Writer.Written() && strings.HasPrefix(c.Writer.Header().Get("Content-Type"), "text/event-stream")) {
		writeOpenAICompactSSEFailureMessage(c, statusCode, errType, message)
		return
	}
	c.JSON(statusCode, gin.H{
		"error": gin.H{
			"type":    errType,
			"message": message,
		},
	})
}

// convertedCacheWire carries the original usage evidence to the one converted
// frame that exposes it. The gateway's observed usage and the billing decision
// have independent lifetimes.
type convertedCacheWire struct {
	ctx          context.Context
	c            *gin.Context
	result       OpenAIForwardResult
	raw          OpenAIUsage
	terminal     string
	rejected     bool
	hasUsage     bool
	chatFinish   bool
	messageStart bool
	sourceModels upstreamResponseModelObserver
}

type convertedBillingRequest struct {
	serviceTier     *string
	reasoningEffort *string
}

func newConvertedCacheWire(c *gin.Context, resp *http.Response, model, billingModel, upstreamModel, endpoint string, stream bool, meta ...convertedBillingRequest) *convertedCacheWire {
	ctx := cacheBillingResponseContext(c, resp)
	if !cacheBillingProjectionEnabled(ctx) {
		return nil
	}
	w := &convertedCacheWire{
		ctx: ctx,
		c:   c,
		result: OpenAIForwardResult{
			Model: model, BillingModel: billingModel, UpstreamModel: upstreamModel,
			UpstreamEndpoint: endpoint, Stream: stream,
			UpstreamHeaders: resp.Header, RequestID: resp.Header.Get("x-request-id"),
		},
	}
	if len(meta) > 0 {
		w.result.ServiceTier = meta[0].serviceTier
		w.result.ReasoningEffort = meta[0].reasoningEffort
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		w.reject("upstream_status")
	}
	return w
}

func (w *convertedCacheWire) reject(reason string) {
	if w != nil && !w.rejected {
		w.rejected = true
		disableCacheBilling(w.ctx, reason)
	}
}

func (w *convertedCacheWire) check(body []byte, protocol, event string, raw OpenAIUsage) {
	if w == nil || w.rejected {
		return
	}
	if w.hasUsage && w.raw != raw {
		w.reject("conflicting_upstream_usage")
		return
	}
	if !checkCacheBillingWireUsage(w.ctx, body, protocol, event, raw) {
		w.reject("invalid_upstream_usage")
		return
	}
	w.raw, w.hasUsage = raw, true
}

func (w *convertedCacheWire) observeID(id string) {
	if id == "" {
		return
	}
	if w.result.ResponseID != "" && w.result.ResponseID != id {
		w.reject("conflicting_response_identity")
		return
	}
	w.result.ResponseID = id
}

// Hosted tools and media can have charges outside the converted token counts.
func (w *convertedCacheWire) observeResponses(event *apicompat.ResponsesStreamEvent) {
	if w == nil || w.rejected {
		return
	}
	observe := func(item *apicompat.ResponsesOutput) {
		switch item.Type {
		case "web_search_call", "x_search_call", "image_generation_call":
			w.reject("ineligible_result")
		}
	}
	if event.Item != nil {
		observe(event.Item)
	}
	if event.Response != nil {
		w.observeID(event.Response.ID)
		w.sourceModels.Observe(event.Response.Model, isOpenAICompatResponsesTerminalEvent(event.Type))
		for i := range event.Response.Output {
			observe(&event.Response.Output[i])
		}
	}
}

func (w *convertedCacheWire) responsesTerminal(body []byte, event string, raw OpenAIUsage) {
	if w == nil || w.rejected {
		return
	}
	if !openAIProtectionSuccessfulTerminal(body, event) || gjson.GetBytes(body, "response.error").IsObject() {
		w.reject("unsuccessful_terminal")
		return
	}
	w.check(body, APIProtocolResponses, event, raw)
	w.terminal = event
}

// A finish reason proves that the choices actually ended successfully. A bare
// [DONE] or a converter's default stop reason cannot supply this evidence.
func (w *convertedCacheWire) chatChoices(choices []gjson.Result) {
	// Both downstream converters deliver one choice. An aggregate usage for
	// multiple alternatives cannot be attributed to the one exposed result.
	if len(choices) > 1 {
		w.reject("ambiguous_chat_choices")
		return
	}
	for _, choice := range choices {
		switch choice.Get("finish_reason").String() {
		case "":
		case "stop", "tool_calls", "function_call":
			if !cacheWireUniqueObject(choice) {
				w.reject("invalid_upstream_event")
			}
			w.chatFinish = true
		default:
			w.reject("unsuccessful_terminal")
		}
	}
}

func (w *convertedCacheWire) chatTerminal(event string) {
	if w == nil || w.rejected {
		return
	}
	if !w.hasUsage || !w.chatFinish {
		w.reject("missing_terminal_usage")
		return
	}
	w.terminal = event
}

func (w *convertedCacheWire) wireResult() *OpenAIForwardResult {
	if w == nil || w.rejected || !w.hasUsage || w.terminal == "" {
		return nil
	}
	w.result.ClientDisconnect = OpenAIHeaderWaitDisconnected(w.c) || w.c.Request != nil && w.c.Request.Context().Err() != nil
	w.result.Usage = w.raw
	w.result.UpstreamTerminalEvent = w.terminal
	applyObservedUpstreamResponseModel(w.c, &w.result)
	w.result.UpstreamResponseModelConflict = w.result.UpstreamResponseModelConflict || w.sourceModels.Conflict()
	w.result.UpstreamResponseServiceTier = observedUpstreamResponseServiceTier(w.c)
	return &w.result
}

func (w *convertedCacheWire) json(body []byte, protocol string) []byte {
	if result := w.wireResult(); result != nil {
		projected := rewriteCacheBillingClientUsage(w.ctx, body, protocol, w.raw, result)
		if !bytes.Equal(body, projected) {
			w.c.Writer.Header().Del("Content-Length")
		}
		return projected
	}
	return body
}

func (w *convertedCacheWire) writeJSON(c *gin.Context, body any, protocol string) {
	if w != nil && w.terminal != "" && !w.rejected {
		if encoded, err := json.Marshal(body); err == nil {
			c.Data(http.StatusOK, "application/json; charset=utf-8", w.json(encoded, protocol))
			return
		}
	}
	c.JSON(http.StatusOK, body)
}

func (w *convertedCacheWire) sse(sse, protocol string) string {
	if result := w.wireResult(); result != nil {
		return rewriteCacheBillingClientSSE(w.ctx, sse, protocol, w.raw, result)
	}
	return sse
}

func (w *convertedCacheWire) messagesSSE(sse string, event apicompat.AnthropicStreamEvent) string {
	if w == nil || w.rejected {
		return sse
	}
	switch event.Type {
	case "message_start":
		if w.messageStart || event.Message == nil || event.Message.Usage.InputTokens != 0 ||
			event.Message.Usage.CacheReadInputTokens != 0 || event.Message.Usage.CacheCreationInputTokens != 0 || event.Message.Usage.OutputTokens != 0 {
			w.reject("conflicting_message_start_usage")
		}
		w.messageStart = true
	case "message_delta":
		if !w.messageStart || event.Usage == nil {
			w.reject("missing_cumulative_message_usage")
			return sse
		}
		return w.sse(sse, APIProtocolAnthropic)
	}
	return sse
}
