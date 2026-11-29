//go:build unit

package service

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

const wsCacheUsage = `{"input_tokens":5000,"output_tokens":6,"total_tokens":5006,"input_tokens_details":{"cached_tokens":3}}`

func wsCacheTerminal(id, usage string) string {
	return fmt.Sprintf(`{"type":"response.completed","response":{"id":%q,"object":"response","model":"gpt-5.1","status":"completed","output":[],"usage":%s}}`, id, usage)
}

func wsCacheEarly(id string) string {
	return fmt.Sprintf(`{"type":"response.in_progress","response":{"id":%q,"usage":%s}}`, id, wsCacheUsage)
}

func requireWSCacheEarlyFallback(t *testing.T, rec *cacheBillingWireTestDecision, result *OpenAIForwardResult) {
	t.Helper()
	require.NotNil(t, result)
	rec.finish(result)
	require.Equal(t, "nonterminal_client_usage", rec.Reason)
	require.Zero(t, rec.Calls)
	require.Equal(t, result.Usage, result.CacheBilling.Upstream)
	require.Equal(t, result.Usage, result.CacheBilling.Effective)
}

func requireWSCacheDecision(t *testing.T, rec *cacheBillingWireTestDecision, result *OpenAIForwardResult, effective int) {
	t.Helper()
	require.NotNil(t, result)
	require.NotNil(t, result.CacheBilling)
	rec.finish(result)
	require.Empty(t, rec.Reason)
	require.Equal(t, 1, rec.Calls)
	require.NotNil(t, rec.Result)
	require.True(t, rec.Result.OpenAIWSMode)
	require.Equal(t, "response.completed", rec.Result.UpstreamTerminalEvent)
	require.Same(t, rec.Result.CacheBilling, result.CacheBilling)
	require.Equal(t, 5000, result.Usage.InputTokens)
	require.Equal(t, 6, result.Usage.OutputTokens)
	require.Equal(t, 3, result.Usage.CacheReadInputTokens)
	require.Equal(t, rec.Raw, result.Usage)
	require.Equal(t, result.Usage, result.CacheBilling.Upstream)
	require.Equal(t, effective, result.CacheBilling.Effective.CacheReadInputTokens)
}

