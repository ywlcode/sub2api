package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/regional/ledger"
	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
)

// RegionalMeteringAdmission resolves a durable identity, immutable pricing and
// all budget reservations for the authenticated key/account. Implementations
// must never accept identity from public request headers or async snapshots.
type RegionalMeteringAdmission func(context.Context, *APIKey, *Account, []byte) (ledger.Reservation, ledger.Price, error)
type RegionalMetering struct {
	Ledger    ledger.RequestLedger
	Admit     RegionalMeteringAdmission
	Readiness func(context.Context) error
	Run       func(context.Context)
	Stop      func()
}

func (m *RegionalMetering) Check(ctx context.Context) error {
	if m == nil || m.Ledger == nil || m.Admit == nil || m.Readiness == nil {
		return errors.New("funds runtime not configured")
	}
	return m.Readiness(ctx)
}
func (s *OpenAIGatewayService) RegionalFundsReadiness() *RegionalMetering {
	if s == nil {
		return nil
	}
	return s.regionalMetering
}

func WithRegionalMetering(m *RegionalMetering) OpenAIGatewayOption {
	return func(s *OpenAIGatewayService) { s.regionalMetering = m }
}

type regionalMeterKey struct{}
type regionalMeterAttempt struct {
	ledger           ledger.RequestLedger
	reservation      ledger.Reservation
	price            ledger.Price
	output           int64
	fullOutputWindow bool
	streamRequested  bool
	sent             atomic.Bool
	finalUsage       atomic.Pointer[regionalTerminalUsage]
	terminalConflict atomic.Bool
	billingMu        sync.Mutex
	prepared         *ledger.Event
	decision         *CacheBillingDecision
	unconfirmed      *ledger.Event
	finalEvent       *ledger.Event
}
type regionalMeterSessionKey struct{}
type regionalMeterSession struct {
	current atomic.Pointer[regionalMeterAttempt]
}

func regionalMeterFinishForward(ctx context.Context, result *OpenAIForwardResult, forwardErr error, finish func(*OpenAIForwardResult, error) error) error {
	finishErr := finish(result, forwardErr)
	if regionalMeterAttemptFrom(ctx) == nil {
		return forwardErr
	}
	if forwardErr != nil || finishErr != nil {
		return errors.New("regional metered request unresolved; automatic retry refused")
	}
	return nil
}

// A metered turn has one billable upstream submission. Unknown failures cannot
// be retried under a fresh identity, even if no downstream bytes were produced.
func regionalMeterAttemptFrom(ctx context.Context) *regionalMeterAttempt {
	if ctx == nil {
		return nil
	}
	if attempt, bound := ctx.Value(regionalMeterKey{}).(*regionalMeterAttempt); bound {
		return attempt
	}
	if session, ok := ctx.Value(regionalMeterSessionKey{}).(*regionalMeterSession); ok {
		return session.current.Load()
	}
	return nil
}

func regionalMeterObserveUsage(ctx context.Context, raw []byte, terminal string) {
	attempt := regionalMeterAttemptFrom(ctx)
	if attempt == nil {
		return
	}
	if terminal != "json" && terminal != "response.completed" && terminal != "response.done" {
		return
	}
	recorded := false
	defer func() {
		if !recorded && attempt.finalUsage.Load() != nil {
			attempt.terminalConflict.Store(true)
		}
	}()
	usage := gjson.GetBytes(raw, "response.usage")
	if !usage.Exists() {
		usage = gjson.GetBytes(raw, "usage")
	}
	if !usage.IsObject() {
		return
	}
	in := usage.Get("input_tokens")
	out := usage.Get("output_tokens")
	if !in.Exists() {
		in = usage.Get("prompt_tokens")
	}
	if !out.Exists() {
		out = usage.Get("completion_tokens")
	}
	if in.Type != gjson.Number || out.Type != gjson.Number {
		return
	}
	input, inputErr := strconv.ParseInt(in.Raw, 10, 32)
	output, outputErr := strconv.ParseInt(out.Raw, 10, 32)
	if inputErr != nil || outputErr != nil || input < 0 || output < 0 {
		return
	}
	for _, path := range []string{"input_tokens_details.audio_tokens", "prompt_tokens_details.audio_tokens", "output_tokens_details.audio_tokens", "completion_tokens_details.audio_tokens"} {
		if usage.Get(path).Int() != 0 {
			return
		}
	}
	measured, ok := openAIUsageFromGJSON(usage)
	if !ok {
		return
	}
	if measured.InputTokens != int(input) || measured.OutputTokens != int(output) {
		return
	}
	proof := &regionalTerminalUsage{usage: measured}
	if attempt.reservation.CachePolicy != nil {
		proof.cacheEligible = attempt.strictTerminal(raw, terminal, measured)
	}
	if !attempt.finalUsage.CompareAndSwap(nil, proof) && *attempt.finalUsage.Load() != *proof {
		attempt.terminalConflict.Store(true)
	}
	recorded = true
}

