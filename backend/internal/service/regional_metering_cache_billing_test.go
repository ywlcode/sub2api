//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/regional/ledger"
	"github.com/Wei-Shaw/sub2api/internal/site"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type cacheMeterTestLedger struct {
	meterTestLedger
	version       int
	prepareErr    error
	quote         *ledger.Event
	hold          ledger.Reservation
	rawAfterError *ledger.Event
}

func (l *cacheMeterTestLedger) Reserve(ctx context.Context, r ledger.Reservation) (bool, error) {
	l.hold = r
	return l.meterTestLedger.Reserve(ctx, r)
}
func (l *cacheMeterTestLedger) SupportsCacheBilling(v int) bool { return v == l.version }
func (l *cacheMeterTestLedger) PrepareCacheBilling(_ context.Context, e ledger.Event) error {
	l.quote = &e
	return l.prepareErr
}
func (l *cacheMeterTestLedger) CompleteRawAfterPrepareError(ctx context.Context, raw, proposal ledger.Event) error {
	l.rawAfterError = &proposal
	return l.Complete(ctx, raw)
}

func TestRegionalCacheBillingClientAndLedger(t *testing.T) {
	const receipt = `{"object":"response","id":"resp_regional","model":"mock-text","status":"completed","output":[],"usage":{"input_tokens":1200,"output_tokens":3,"total_tokens":1203,"input_tokens_details":{"cached_tokens":2}}}`
	const chatUsage = `{"prompt_tokens":1200,"completion_tokens":3,"total_tokens":1203,"prompt_tokens_details":{"cached_tokens":2},"prompt_cache_hit_tokens":2,"prompt_cache_miss_tokens":1198}`
	chatBody := strings.ReplaceAll(strings.Replace(cacheChatJSON, cacheChatUsage, chatUsage, 1), `"provider"`, `"mock-text"`)
	chatStream := strings.ReplaceAll(strings.Replace(cacheChatFirst+cacheChatStop+cacheChatLast+cacheChatDone, cacheChatUsage, chatUsage, 1), `"provider"`, `"mock-text"`)
	for _, tc := range []struct {
		name       string
		version    int
		lease      bool
		prepareErr error
		wire       string
		read       int
		chat       bool
		userAgent  string
	}{
		{"primary v2", 2, false, nil, receipt, 1024, false, ""},
		{"unconfirmed prepare", 2, false, errors.New("lost ACK"), receipt, 2, false, ""},
		{"old verifier", 1, false, nil, receipt, 2, false, ""},
		{"remote lease", 2, true, nil, receipt, 2, false, ""},
		{"raw alias conflict", 2, false, nil, strings.Replace(receipt, `"total_tokens":1203`, `"total_tokens":1203,"cache_read_tokens":9`, 1), 2, false, ""},
		{"chat JSON", 2, false, nil, chatBody, 1024, true, ""},
		{"chat stream", 2, false, nil, chatStream, 1024, true, ""},
		{"chat stream with remote lease", 2, true, nil, chatStream, 2, true, ""},
		{"excluded Responses", 2, false, nil, receipt, 2, false, "ZCode/5.1"},
		{"excluded chat stream", 2, false, nil, chatStream, 2, true, "claude-cli/2.1"},
		{"eligible chat stream", 2, false, nil, chatStream, 1024, true, "codex_vscode/0.163"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := &cacheMeterTestLedger{version: tc.version, prepareErr: tc.prepareErr}
			s := newOpenAIRejectedFieldTestService(&httpUpstreamRecorder{})
			s.regionalMetering = testRegionalMeter(&l.meterTestLedger)
			s.regionalMetering.Ledger = l
			admit := s.regionalMetering.Admit
			s.regionalMetering.Admit = func(ctx context.Context, k *APIKey, a *Account, b []byte) (ledger.Reservation, ledger.Price, error) {
				r, p, err := admit(ctx, k, a, b)
				p.MaxInput = 2048
				if tc.lease {
					r.LeaseID = "remote"
				}
				return r, p, err
			}
			account := newOpenAIRejectedFieldTestAccount()
			s.channelService = &ChannelService{}
			s.channelService.promptCacheShadowPolicy.snapshot.Store(&upstreamPromptCacheShadowSnapshot{loadedAt: time.Now(), accounts: map[int64]UpstreamChannelPromptCacheShadowAccount{account.ID: {AccountID: account.ID, ChannelID: 11, Revision: 1, Mode: PromptCacheBillingModeMaxCache}}})
			ctx, trace := cacheBillingWireTestContext(t, 1024)
			trace.attempt.scope.AccountID = account.ID
			trace.attempt.billing.service = s
			stream := tc.chat && strings.HasPrefix(tc.wire, "data:")
			path := "/v1/responses"
			body := []byte(`{"model":"mock-text","input":"text","max_output_tokens":10}`)
			if tc.chat {
				path = "/v1/chat/completions"
				body = []byte(`{"model":"mock-text","messages":[{"role":"user","content":"text"}],"max_tokens":10,"stream":` + strconv.FormatBool(stream) + "}")
			}
			rec := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(rec)
			c.Request = httptest.NewRequest(http.MethodPost, path, bytes.NewReader(body))
			c.Set("api_key", &APIKey{ID: 4, UserID: 5})
			if tc.userAgent != "" {
				c.Request.Header.Set("User-Agent", tc.userAgent)
				_, attempt := s.beginPromptCacheShadow(t.Context(), c, account)
				require.Equal(t, tc.read == 1024, attempt != nil && attempt.billing != nil)
				if attempt == nil {
					ctx = t.Context()
				} else {
					// Keep the deterministic 1024-token prediction in the wire fixture.
					defer attempt.finishForTest(t, nil, context.Canceled)
				}
			}
			ctx, finish, err := s.beginRegionalMeter(ctx, c, account, body)
			require.NoError(t, err)
			if tc.userAgent != "" {
				require.Equal(t, tc.read == 1024, l.hold.CachePolicy != nil)
			}
			c.Request = c.Request.WithContext(ctx)
			require.NoError(t, regionalMeterBeforeSend(ctx))
			response := newOpenAIRejectedFieldTestResponse(http.StatusOK, tc.wire)
			response.Request = c.Request
			var result *OpenAIForwardResult
			var visible gjson.Result
			switch {
			case stream:
				response.Header.Set("Content-Type", "text/event-stream")
				result, err = s.streamRawChatCompletions(c, response, account, "mock-text", "mock-text", "mock-text", nil, nil, time.Now(), 100)
				forEachOpenAISSEFrame(rec.Body.String(), func(_ string, payload []byte) {
					if count := gjson.GetBytes(payload, "usage.prompt_tokens_details.cached_tokens"); count.Exists() {
						visible = count
					}
				})
			case tc.chat:
				result, err = s.bufferRawChatCompletions(c, response, account, "mock-text", "mock-text", "mock-text", nil, nil, time.Now())
				visible = gjson.GetBytes(rec.Body.Bytes(), "usage.prompt_tokens_details.cached_tokens")
			default:
				var forward *openaiNonStreamingResult
				forward, err = s.handleNonStreamingResponse(ctx, response, c, account, "mock-text", "mock-text")
				require.NoError(t, err)
				result = &OpenAIForwardResult{Usage: *forward.usage}
				visible = gjson.GetBytes(rec.Body.Bytes(), "usage.input_tokens_details.cached_tokens")
			}
			require.NoError(t, err)
			require.True(t, visible.Exists())
			require.EqualValues(t, tc.read, visible.Int())
			require.Equal(t, 2, result.Usage.CacheReadInputTokens, "provider receipt stays raw")
			require.EqualValues(t, 2_068_000, l.hold.Maximum)
			require.Zero(t, l.completed, "preparation cannot debit money")
			require.NoError(t, finish(result, nil))
			require.True(t, result.RegionalMetered)
			require.Zero(t, trace.Calls, "ordinary settlement must be bypassed")
			require.EqualValues(t, 1198, l.event.InputTokens, "ledger keeps raw ordinary input")
			require.EqualValues(t, 2, l.event.CacheReadTokens)
			if tc.read == 1024 {
				require.Equal(t, *l.quote, l.event)
				require.EqualValues(t, 182_000, l.event.Usage.Charge)
				require.EqualValues(t, 1_204_000, l.event.CacheBilling.UpstreamCharge)
				require.Equal(t, 1024, result.CacheBilling.Effective.CacheReadInputTokens)
				require.NoError(t, finish(nil, context.Canceled))
				require.Equal(t, *l.quote, l.event, "disconnected retry retains exact timestamp and price")
			} else {
				require.Nil(t, l.event.CacheBilling)
				require.Equal(t, 1, l.event.Usage.SchemaVersion)
				require.EqualValues(t, 1_204_000, l.event.Usage.Charge)
				if tc.userAgent != "" {
					require.Nil(t, result.CacheBilling)
				} else {
					require.False(t, result.CacheBilling.Applied)
				}
				if tc.prepareErr != nil {
					require.Equal(t, l.quote, l.rawAfterError)
				} else {
					require.Nil(t, l.quote)
				}
			}
		})
	}
}