func TestOpenAIWSCacheBillingIngressTurns(t *testing.T) {
	for _, mode := range []string{OpenAIWSIngressModeCtxPool, OpenAIWSIngressModePassthrough} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			defer cancel()
			upstreamRequests := make(chan []byte, 4)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := coderws.Accept(w, r, nil)
				if err != nil {
					return
				}
				defer ws.CloseNow()
				for turn := 1; turn <= 4; {
					_, req, err := ws.Read(ctx)
					if err != nil {
						return
					}
					if gjson.GetBytes(req, "type").String() != "response.create" {
						continue
					}
					upstreamRequests <- req
					if turn > 1 {
						// A settled response arrives first on each later turn.
						// It must not reach the client, observers or raw usage parser.
						if ws.Write(ctx, coderws.MessageText, []byte(wsCacheTerminal("resp_1", wsCacheUsage))) != nil {
							return
						}
						if turn == 3 {
							if ws.Write(ctx, coderws.MessageText, []byte(wsCacheEarly("resp_1"))) != nil {
								return
							}
							if ws.Write(ctx, coderws.MessageText, []byte(wsCacheTerminal("resp_2", wsCacheUsage))) != nil {
								return
							}
						}
					}
					if turn == 2 && ws.Write(ctx, coderws.MessageText, []byte(wsCacheEarly("resp_2"))) != nil {
						return
					}
					terminal := wsCacheTerminal(fmt.Sprintf("resp_%d", turn), wsCacheUsage)
					if turn == 4 {
						if ws.Write(ctx, coderws.MessageText, []byte(`{"type":"response.created","response":{"id":"resp_4"}}`)) != nil {
							return
						}
						terminal = strings.Replace(terminal, `"id":"resp_4",`, "", 1)
					}
					if ws.Write(ctx, coderws.MessageText, []byte(terminal)) != nil {
						return
					}
					turn++
				}
				<-ctx.Done()
			}))
			defer func() { cancel(); up.Close() }()

			cfg := passthroughLifecycleConfig()
			svc := &OpenAIGatewayService{
				cfg: cfg, cache: &stubGatewayCache{}, openaiWSResolver: NewOpenAIWSProtocolResolver(cfg), toolCorrector: NewCodexToolCorrector(),
				settingService: NewSettingService(&settingRepoStub{values: map[string]string{
					SettingKeyOpenAIRequestTimezoneEnabled: "true", SettingKeyOpenAIRequestTimezoneAuto: "true",
				}}, cfg),
				requestTimezoneProber: &egressTimezoneProber{probe: func(context.Context, string) (*ProxyExitInfo, int64, error) {
					return &ProxyExitInfo{IP: "127.0.0.1", Timezone: "Asia/Tokyo"}, 0, nil
				}},
			}
			defer svc.CloseOpenAIWSPool()
			account := passthroughLifecycleAccount()
			account.Extra["openai_apikey_responses_websockets_v2_mode"] = mode
			account.Credentials["base_url"] = up.URL + "/v1"
			ctx1, rec1 := cacheBillingWireTestContext(t, 2048)
			ctx2, rec2 := cacheBillingWireTestContext(t, 52)
			ctx3, rec3 := cacheBillingWireTestContext(t, 3072)
			ctx4, rec4 := cacheBillingWireTestContext(t, 82)
			var observed []string
			var observedRequests [][]byte
			var lookup, settledTurns, requestTurns []int
			var results []*OpenAIForwardResult
			hooks := &OpenAIWSIngressHooks{
				CacheBillingContext: func(_ context.Context, turn int) context.Context {
					lookup = append(lookup, turn)
					switch turn {
					case 1:
						return ctx1
					case 2:
						return ctx2
					case 3:
						return ctx3
					case 4:
						return ctx4
					}
					return nil
				},
				ObserveUpstreamRequest: func(turn int, raw []byte, _ ...http.Header) {
					requestTurns = append(requestTurns, turn)
					observedRequests = append(observedRequests, raw)
				},
				ObserveUpstreamResponse: func(turn int, raw []byte) {
					observed = append(observed, fmt.Sprintf("%d %s", turn, raw))
				},
				AfterTurn: func(turn int, r *OpenAIForwardResult, _ error) {
					settledTurns = append(settledTurns, turn)
					results = append(results, r)
				},
			}
			done := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := coderws.Accept(w, r, nil)
				if err != nil {
					done <- err
					return
				}
				defer ws.CloseNow()
				_, first, err := ws.Read(ctx)
				if err != nil {
					done <- err
					return
				}
				c, _ := gin.CreateTestContext(httptest.NewRecorder())
				c.Request = r.Clone(ctx)
				done <- svc.proxyResponsesWebSocketTurns(svc.withRequestTimezoneEgress(ctx, account), c, ws, account, "sk-test", first, hooks)
			}))
			defer server.Close()
			request := func(turn int) string {
				return fmt.Sprintf(`{"type":"response.create","model":"gpt-5.1","instructions":"turn %d","input":[{"role":"user","content":"<environment_context><timezone>Asia/Shanghai</timezone></environment_context>"}]}`, turn)
			}
			client := dialPassthroughLifecycleClientWithPayload(t, server, request(1))
			defer client.CloseNow()
			idless := strings.Replace(wsCacheTerminal("resp_4", wsCacheUsage), `"id":"resp_4",`, "", 1)
			for turn, want := range []int{2048, 3, 3072, 3} {
				if turn > 0 {
					require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(request(turn+1))))
				}
				if turn == 1 {
					_, frame, err := client.Read(ctx)
					require.NoError(t, err)
					require.JSONEq(t, wsCacheEarly("resp_2"), string(frame))
				}
				if turn == 3 {
					_, frame, err := client.Read(ctx)
					require.NoError(t, err)
					require.JSONEq(t, `{"type":"response.created","response":{"id":"resp_4"}}`, string(frame))
				}
				_, frame, err := client.Read(ctx)
				require.NoError(t, err)
				if turn == 3 {
					require.Equal(t, idless, string(frame))
				} else {
					require.Equal(t, fmt.Sprintf("resp_%d", turn+1), gjson.GetBytes(frame, "response.id").String())
				}
				require.EqualValues(t, want, gjson.GetBytes(frame, "response.usage.input_tokens_details.cached_tokens").Int())
			}
			require.NoError(t, client.Close(coderws.StatusNormalClosure, "done"))
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.Equal(t, []int{1, 2, 3, 4}, lookup)
			require.Equal(t, []int{1, 2, 3, 4}, settledTurns)
			require.Equal(t, []int{1, 2, 3, 4}, requestTurns)
			require.Len(t, upstreamRequests, len(observedRequests))
			for i, retained := range observedRequests {
				wire := <-upstreamRequests
				require.Equal(t, fmt.Sprintf("turn %d", i+1), gjson.GetBytes(wire, "instructions").String())
				require.Contains(t, gjson.GetBytes(wire, "input.0.content").String(), "<timezone>Asia/Tokyo</timezone>")
				require.Equal(t, wire, retained, "outgoing generation for turn %d", i+1)
			}
			require.Equal(t, []string{"1 " + wsCacheTerminal("resp_1", wsCacheUsage), "2 " + wsCacheTerminal("resp_2", wsCacheUsage), "3 " + wsCacheTerminal("resp_3", wsCacheUsage), "4 " + idless}, observed)
			require.Len(t, results, 4)
			for i, result := range results {
				require.NotNil(t, result)
				require.Equal(t, fmt.Sprintf("resp_%d", i+1), result.RequestID)
				require.Equal(t, 5000, result.Usage.InputTokens)
				require.Equal(t, 3, result.Usage.CacheReadInputTokens)
			}
			requireWSCacheDecision(t, rec1, results[0], 2048)
			requireWSCacheEarlyFallback(t, rec2, results[1])
			requireWSCacheDecision(t, rec3, results[2], 3072)
			rec4.finish(results[3])
			require.Equal(t, "conflicting_or_missing_response_identity", rec4.Reason)
			require.Zero(t, rec4.Calls)
			require.Equal(t, results[3].Usage, results[3].CacheBilling.Effective)
		})
	}
}