func regionalMeterValidatePayload(ctx context.Context, raw []byte) error {
	a := regionalMeterAttemptFrom(ctx)
	if a == nil {
		return nil
	}
	model := gjson.GetBytes(raw, "model").String()
	limit := gjson.GetBytes(raw, "max_output_tokens")
	if !limit.Exists() {
		limit = gjson.GetBytes(raw, "max_tokens")
	}
	fullWindow := a.fullOutputWindow && a.output == a.price.MaxOutput && !limit.Exists()
	if model != a.price.Model || (!fullWindow && (limit.Type != gjson.Number || limit.Int() <= 0 || limit.Int() > a.output)) {
		return errors.New("outbound model/output limit changed; regional request refused")
	}
	for _, field := range []string{"tools", "previous_response_id", "conversation", "service_tier"} {
		if v := gjson.GetBytes(raw, field); v.Exists() && v.Raw != "null" && v.Raw != "[]" {
			return errors.New("outbound feature has no regional cost bound")
		}
	}
	return nil
}

func regionalMeterHTTPRequest(req *http.Request) error {
	if regionalMeterAttemptFrom(req.Context()) == nil {
		return nil
	}
	if req.Body == nil {
		return errors.New("missing bounded request body")
	}
	raw, err := io.ReadAll(io.LimitReader(req.Body, 1<<20+1))
	_ = req.Body.Close()
	if err != nil {
		return err
	}
	if len(raw) > 1<<20 {
		return errors.New("bounded request too large")
	}
	req.Body = io.NopCloser(bytes.NewReader(raw))
	return regionalMeterValidatePayload(req.Context(), raw)
}

func regionalMeterBeforeSend(ctx context.Context) error {
	attempt := regionalMeterAttemptFrom(ctx)
	if attempt == nil {
		return nil
	}
	if !attempt.sent.CompareAndSwap(false, true) {
		return errors.New("metered request cannot replay upstream")
	}
	return attempt.ledger.Start(ctx, attempt.reservation.RequestID)
}

func regionalTextOutputBound(body []byte) (string, int64, error) {
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", 0, err
	}
	// All fields capable of implicit tools, media, server-side continuation,
	// tier changes or transformed requests are denied until separately bounded.
	allowed := map[string]bool{"model": true, "input": true, "messages": true, "instructions": true, "max_output_tokens": true, "max_tokens": true, "stream": true, "type": true, "store": true}
	for field := range fields {
		if !allowed[field] {
			return "", 0, errors.New("request feature has no regional cost bound")
		}
	}
	var model string
	_ = json.Unmarshal(fields["model"], &model)
	var output int64
	if raw, ok := fields["max_output_tokens"]; ok {
		if err := json.Unmarshal(raw, &output); err != nil {
			return "", 0, err
		}
	} else {
		if err := json.Unmarshal(fields["max_tokens"], &output); err != nil {
			return "", 0, err
		}
	}
	if model == "" || output <= 0 {
		return "", 0, errors.New("explicit model and output limit required")
	}
	for _, field := range []string{"input", "instructions"} {
		if raw, ok := fields[field]; ok {
			var text string
			if err := json.Unmarshal(raw, &text); err != nil {
				return "", 0, errors.New("only text input and instructions are bounded")
			}
		}
	}
	if raw, ok := fields["type"]; ok {
		var kind string
		if err := json.Unmarshal(raw, &kind); err != nil || kind != "response.create" {
			return "", 0, errors.New("only response.create has a regional cost bound")
		}
	}
	if raw, ok := fields["messages"]; ok {
		var messages []struct {
			Role    string
			Content string
		}
		d := json.NewDecoder(bytes.NewReader(raw))
		d.DisallowUnknownFields()
		if err := d.Decode(&messages); err != nil || len(messages) == 0 {
			return "", 0, errors.New("only text messages are bounded")
		}
		for _, m := range messages {
			if m.Role != "system" && m.Role != "user" && m.Role != "assistant" {
				return "", 0, errors.New("unbounded tool message")
			}
		}
	}
	return model, output, nil
}