func TestRegionalCacheBillingMissingContextAndSecondary(t *testing.T) {
	ctx := context.Background()
	s := &OpenAIGatewayService{cfg: &config.Config{}}
	handled, reason := regionalCacheBillingGate(ctx, s, OpenAIUsage{}, nil, nil)
	require.False(t, handled)
	require.Empty(t, reason)
	s.cfg.Runtime.RegionalFundsFile = "configured"
	handled, reason = regionalCacheBillingGate(ctx, s, OpenAIUsage{}, nil, nil)
	require.True(t, handled)
	require.NotEmpty(t, reason)
	s.cfg.Runtime.RegionalFundsFile = ""
	s.cfg.Site.Mode = site.Secondary
	handled, reason = regionalCacheBillingGate(ctx, s, OpenAIUsage{}, nil, nil)
	require.True(t, handled)
	require.NotEmpty(t, reason)
}

func TestRegionalCacheBillingRefusesUnprovenDiscount(t *testing.T) {
	const receipt = `{"object":"response","model":"m","status":"completed","usage":{"input_tokens":20,"output_tokens":3,"total_tokens":23,"input_tokens_details":{"cached_tokens":2}}}`
	for name, mutate := range map[string]func(context.Context, *regionalMeterAttempt, *OpenAIForwardResult, *CacheBillingDecision){
		"not started": func(_ context.Context, a *regionalMeterAttempt, _ *OpenAIForwardResult, _ *CacheBillingDecision) {
			a.sent.Store(false)
		},
		"no receipt": func(_ context.Context, a *regionalMeterAttempt, _ *OpenAIForwardResult, _ *CacheBillingDecision) {
			a.finalUsage.Store(nil)
		},
		"contradictory receipts": func(ctx context.Context, _ *regionalMeterAttempt, _ *OpenAIForwardResult, _ *CacheBillingDecision) {
			regionalMeterObserveUsage(ctx, []byte(strings.Replace(receipt, `"cached_tokens":2`, `"cached_tokens":3`, 1)), "json")
		},
		"wire summary changed": func(_ context.Context, _ *regionalMeterAttempt, r *OpenAIForwardResult, _ *CacheBillingDecision) {
			r.Usage.InputTokens++
		},
		"source model changed": func(_ context.Context, _ *regionalMeterAttempt, r *OpenAIForwardResult, _ *CacheBillingDecision) {
			r.UpstreamResponseModel = "other"
		},
		"result was canceled": func(_ context.Context, _ *regionalMeterAttempt, r *OpenAIForwardResult, _ *CacheBillingDecision) {
			r.ClientDisconnect = true
		},
		"foreign account": func(_ context.Context, _ *regionalMeterAttempt, _ *OpenAIForwardResult, d *CacheBillingDecision) {
			d.AccountID++
		},
		"foreign revision": func(_ context.Context, _ *regionalMeterAttempt, _ *OpenAIForwardResult, d *CacheBillingDecision) {
			d.ChannelRevision++
		},
		"rewritten evidence": func(_ context.Context, _ *regionalMeterAttempt, _ *OpenAIForwardResult, d *CacheBillingDecision) {
			d.Upstream = d.Effective
		},
		"discounts output": func(_ context.Context, _ *regionalMeterAttempt, _ *OpenAIForwardResult, d *CacheBillingDecision) {
			d.Effective.OutputTokens--
		},
		"forged prediction": func(_ context.Context, _ *regionalMeterAttempt, _ *OpenAIForwardResult, d *CacheBillingDecision) {
			*d.SimulatedCacheReadTokens++
		},
	} {
		t.Run(name, func(t *testing.T) {
			l := &cacheMeterTestLedger{version: 2}
			price := ledger.Price{Model: "m", Input: 1_000_000_000, Output: 2_000_000_000, MaxInput: 100, MaxOutput: 10}
			maximum, err := price.Maximum(7)
			require.NoError(t, err)
			policy := ledger.CachePolicy{EventVersion: 2, Version: 1, Policy: "max_cache", ChannelID: 11, ChannelRevision: 1, Algorithm: "anchor_latest_v1"}
			a := &regionalMeterAttempt{ledger: l, price: price, output: 7, reservation: ledger.Reservation{RequestID: "req", AccountID: 4, Model: price.Model, PricingVersion: price.Version(), Maximum: maximum, CachePolicy: &policy, CacheOutputLimit: 7}}
			ctx := context.WithValue(context.Background(), regionalMeterKey{}, a)
			a.sent.Store(true)
			regionalMeterObserveUsage(ctx, []byte(receipt), "json")
			proof := a.finalUsage.Load()
			require.NotNil(t, proof)
			require.True(t, proof.cacheEligible)
			raw := proof.usage
			r := &OpenAIForwardResult{Usage: raw}
			simulated := 12
			d := &CacheBillingDecision{Version: policy.Version, Policy: policy.Policy, ChannelID: policy.ChannelID, ChannelRevision: policy.ChannelRevision, AccountID: 4, Algorithm: policy.Algorithm, Upstream: raw, Effective: raw, SimulatedCacheReadTokens: &simulated, Applied: true}
			d.Effective.CacheReadInputTokens = simulated
			mutate(ctx, a, r, d)
			handled, reason := regionalCacheBillingGate(ctx, &OpenAIGatewayService{}, raw, r, d)
			require.True(t, handled)
			require.NotEmpty(t, reason)
			require.Nil(t, l.quote)
			r.CacheBilling = d
			require.Error(t, a.finish(ctx, r, nil), "an unprepared applied decision cannot settle")
			require.Zero(t, l.completed)
		})
	}
}

