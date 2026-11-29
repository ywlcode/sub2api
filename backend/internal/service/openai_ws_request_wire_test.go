//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

type wsWireCountingInput struct {
	raw   json.RawMessage
	calls atomic.Int32
}

func (v *wsWireCountingInput) MarshalJSON() ([]byte, error) {
	v.calls.Add(1)
	return v.raw, nil
}

func TestOpenAIWSRequestSchemaDoesNotMarshalValues(t *testing.T) {
	input := &wsWireCountingInput{raw: json.RawMessage(`"text"`)}
	sizes := summarizeOpenAIWSPayloadKeySizes(map[string]any{
		"input":  input,
		"nested": []any{map[string]any{"data": input}},
		"typed":  []*wsWireCountingInput{input},
		"raw":    json.RawMessage(`{"ok":true}`),
		"number": json.Number("9007199254740993"),
	}, 0)
	require.Zero(t, input.calls.Load(), "schema diagnostics must never call a request marshaler")
	require.Equal(t, "number:16,raw:11,input:-1,nested:-1,typed:-1", sizes)
}

type wsWireProbeConn struct {
	*openAIWSCaptureConn
	mainFrame []byte
}

func (c *wsWireProbeConn) WriteJSON(ctx context.Context, value any) error {
	raw, ok := value.(json.RawMessage)
	if !ok {
		return fmt.Errorf("network received %T instead of an encoded frame", value)
	}
	// Inspect the generation storage a delayed observer can read. The prewarm
	// is deliberately borrowed, so the probe only reads it during this call.
	if !gjson.GetBytes(raw, "generate").Exists() {
		c.mainFrame = raw
	}
	return c.openAIWSCaptureConn.WriteJSON(ctx, value)
}

func TestOpenAIWSOwnedFrameMatchesNetworkEncoding(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := coderws.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer ws.CloseNow()
		for {
			kind, payload, err := ws.Read(ctx)
			if err != nil || ws.Write(ctx, kind, payload) != nil {
				return
			}
		}
	}))
	defer func() { cancel(); server.Close() }()
	socket, _, err := coderws.Dial(ctx, server.URL, nil)
	require.NoError(t, err)
	defer socket.CloseNow()
	client := &coderOpenAIWSClientConn{conn: socket}
	value := map[string]any{"input": "<>&你好\u2028", "n": json.Number("9007199254740993")}
	var buf bytes.Buffer
	require.NoError(t, json.NewEncoder(&buf).Encode(value))
	for _, bound := range []bool{false, true} {
		if bound {
			client.timezoneBinding = &requestTimezoneBinding{service: &OpenAIGatewayService{}}
		}
		for _, accelerated := range []bool{false, true} {
			frame := openAIWSPreparedJSON(buf.Bytes())
			var baseline any = value
			if accelerated {
				baseline = frame
			} else {
				frame = (&openAIWSConn{ws: client}).mapFrame(frame)
			}
			require.NoError(t, client.WriteJSON(ctx, baseline))
			_, expected, err := socket.Read(ctx)
			require.NoError(t, err)
			var observed []byte
			request := openAIWSObservedRequest{raw: frame, observe: func(raw []byte) { observed = raw }}
			require.NoError(t, writeOpenAIWSRequest(ctx, client, request))
			kind, received, err := socket.Read(ctx)
			require.NoError(t, err)
			require.Equal(t, coderws.MessageText, kind)
			require.Equal(t, expected, received)
			require.Equal(t, received, observed)
			require.Same(t, &frame[0], &observed[0], "observation must not allocate a second frame")
		}
	}
}