// The transport's physical send supersedes the fixture's initial lookup. The
// mock upstream releases that frozen prediction after receiving the request.
func wsCachePublishAfterSend(rec *cacheBillingWireTestDecision) func() {
	a := rec.attempt
	job := a.job
	a.job = nil
	return sync.OnceFunc(func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.job = job
	})
}

type wsCacheTestReader struct {
	io.Reader
	publish func()
}

func (r *wsCacheTestReader) Read(b []byte) (int, error) {
	r.publish()
	return r.Reader.Read(b)
}

func TestOpenAIWSCacheBillingHTTPBridge(t *testing.T) {
	for _, tc := range []struct {
		name, usage string
		valid       bool
	}{
		{"complete", wsCacheUsage, true},
		{"early_usage", wsCacheUsage, false},
		{"conflicting_event", wsCacheUsage, false},
		{"undispatched_terminal", wsCacheUsage, false},
		{"mismatched_total", strings.Replace(wsCacheUsage, `"total_tokens":5006`, `"total_tokens":5005`, 1), false},
		{"cache_alias_conflict", strings.Replace(wsCacheUsage, `"input_tokens":`, `"cache_read_input_tokens":17,"input_tokens":`, 1), false},
		{"missing_total", strings.Replace(wsCacheUsage, `"total_tokens":5006,`, "", 1), false},
		{"missing_output", strings.Replace(wsCacheUsage, `"output_tokens":6,`, "", 1), false},
		{"duplicate_cache_before_tool_mapping", strings.Replace(wsCacheUsage, `"cached_tokens":3`, `"cached_tokens":5,"cached_tokens":3`, 1), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			turnCtx, rec := cacheBillingWireTestContext(t, 2048)
			raw := strings.Replace(wsCacheTerminal("resp_bridge", tc.usage), `"output":[]`, `"output":[{"type":"function_call","name":"exec","id":"call_1","call_id":"id_1","arguments":"{\"input\":\"hi\"}"}]`, 1)
			sse := "data: " + raw + "\n\n"
			switch tc.name {
			case "early_usage":
				sse = "data: " + wsCacheEarly("resp_bridge") + "\n\n" + sse
			case "conflicting_event":
				sse = "event: response.failed\n" + sse
			case "undispatched_terminal":
				sse = strings.TrimRight(sse, "\n")
			}
			reader := &wsCacheTestReader{strings.NewReader(sse), wsCachePublishAfterSend(rec)}
			upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(reader)}}
			svc := &OpenAIGatewayService{cfg: passthroughLifecycleConfig(), httpUpstream: upstream}
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodGet, "/v1/responses", nil)
			var observed, client []byte
			hooks := &OpenAIWSIngressHooks{
				CacheBillingContext:     func(_ context.Context, turn int) context.Context { require.Equal(t, 2, turn); return turnCtx },
				ObserveUpstreamResponse: func(turn int, frame []byte) { require.Equal(t, 2, turn); observed = frame },
			}
			payload := []byte(`{"type":"response.create","model":"gpt-5.1","tools":[{"type":"custom","name":"exec"}],"input":"hi"}`)
			result, err := svc.proxyOpenAIWSHTTPBridgeTurn(t.Context(), c, passthroughLifecycleAccount(), "sk-test", payload, len(payload), "gpt-5.1", "", "", "", "", 2, func(frame []byte) error {
				if gjson.GetBytes(frame, "type").String() == "response.in_progress" {
					require.EqualValues(t, 3, gjson.GetBytes(frame, "response.usage.input_tokens_details.cached_tokens").Int())
					return nil
				}
				require.Equal(t, raw, string(observed))
				client = frame
				return nil
			}, hooks)
			require.NoError(t, err)
			require.Equal(t, "function", gjson.GetBytes(upstream.lastBody, "tools.0.type").String())
			require.Equal(t, "custom_tool_call", gjson.GetBytes(client, "response.output.0.type").String())
			if tc.valid {
				requireWSCacheDecision(t, rec, result, 2048)
				require.EqualValues(t, 2048, gjson.GetBytes(client, "response.usage.input_tokens_details.cached_tokens").Int())
			} else if tc.name == "early_usage" {
				requireWSCacheEarlyFallback(t, rec, result)
				require.EqualValues(t, 3, gjson.GetBytes(client, "response.usage.input_tokens_details.cached_tokens").Int())
			} else {
				rec.finish(result)
				require.Zero(t, rec.Calls)
				require.NotEmpty(t, rec.Reason)
				require.False(t, result.CacheBilling.Applied)
				require.EqualValues(t, 3, gjson.GetBytes(client, "response.usage.input_tokens_details.cached_tokens").Int())
			}
		})
	}
}

