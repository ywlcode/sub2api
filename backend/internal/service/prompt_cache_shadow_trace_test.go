package service

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/pkg/promptcache"
	"github.com/Wei-Shaw/sub2api/internal/site"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
)

func beginShadowTraceHTTP(t *testing.T, svc *OpenAIGatewayService, c *gin.Context, account *Account, body []byte) *promptCacheShadowAttempt {
	t.Helper()
	ctx, attempt := svc.beginPromptCacheShadow(c.Request.Context(), c, account)
	require.NotNil(t, attempt)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", bytes.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("session_id", "TRACE_PRIVATE_session")
	req.Header.Set("conversation_id", "TRACE_PRIVATE_conversation")
	capturePromptCacheShadowHTTP(req)
	return attempt
}

func TestPromptCacheShadowFullHitTraceFinish(t *testing.T) {
	svc, account, c, events := shadowTestService(t)
	svc.cfg.Site.Mode = site.Primary
	body := []byte(`{"model":"gpt-6.2-sol","input":"` + strings.Repeat("shared prefix ", 100) + `first ending"}`)
	finish := func(t *testing.T, wire []byte, r *OpenAIForwardResult) uint64 {
		t.Helper()
		attempt := beginShadowTraceHTTP(t, svc, c, account, wire)
		id := attempt.attempt.ObservationID()
		require.Positive(t, id)
		before := *r
		attempt.finish(r, nil)
		require.Equal(t, before, *r)
		return id
	}
	last := func() map[string]any { return (*events)[len(*events)-1] }
	traceOf := func(event map[string]any) *promptcache.FullHitDiagnostic {
		t.Helper()
		trace, ok := event["full_hit_trace"].(*promptcache.FullHitDiagnostic)
		require.True(t, ok, "expected a typed trace, got %T", event["full_hit_trace"])
		require.NotNil(t, trace)
		return trace
	}
	sourceID := finish(t, body, shadowTestResult())
	require.Equal(t, sourceID, last()["shadow_observation_id"])
	require.NotContains(t, last(), "full_hit_trace")

	// Hold one full hit in the same form as the async writer until later requests have committed.
	emit := svc.promptCacheShadow.emit
	var pending []zap.Field
	svc.promptCacheShadow.emit = func(fields []zap.Field) { pending = fields }
	full := shadowTestResult()
	full.Usage.CacheReadInputTokens = full.Usage.InputTokens
	fullID := finish(t, body, full)
	svc.promptCacheShadow.emit = emit

	for _, tc := range []struct {
		name, terminal string
		input, cached  int
		known          bool
		reason         string
		commit         bool
	}{
		{"failed terminal", "response.failed", 2048, 0, true, "incomplete_request", false},
		{"unknown upstream cache", "response.completed", 2048, 0, false, "upstream_cache_unknown", true},
		{"cache exceeds input", "response.completed", 2048, 2049, true, "invalid_upstream_usage", false},
		{"zero input", "response.completed", 0, 0, true, "invalid_upstream_usage", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &OpenAIForwardResult{UpstreamTerminalEvent: tc.terminal, Usage: OpenAIUsage{InputTokens: tc.input, CacheReadInputTokens: tc.cached, CacheReadKnown: tc.known}}
			id := finish(t, body, r)
			event := last()
			require.Equal(t, id, event["shadow_observation_id"])
			require.Equal(t, tc.commit, event["committed"])
			require.Equal(t, false, event["comparable"])
			require.Equal(t, tc.reason, event["skip_reason"])
			if tc.input > 0 {
				require.EqualValues(t, tc.input, event["simulated_cache_read_tokens"])
			}
			require.NotContains(t, event, "full_hit_trace")
		})
	}

	changed := bytes.Replace(body, []byte("first ending"), []byte("a different, longer ending"), 1)
	changedID := finish(t, changed, shadowTestResult())
	partial := last()
	require.Equal(t, true, partial["comparable"])
	require.Positive(t, partial["simulated_cache_read_tokens"])
	require.Less(t, partial["simulated_cache_read_tokens"], partial["input_tokens"])
	require.NotContains(t, partial, "full_hit_trace")
	finish(t, changed, shadowTestResult())
	require.Equal(t, changedID, traceOf(last()).SourceObservationID)

	emit(pending)
	require.Equal(t, fullID, last()["shadow_observation_id"])
	trace := traceOf(last())
	require.Equal(t, sourceID, trace.SourceObservationID)
	require.Equal(t, "all_local_tokens_matched", trace.Basis)
	require.Equal(t, "compared", trace.ShapeStatus)
	require.NotNil(t, trace.Delta)
}