func TestOpenAIWSNativeOwnedRequest(t *testing.T) {
	for _, accelerated := range []bool{false, true} {
		for _, observation := range []string{"off", "busy", "slow", "cold_prewarm"} {
			t.Run(fmt.Sprintf("accelerated=%t/%s", accelerated, observation), func(t *testing.T) {
				s, selected, _, _ := shadowTestService(t)
				cfg := newOpenAIWSV2TestConfig()
				cfg.Gateway.PromptCacheShadow = s.cfg.Gateway.PromptCacheShadow
				cfg.Gateway.OpenAIWS.PrewarmGenerateEnabled = observation == "cold_prewarm"
				s.cfg, s.cache = cfg, &stubGatewayCache{}
				account := wsSSETestAccount()
				account.ID = selected.ID
				rec := httptest.NewRecorder()
				c, _ := gin.CreateTestContext(rec)
				c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				entered, release := make(chan struct{}), make(chan struct{})
				markEntered := sync.OnceFunc(func() { close(entered) })
				resume := sync.OnceFunc(func() { close(release) })
				defer resume()
				s.promptCacheShadow.encode = func(model, text string) ([]uint, error) {
					markEntered()
					<-release
					return []uint{1, 2, 3}, nil
				}
				var attempt *promptCacheShadowAttempt
				if observation != "off" {
					ctx, attempt = s.beginPromptCacheShadow(ctx, c, account)
					require.NotNil(t, attempt)
					if observation == "busy" {
						occupyShadowWorkers(t, s)
					}
				}
				events := [][]byte{
					[]byte(`{"type":"response.output_text.delta","delta":"visible_ws_token"}`),
					[]byte(`{"type":"response.completed","response":{"id":"resp_main","output":[],"usage":{"input_tokens":8,"output_tokens":2}}}`),
				}
				if cfg.Gateway.OpenAIWS.PrewarmGenerateEnabled {
					events = append([][]byte{[]byte(`{"type":"response.completed","response":{"id":"resp_prewarm"}}`)}, events...)
				}
				conn := &wsWireProbeConn{openAIWSCaptureConn: &openAIWSCaptureConn{events: events}}
				s.openaiWSPool = newOpenAIWSConnPool(cfg)
				s.openaiWSPool.setClientDialerForTest(&wsSSETestDialer{conn: conn})
				t.Cleanup(s.openaiWSPool.Close)
				decision := OpenAIWSProtocolDecision{Transport: OpenAIUpstreamTransportResponsesWebsocketV2}
				if accelerated {
					decision.Reason = openAIOAuthWSSSEAccelerationReason
				}
				input := &wsWireCountingInput{raw: json.RawMessage(`"` + strings.Repeat("first <>&你好 ", 512) + `"`)}
				request := map[string]any{"model": "gpt-5.1", "stream": true, "input": input}
				done := make(chan error, 1)
				go func() {
					result, err := s.forwardOpenAIWSV2(ctx, c, account, request, "", "", "token", decision, false, true, "gpt-5.1", "gpt-5.1", time.Now(), 1, "", nil)
					attempt.finish(result, err)
					done <- err
				}()
				select {
				case err := <-done:
					require.NoError(t, err)
				case <-ctx.Done():
					resume()
					<-done
					t.Fatal("the WebSocket write or SSE delivery waited for the observer")
				}
				require.Contains(t, rec.Body.String(), "visible_ws_token")
				wantEncodes := 1
				if cfg.Gateway.OpenAIWS.PrewarmGenerateEnabled {
					wantEncodes++ // a distinct generate=false frame
				}
				require.EqualValues(t, wantEncodes, input.calls.Load())
				if observation == "slow" || observation == "cold_prewarm" {
					select {
					case <-entered:
					case <-ctx.Done():
						t.Fatal("generation did not reach the background tokenizer")
					}
				}
				if attempt != nil {
					require.Equal(t, 1, attempt.captures, "only the generation may be observed")
				}
				want := bytes.Clone(conn.mainFrame)
				require.Contains(t, gjson.GetBytes(want, "input").String(), "first <>&你好")
				clear(input.raw)
				request["input"] = strings.Repeat("other ", 2048)
				for i := 0; i < 16; i++ {
					require.NoError(t, json.NewEncoder(io.Discard).Encode(request))
				}
				require.Equal(t, want, conn.mainFrame, "observer bytes must survive map changes and encoder reuse")
				resume()
			})
		}
	}
}