type wsCacheTestConn struct {
	*openAIWSCaptureConn
	publish func()
}

func (c *wsCacheTestConn) WriteJSON(ctx context.Context, value any) error {
	err := c.openAIWSCaptureConn.WriteJSON(ctx, value)
	c.publish()
	return err
}

func TestOpenAIWSCacheBillingHTTPClient(t *testing.T) {
	for _, tc := range []struct {
		name          string
		stream, early bool
	}{
		{"sse", true, false}, {"sse_early_usage", true, true}, {"json", false, false}, {"json_hidden_usage", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := tc.stream
			ctx, rec := cacheBillingWireTestContext(t, 2048)
			event := wsCacheTerminal("resp_http", wsCacheUsage)
			frames := [][]byte{[]byte(event)}
			if tc.early {
				frames = append([][]byte{[]byte(wsCacheEarly("resp_http"))}, frames...)
			}
			conn := &wsCacheTestConn{&openAIWSCaptureConn{events: frames}, wsCachePublishAfterSend(rec)}
			svc := wsSSETestService(t, &wsSSETestDialer{conn: conn}, nil)
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)
			c.Writer.Header().Set("Content-Length", "197")
			account := wsSSETestAccount()
			body := map[string]any{"model": "gpt-5.1", "input": "hi", "stream": stream}
			result, err := svc.forwardOpenAIWSV2(ctx, c, account, body, "", "", "token", OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}, false, stream, "gpt-5.1", "gpt-5.1", time.Now(), 1, "", nil)
			require.NoError(t, err)
			want := 2048
			if tc.early && stream {
				want = 3
				requireWSCacheEarlyFallback(t, rec, result)
			} else {
				requireWSCacheDecision(t, rec, result, 2048)
			}
			require.Empty(t, w.Result().Header.Get("Content-Length"))
			text := w.Body.String()
			path := "usage.input_tokens_details.cached_tokens"
			if stream {
				require.True(t, strings.HasPrefix(text, "data: "))
				lines := strings.Split(strings.TrimSpace(text), "\n\n")
				if tc.early {
					require.Len(t, lines, 2)
					require.JSONEq(t, wsCacheEarly("resp_http"), strings.TrimPrefix(lines[0], "data: "))
				}
				text = strings.TrimPrefix(lines[len(lines)-1], "data: ")
				path = "response." + path
			}
			require.EqualValues(t, want, gjson.Get(text, path).Int())
		})
	}
}