func (s *OpenAIGatewayService) beginRegionalMeter(ctx context.Context, c *gin.Context, account *Account, body []byte) (context.Context, func(*OpenAIForwardResult, error) error, error) {
	noop := func(*OpenAIForwardResult, error) error { return nil }
	if attempt := regionalMeterAttemptFrom(ctx); attempt != nil {
		ctx = context.WithValue(ctx, regionalMeterKey{}, attempt)
		return ctx, noop, nil
	}
	if s.regionalMetering == nil {
		if s.cfg != nil && s.cfg.Runtime.RegionalAuthFile != "" {
			return ctx, nil, errors.New("regional metering unavailable")
		}
		return ctx, noop, nil
	}
	m := s.regionalMetering
	if m.Ledger == nil || m.Admit == nil {
		return ctx, nil, errors.New("regional metering dependencies unavailable")
	}
	key := getAPIKeyFromContext(c)
	if key == nil || account == nil {
		return ctx, nil, errors.New("authenticated metering identity required")
	}
	// Other adapters have automatic tools or sends outside the native boundary.
	// They need separate certified bounds before metering can accept them.
	if account.Platform != PlatformOpenAI || account.IsOpenAIPassthroughEnabled() || account.IsOpenAIAgentIdentity() || account.IsOpenAIPersonalAccessToken() || account.IsCopilotSDKEnabled() || accountHasPrismBrowser(account) || (s.pluginManager != nil && s.pluginManager.ShouldRouteOpenAIOAuth(account)) {
		return ctx, nil, errors.New("adapter does not expose a bounded regional send")
	}
	model, output, err := regionalTextOutputBound(body)
	if err != nil {
		return ctx, nil, err
	}
	if account.IsExcelBPSEnabledForModel(model) && s.excelBPSGloballyEnabled(ctx) {
		return ctx, nil, errors.New("BPS adapter has no certified regional cost bound")
	}
	r, p, err := m.Admit(ctx, key, account, body)
	if err != nil {
		return ctx, nil, err
	}
	if r.UserID != key.UserID || r.APIKeyID != key.ID || r.AccountID != account.ID || p.Model != model {
		return ctx, nil, ledger.ErrConflict
	}
	if account.Type == AccountTypeOAuth {
		output = p.MaxOutput
	}
	maximum, err := p.Maximum(output)
	if err != nil {
		return ctx, nil, err
	}
	digest := sha256.Sum256(body)
	r.Model = model
	r.PricingVersion = p.Version()
	r.Maximum = maximum
	r.PayloadSHA256 = hex.EncodeToString(digest[:])
	// The only source of this policy is the primary's own account-bound
	// snapshot. A reservation returned by admission cannot assert capability.
	r.CachePolicy, r.CacheOutputLimit = nil, 0
	if verifier, ok := m.Ledger.(ledger.CacheBillingPreparer); ok && verifier.SupportsCacheBilling(ledger.CacheBillingEventVersion) &&
		r.LeaseID == "" && !s.cfg.IsSecondary() && p.CacheRead <= p.Input {
		id, _, mode, revision := s.channelService.promptCachePolicyForRequest(ctx, c, account.ID)
		policy := ledger.CachePolicy{EventVersion: ledger.CacheBillingEventVersion, Version: ledger.CacheDecisionVersion, Policy: mode, ChannelID: id, ChannelRevision: revision, Algorithm: promptCacheShadowSimulationAlgorithm}
		if policy.Valid() {
			r.CachePolicy = &policy
			r.CacheOutputLimit = output
		}
	}
	fresh, err := m.Ledger.Reserve(ctx, r)
	if r.CachePolicy != nil && errors.Is(err, ledger.ErrCachePolicyUnavailable) {
		// The authority confirmed rollback before dispatch (e.g. the channel
		// changed since the producer snapshot). Ambiguous errors never retry.
		r.CachePolicy, r.CacheOutputLimit = nil, 0
		fresh, err = m.Ledger.Reserve(ctx, r)
	}
	if err != nil {
		return ctx, nil, err
	}
	if !fresh {
		return ctx, nil, ledger.ErrAlreadyDispatched
	}
	attempt := &regionalMeterAttempt{ledger: m.Ledger, reservation: r, price: p, output: output, fullOutputWindow: account.Type == AccountTypeOAuth, streamRequested: gjson.GetBytes(body, "stream").Type == gjson.True}
	ctx = context.WithValue(ctx, regionalMeterKey{}, attempt)
	finish := func(result *OpenAIForwardResult, forwardErr error) error {
		if result != nil {
			if result.CacheBilling == nil {
				attachCacheBilling(ctx, result)
			}
			result.RegionalMetered = true
		}
		if !attempt.sent.Load() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			return m.Ledger.CancelBeforeStart(cleanup, r.RequestID)
		}
		return attempt.finish(ctx, result, forwardErr)
	}
	return ctx, finish, nil
}