func TestOpenAIWSIngressRetainsObservedWireAcrossTurns(t *testing.T) {
	for _, tc := range []struct {
		mode    string
		rewrite bool
	}{
		{OpenAIWSIngressModeCtxPool, false}, {OpenAIWSIngressModeCtxPool, true},
		{OpenAIWSIngressModePassthrough, false}, {OpenAIWSIngressModePassthrough, true},
	} {
		t.Run(fmt.Sprintf("%s/rewrite=%t", tc.mode, tc.rewrite), func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 8*time.Second)
			wire := make(chan []byte, 2)
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := coderws.Accept(w, r, &coderws.AcceptOptions{CompressionMode: coderws.CompressionContextTakeover})
				if err != nil {
					return
				}
				defer ws.CloseNow()
				for turn := 1; turn <= 2; {
					_, b, err := ws.Read(ctx)
					if err != nil {
						return
					}
					if gjson.GetBytes(b, "type").String() == "session.update" {
						continue
					}
					wire <- b
					event := fmt.Sprintf(`{"type":"response.completed","response":{"id":"resp_owned_%d","output":[],"usage":{"input_tokens":8,"output_tokens":2}}}`, turn)
					if ws.Write(ctx, coderws.MessageText, []byte(event)) != nil {
						return
					}
					turn++
				}
				<-ctx.Done()
			}))
			defer func() { cancel(); upstream.Close() }()
			cfg := passthroughLifecycleConfig()
			s := &OpenAIGatewayService{
				cfg: cfg, cache: &stubGatewayCache{},
				settingService: NewSettingService(&settingRepoStub{values: map[string]string{
					SettingKeyOpenAIRequestTimezoneEnabled: fmt.Sprint(tc.rewrite), SettingKeyOpenAIRequestTimezoneAuto: "true",
				}}, cfg),
				requestTimezoneProber: &egressTimezoneProber{probe: func(context.Context, string) (*ProxyExitInfo, int64, error) {
					return &ProxyExitInfo{IP: "127.0.0.1", Timezone: "Asia/Tokyo"}, 0, nil
				}},
			}
			s.openaiWSResolver = NewOpenAIWSProtocolResolver(s.cfg)
			s.toolCorrector = NewCodexToolCorrector()
			s.openaiWSPool = newOpenAIWSConnPool(s.cfg)
			defer s.openaiWSPool.Close()
			account := passthroughLifecycleAccount()
			account.Extra["openai_apikey_responses_websockets_v2_mode"] = tc.mode
			account.Credentials["base_url"] = upstream.URL + "/v1"
			var retained [][]byte
			var turns []int
			hooks := &OpenAIWSIngressHooks{ObserveUpstreamRequest: func(turn int, raw []byte, _ ...http.Header) {
				retained = append(retained, raw) // deliberately read only after both writes and relay exit
				turns = append(turns, turn)
			}}
			server, done := startPassthroughLifecycleServer(t, ctx, s, account, hooks)
			defer server.Close()
			body := func(marker string) string {
				return fmt.Sprintf(`{ "type": "response.create", "model":"gpt-5.1", "instructions":%q, "input":[{"role":"user","content":"<environment_context><timezone>Asia/Shanghai</timezone></environment_context>"}] }`, strings.Repeat(marker, 2048))
			}
			client := dialPassthroughLifecycleClientWithPayload(t, server, body("a"))
			defer client.CloseNow()
			for turn := 1; turn <= 2; turn++ {
				if turn == 2 {
					if tc.mode == OpenAIWSIngressModePassthrough {
						require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(`{"type":"session.update","session":{"model":"gpt-5.1"}}`)))
					}
					require.NoError(t, client.Write(ctx, coderws.MessageText, []byte(body("b"))))
				}
				_, event, err := client.Read(ctx)
				require.NoError(t, err)
				require.Equal(t, fmt.Sprintf("resp_owned_%d", turn), gjson.GetBytes(event, "response.id").String())
			}
			require.NoError(t, client.Close(coderws.StatusNormalClosure, "done"))
			select {
			case err := <-done:
				require.NoError(t, err)
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			}
			require.Equal(t, []int{1, 2}, turns)
			wantZone := "Asia/Shanghai"
			if tc.rewrite {
				wantZone = "Asia/Tokyo"
			}
			for i, marker := range []string{"a", "b"} {
				got := <-wire
				require.Equal(t, strings.Repeat(marker, 2048), gjson.GetBytes(got, "instructions").String())
				require.Contains(t, gjson.GetBytes(got, "input.0.content").String(), wantZone)
				require.Equal(t, got, retained[i], "delayed observer must see the exact post-egress message")
			}
		})
	}
}