func TestOpenAIWSSettledResponsesAcrossLeases(t *testing.T) {
	first := []byte(wsCacheTerminal("resp_1", wsCacheUsage))
	second := []byte(wsCacheTerminal("resp_2", wsCacheUsage))
	third := []byte(wsCacheTerminal("resp_3", wsCacheUsage))
	physical := newOpenAIWSConn("physical", 7, &openAIWSCaptureConn{events: [][]byte{
		first, second,
		[]byte(`{"type":"response.output_text.delta","response_id":"resp_1","delta":"first client content"}`),
		first, second, third,
	}}, nil)
	defer physical.close()
	physical.settledResponses.setEnabled(true)

	for _, want := range [][]byte{first, second, third} {
		require.True(t, physical.tryAcquire())
		lease := &openAIWSConnLease{conn: physical, accountID: 7}
		frame, err := lease.ReadMessageWithContextTimeout(t.Context(), time.Second)
		require.NoError(t, err)
		require.Equal(t, want, frame)
		physical.settledResponses.rememberTerminal(frame)
		lease.Release()
	}
}

func TestOpenAIWSSettledResponseHistoryBoundDoesNotRetireConnection(t *testing.T) {
	ctx := t.Context()
	upstream := &openAIWSCaptureConn{}
	physical := newOpenAIWSConn("physical", 7, upstream, nil)
	defer physical.close()
	dedicated := &openAIWSHistoryFrameConn{FrameConn: upstream}
	for _, history := range []*openAIWSSettledResponses{&physical.settledResponses, &dedicated.settled} {
		history.setEnabled(true)
		for i := range openAIWSSettledResponseLimit {
			history.remember(fmt.Sprintf("resp_%d", i))
		}
		history.remember("resp_beyond_limit")
		require.Len(t, history.ids, openAIWSSettledResponseLimit)
		require.False(t, history.stale([]byte(wsCacheTerminal("resp_0", wsCacheUsage))), "the oldest digest is evicted from the bounded FIFO")
		require.True(t, history.stale([]byte(wsCacheTerminal("resp_beyond_limit", wsCacheUsage))))
	}
	request := []byte(`{"type":"response.create","model":"gpt-5.1"}`)
	require.True(t, physical.tryAcquire(), "a full bounded history does not retire a pooled socket")
	physical.release()
	require.NoError(t, physical.writeJSON(request, ctx))
	require.NoError(t, dedicated.WriteFrame(ctx, coderws.MessageText, request))
	require.Len(t, upstream.writes, 2)
}

func TestOpenAIWSSettledResponseUnknownIdentityPassesThrough(t *testing.T) {
	for _, tc := range []struct{ name, frame string }{
		{"truncated", `{"type":"response.completed","response":{"id":"resp_1","usage":`},
		{"idless", `{"type":"response.completed","response":{"usage":{}}}`},
		{"non_string", `{"type":"response.completed","response":{"id":1}}`},
		{"duplicate_key", `{"type":"response.completed","response":{"id":"resp_1","i\u0064":"resp_new"}}`},
		{"alias_conflict", `{"type":"response.completed","response":{"id":"resp_1"},"response_id":"resp_new"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := []byte(tc.frame)
			upstream := &openAIWSCaptureConn{events: [][]byte{original}}
			c := &openAIWSHistoryFrameConn{FrameConn: upstream}
			c.settled.setEnabled(true)
			c.settled.remember("resp_1")
			_, got, err := c.ReadFrame(t.Context())
			require.NoError(t, err)
			require.Equal(t, original, got)
			c.settled.rememberTerminal(got)
			require.Len(t, c.settled.ids, 1)

			// The same frame on an unused connection cannot seed a false ID.
			var fresh openAIWSSettledResponses
			fresh.rememberTerminal(original)
			require.Empty(t, fresh.ids)
		})
	}
}

func TestOpenAIWSSettledResponseFilteringIsProjectionScoped(t *testing.T) {
	frame := []byte(wsCacheTerminal("resp_prior", wsCacheUsage))
	var history openAIWSSettledResponses
	history.setEnabled(true)
	history.rememberTerminal(frame)
	require.True(t, history.stale(frame), "a late duplicate is hidden after a projected response")

	history.setEnabled(false)
	require.False(t, history.stale(frame), "upstream billing passes every frame through unchanged")
	require.Empty(t, history.ids, "switching modes clears old response IDs")

	history.setEnabled(true)
	history.remember("resp_prior")
	mixed := append(append([]byte(nil), frame...), []byte(wsCacheTerminal("resp_new", wsCacheUsage))...)
	require.False(t, history.stale(mixed), "mixed stale and new documents must be delivered as one unchanged frame")

	unknown := []byte(`{"type":"response.completed","response":{"usage":{}}}`)
	history.rememberTerminal(unknown)
	require.False(t, history.stale(unknown), "an ID-less terminal cannot hide later frames")
}