func TestPromptCacheShadowFullHitTraceSiteModes(t *testing.T) {
	for _, mode := range []string{"", site.Standalone, site.Secondary} {
		t.Run("mode="+mode, func(t *testing.T) {
			svc, account, c, events := shadowTestService(t)
			svc.cfg.Site.Mode = mode
			if mode == site.Secondary {
				_, attempt := svc.beginPromptCacheShadow(c.Request.Context(), c, account)
				require.Nil(t, attempt)
				require.Nil(t, svc.promptCacheShadow.engine)
				require.Empty(t, *events)
				return
			}
			for range 2 {
				attempt := beginShadowTraceHTTP(t, svc, c, account, shadowTestBody())
				attempt.finish(shadowTestResult(), nil)
			}
			require.Len(t, *events, 2)
			hit := (*events)[1]
			require.Equal(t, hit["input_tokens"], hit["simulated_cache_read_tokens"])
			require.Equal(t, true, hit["comparable"])
			for _, event := range *events {
				require.NotContains(t, event, "shadow_observation_id")
				require.NotContains(t, event, "full_hit_trace")
			}
		})
	}
}

func TestPromptCacheShadowFullHitTraceObserverFile(t *testing.T) {
	svc, account, c, _ := shadowTestService(t)
	svc.cfg.Site.Mode = site.Primary
	dir := t.TempDir()
	svc.cfg.Gateway.PromptCacheShadow.LogDir = dir
	svc.promptCacheShadow.emit = nil
	t.Cleanup(svc.promptCacheShadow.close)

	const request = `{"model":"gpt-6.2-sol","instructions":"TRACE_PRIVATE_instructions","prompt_cache_key":"TRACE_PRIVATE_key","tools":[{"type":"function","name":"TRACE_PRIVATE_tool","parameters":{"type":"object","properties":{"TRACE_PRIVATE_arg":{"type":"string"}}}}],"input":[`
	const history = `{"role":"user","content":"TRACE_PRIVATE_prompt"},{"type":"compaction","encrypted_content":"TRACE_PRIVATE_cipher"}`
	const output = `{"type":"message","id":"TRACE_PRIVATE_item","role":"assistant","content":[{"type":"output_text","text":"TRACE_PRIVATE_answer"}]}`
	source := beginShadowTraceHTTP(t, svc, c, account, []byte(request+history+`]}`))
	source.captureOutput(`{"type":"response.completed","response":{"output":[` + output + `]}}`)
	seed := &OpenAIForwardResult{RequestID: "req_seed", UpstreamResponseModel: "gpt-6.2-sol", UpstreamTerminalEvent: "response.completed", Usage: OpenAIUsage{InputTokens: 8192, OutputTokens: 768}}
	before := *seed
	source.finish(seed, nil)
	require.Equal(t, before, *seed)

	// Include many new records so the writer sees a populated delta alongside the normal event fields.
	const toolPairs = 48
	var toolTurns strings.Builder
	for i := range toolPairs {
		_, _ = fmt.Fprintf(&toolTurns, `,{"type":"function_call","call_id":"call_TRACE_PRIVATE_%[1]d","name":"TRACE_PRIVATE_tool","arguments":"{\"TRACE_PRIVATE_arg\":\"value\"}"},{"type":"function_call_output","call_id":"call_TRACE_PRIVATE_%[1]d","output":"TRACE_PRIVATE_result_%[1]d"}`, i)
	}
	next := beginShadowTraceHTTP(t, svc, c, account, []byte(request+history+","+output+toolTurns.String()+`]}`))
	hit := &OpenAIForwardResult{RequestID: "req_hit", UpstreamResponseModel: "gpt-6.2-sol", UpstreamTerminalEvent: "response.completed", Usage: OpenAIUsage{InputTokens: 8704, OutputTokens: 32, CacheReadKnown: true}}
	before = *hit
	next.finish(hit, nil)
	require.Equal(t, before, *hit)
	svc.promptCacheShadow.close()
	stats := svc.promptCacheShadow.log.Snapshot()
	require.Zero(t, stats.OversizeDroppedEvents)
	require.EqualValues(t, 2, stats.WrittenEvents)

	type logRow struct {
		Message       string                         `json:"msg"`
		Instance      string                         `json:"instance_id"`
		Request       string                         `json:"request_id"`
		ObservationID uint64                         `json:"shadow_observation_id"`
		Channel       int64                          `json:"upstream_channel_id"`
		Comparable    bool                           `json:"comparable"`
		Committed     bool                           `json:"committed"`
		Simulated     int                            `json:"simulated_cache_read_tokens"`
		Upstream      *int                           `json:"upstream_cache_read_tokens"`
		Trace         *promptcache.FullHitDiagnostic `json:"full_hit_trace"`
	}
	events := make(map[string]logRow)
	files, err := filepath.Glob(filepath.Join(dir, "shadow-*.jsonl.gz"))
	require.NoError(t, err)
	for _, file := range files {
		raw, err := os.ReadFile(file)
		require.NoError(t, err)
		gz, err := gzip.NewReader(bytes.NewReader(raw))
		require.NoError(t, err)
		lines := bufio.NewScanner(gz)
		for lines.Scan() {
			require.LessOrEqual(t, len(lines.Bytes())+1, 16<<10)
			require.NotContains(t, lines.Text(), "TRACE_PRIVATE_")
			var event logRow
			require.NoError(t, json.Unmarshal(lines.Bytes(), &event))
			if event.Message == "prompt_cache.shadow" {
				events[event.Request] = event
				if event.Request == hit.RequestID {
					t.Logf("Full-hit event with ordinary observer fields: %d bytes including newline", len(lines.Bytes())+1)
				}
			}
		}
		require.NoError(t, lines.Err())
		require.NoError(t, gz.Close())
	}
	require.Len(t, events, 2)
	first, second := events[seed.RequestID], events[hit.RequestID]
	require.Equal(t, seed.RequestID, first.Request)
	require.Equal(t, hit.RequestID, second.Request)
	require.True(t, first.Committed)
	require.False(t, first.Comparable)
	require.Nil(t, first.Upstream)
	require.Nil(t, first.Trace)
	require.Positive(t, first.ObservationID)
	require.NotEmpty(t, first.Instance)
	require.Equal(t, first.Instance, second.Instance)
	require.NotEqual(t, first.ObservationID, second.ObservationID)
	require.Positive(t, second.ObservationID)
	require.EqualValues(t, 11, second.Channel)
	require.True(t, second.Comparable)
	require.True(t, second.Committed)
	require.Equal(t, hit.Usage.InputTokens, second.Simulated)
	require.NotNil(t, second.Upstream)
	require.Zero(t, *second.Upstream)
	trace := second.Trace
	require.NotNil(t, trace)
	require.Equal(t, first.ObservationID, trace.SourceObservationID)
	require.Equal(t, "partial_anchor_cap", trace.Basis)
	require.Equal(t, "input_output", trace.SourceKind)
	require.Equal(t, seed.Usage.InputTokens+seed.Usage.OutputTokens, trace.SourceAnchorValue)
	require.True(t, trace.SourceOutputIndexed)
	require.Equal(t, "compared", trace.ShapeStatus)
	require.NotNil(t, trace.Delta)
	require.Equal(t, 1, trace.Delta.MatchedOutputBlocks)
	require.Equal(t, 2*toolPairs, trace.Delta.CurrentBlocks-trace.Delta.SourceInputBlocks-trace.Delta.SourceOutputBlocks)
	require.NotEmpty(t, trace.Delta.Blocks)
}