func TestRegionalCacheBillingWebSocketBindsEachTurn(t *testing.T) {
	l := &meterTestLedger{}
	s := &OpenAIGatewayService{regionalMetering: testRegionalMeter(l)}
	body := []byte(`{"type":"response.create","model":"mock-text","input":"text","max_output_tokens":10}`)
	c := newOpenAIRejectedFieldTestContext(body)
	c.Set("api_key", &APIKey{ID: 4, UserID: 5})
	ctx, hooks, cleanup, err := s.wrapRegionalWSTurns(context.Background(), c, newOpenAIRejectedFieldTestAccount(), body, nil)
	require.NoError(t, err)
	defer cleanup()
	first := hooks.CacheBillingContext(ctx, 1)
	firstAttempt := regionalMeterAttemptFrom(first)
	require.NotNil(t, firstAttempt)
	require.Nil(t, regionalMeterAttemptFrom(hooks.CacheBillingContext(ctx, 2)))
	hooks.AfterTurn(1, nil, context.Canceled)
	require.NoError(t, hooks.BeforeRequest(2, body, "mock-text"))
	second := hooks.CacheBillingContext(ctx, 2)
	secondAttempt := regionalMeterAttemptFrom(second)
	require.NotNil(t, secondAttempt)
	require.NotEqual(t, firstAttempt.reservation.RequestID, secondAttempt.reservation.RequestID)
	require.Same(t, secondAttempt, regionalMeterAttemptFrom(ctx))
	require.Nil(t, regionalMeterAttemptFrom(hooks.CacheBillingContext(ctx, 1)))
	require.Same(t, firstAttempt, regionalMeterAttemptFrom(first))
	regionalMeterObserveUsage(first, []byte(`{"usage":{"input_tokens":12,"output_tokens":2}}`), "json")
	require.Nil(t, secondAttempt.finalUsage.Load(), "a late receipt cannot authorize the active turn")
	hooks.AfterTurn(2, nil, context.Canceled)
	require.Nil(t, regionalMeterAttemptFrom(ctx))
}