// wrapRegionalWSTurns installs the same durable boundary on every real ingress
// turn. A lost/failed turn remains held; a replay of the same turn is rejected.
func (s *OpenAIGatewayService) wrapRegionalWSTurns(ctx context.Context, c *gin.Context, account *Account, first []byte, hooks *OpenAIWSIngressHooks) (context.Context, *OpenAIWSIngressHooks, func(), error) {
	if s.regionalMetering == nil {
		if s.cfg != nil && s.cfg.Runtime.RegionalAuthFile != "" {
			return ctx, nil, nil, errors.New("regional metering unavailable")
		}
		return ctx, hooks, func() {}, nil
	}
	session := &regionalMeterSession{}
	var mu sync.Mutex
	type wsTurnMeter struct {
		attempt *regionalMeterAttempt
		finish  func(*OpenAIForwardResult, error) error
	}
	finishes := map[int]wsTurnMeter{}
	seen := map[int]bool{}
	prepare := func(turn int, payload []byte) error {
		mu.Lock()
		defer mu.Unlock()
		if seen[turn] || len(finishes) > 0 {
			return ledger.ErrAlreadyDispatched
		}
		turnCtx, finish, err := s.beginRegionalMeter(ctx, c, account, payload)
		if err != nil {
			return err
		}
		attempt, _ := turnCtx.Value(regionalMeterKey{}).(*regionalMeterAttempt)
		if attempt == nil {
			return errors.New("missing turn meter")
		}
		finishes[turn] = wsTurnMeter{attempt, finish}
		seen[turn] = true
		session.current.Store(attempt)
		return nil
	}
	if err := prepare(1, first); err != nil {
		return ctx, nil, nil, err
	}
	wrapped := OpenAIWSIngressHooks{}
	if hooks != nil {
		wrapped = *hooks
	}
	before := wrapped.BeforeRequest
	after := wrapped.AfterTurn
	cacheContext := wrapped.CacheBillingContext
	wrapped.CacheBillingContext = func(ctx context.Context, turn int) context.Context {
		if cacheContext != nil {
			ctx = cacheContext(ctx, turn)
		}
		mu.Lock()
		current := finishes[turn]
		mu.Unlock()
		return context.WithValue(ctx, regionalMeterKey{}, current.attempt)
	}
	wrapped.BeforeRequest = func(turn int, payload []byte, model string) error {
		if before != nil {
			if err := before(turn, payload, model); err != nil {
				return err
			}
		}
		if turn == 1 {
			return nil
		}
		return prepare(turn, payload)
	}
	wrapped.AfterTurn = func(turn int, result *OpenAIForwardResult, turnErr error) {
		mu.Lock()
		current := finishes[turn]
		delete(finishes, turn)
		mu.Unlock()
		if current.finish != nil {
			session.current.CompareAndSwap(current.attempt, nil)
			turnErr = errors.Join(turnErr, current.finish(result, turnErr))
		}
		if after != nil {
			after(turn, result, turnErr)
		}
	}
	cleanup := func() {
		mu.Lock()
		defer mu.Unlock()
		for turn, current := range finishes {
			_ = current.finish(nil, errors.New("websocket ended without final usage"))
			delete(finishes, turn)
		}
		session.current.Store(nil)
	}
	return context.WithValue(ctx, regionalMeterSessionKey{}, session), &wrapped, cleanup, nil
}
