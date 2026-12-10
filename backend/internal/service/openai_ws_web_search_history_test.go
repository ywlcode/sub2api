package service

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	coderws "github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestProxyResponsesWebSocketFromClientRemovesInvalidWebSearchHistory(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cfg := &config.Config{}
	cfg.Security.URLAllowlist.Enabled = false
	cfg.Security.URLAllowlist.AllowInsecureHTTP = true
	cfg.Gateway.OpenAIWS.Enabled = true
	cfg.Gateway.OpenAIWS.OAuthEnabled = true
	cfg.Gateway.OpenAIWS.APIKeyEnabled = true
	cfg.Gateway.OpenAIWS.ResponsesWebsocketsV2 = true
	cfg.Gateway.OpenAIWS.MaxConnsPerAccount = 1
	cfg.Gateway.OpenAIWS.MinIdlePerAccount = 0
	cfg.Gateway.OpenAIWS.MaxIdlePerAccount = 1
	cfg.Gateway.OpenAIWS.QueueLimitPerConn = 8
	cfg.Gateway.OpenAIWS.DialTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.ReadTimeoutSeconds = 3
	cfg.Gateway.OpenAIWS.WriteTimeoutSeconds = 3

	captureConn := &openAIWSCaptureConn{events: [][]byte{
		[]byte(`{"type":"response.completed","response":{"id":"resp_web_search_history","model":"gpt-5.1","usage":{"input_tokens":1,"output_tokens":1}}}`),
	}}
	captureDialer := &openAIWSCaptureDialer{conn: captureConn}
	pool := newOpenAIWSConnPool(cfg)
	pool.setClientDialerForTest(captureDialer)
	svc := &OpenAIGatewayService{
		cfg:              cfg,
		httpUpstream:     &httpUpstreamRecorder{},
		cache:            &stubGatewayCache{},
		openaiWSResolver: NewOpenAIWSProtocolResolver(cfg),
		toolCorrector:    NewCodexToolCorrector(),
		openaiWSPool:     pool,
	}
	account := &Account{
		ID: 116, Name: "web-search-history-ws-fixture", Platform: PlatformOpenAI,
		Type: AccountTypeAPIKey, Status: StatusActive, Schedulable: true, Concurrency: 1,
		Credentials: map[string]any{"api_key": "sk-test"},
		Extra:       map[string]any{"responses_websockets_v2_enabled": true},
	}

	serverErrCh := make(chan error, 1)
	wsServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := coderws.Accept(w, r, &coderws.AcceptOptions{CompressionMode: coderws.CompressionContextTakeover})
		if err != nil {
			serverErrCh <- err
			return
		}
		defer func() { _ = conn.CloseNow() }()

		recorder := httptest.NewRecorder()
		ginCtx, _ := gin.CreateTestContext(recorder)
		request := r.Clone(r.Context())
		request.Header = request.Header.Clone()
		request.Header.Set("User-Agent", "unit-test-agent/1.0")
		ginCtx.Request = request

		readCtx, cancelRead := context.WithTimeout(r.Context(), 3*time.Second)
		messageType, firstMessage, readErr := conn.Read(readCtx)
		cancelRead()
		if readErr != nil {
			serverErrCh <- readErr
			return
		}
		if messageType != coderws.MessageText && messageType != coderws.MessageBinary {
			serverErrCh <- errors.New("unsupported websocket client message type")
			return
		}
		serverErrCh <- svc.ProxyResponsesWebSocketFromClient(r.Context(), ginCtx, conn, account, "sk-test", firstMessage, nil)
	}))
	defer wsServer.Close()

	dialCtx, cancelDial := context.WithTimeout(context.Background(), 3*time.Second)
	clientConn, _, err := coderws.Dial(dialCtx, "ws"+strings.TrimPrefix(wsServer.URL, "http"), nil)
	cancelDial()
	require.NoError(t, err)
	defer func() { _ = clientConn.CloseNow() }()

	payload := `{"type":"response.create","model":"gpt-5.1","stream":false,"input":[{"type":"web_search_call","id":"ws_bad","status":"completed","action":{"type":"other","query":"stale history"}},{"type":"web_search_call","id":"ws_valid","status":"completed","action":{"type":"search","query":"valid history"}}]}`
	writeCtx, cancelWrite := context.WithTimeout(context.Background(), 3*time.Second)
	err = clientConn.Write(writeCtx, coderws.MessageText, []byte(payload))
	cancelWrite()
	require.NoError(t, err)

	readCtx, cancelRead := context.WithTimeout(context.Background(), 3*time.Second)
	_, event, readErr := clientConn.Read(readCtx)
	cancelRead()
	require.NoError(t, readErr)
	require.Equal(t, "resp_web_search_history", gjson.GetBytes(event, "response.id").String())
	_ = clientConn.Close(coderws.StatusNormalClosure, "done")

	select {
	case serverErr := <-serverErrCh:
		require.NoError(t, serverErr)
	case <-time.After(5 * time.Second):
		t.Fatal("websocket ingress did not finish")
	}

	require.Len(t, captureConn.writes, 1)
	input := gjson.Get(requestToJSONString(captureConn.writes[0]), "input")
	require.Len(t, input.Array(), 1)
	require.Equal(t, "ws_valid", input.Array()[0].Get("id").String())
}

func TestOpenAIWSPassthroughRemovesInvalidWebSearchHistoryOnEachTurn(t *testing.T) {
	upstream := newStagedPassthroughConn()
	svc := newPassthroughLifecycleService(passthroughLifecycleConfig(), upstream)
	account := passthroughLifecycleAccount()
	svc.accountRepo = &stubOpenAIAccountRepo{accounts: []Account{*account}}
	ctx, cancel := context.WithCancel(context.Background())
	server, _ := startPassthroughLifecycleServer(t, ctx, svc, account)
	defer server.Close()
	defer cancel()
	const payload = `{"type":"response.create","model":"gpt-5.1","input":[{"type":"web_search_call","action":{"type":"other"}},{"type":"message","role":"user","content":"continue"}]}`
	client := dialPassthroughLifecycleClientWithPayload(t, server, payload)
	defer func() { _ = client.CloseNow() }()
	for turn := 1; turn <= 2; turn++ {
		if turn == 2 {
			writeCtx, cancelWrite := context.WithTimeout(ctx, 3*time.Second)
			err := client.Write(writeCtx, coderws.MessageText, []byte(payload))
			cancelWrite()
			require.NoError(t, err)
		}
		sent := requirePassthroughUpstreamWrite(t, upstream, 3*time.Second)
		items := gjson.GetBytes(sent, "input").Array()
		require.Len(t, items, 1)
		require.Equal(t, "continue", items[0].Get("content").String())
		upstream.Send(`{"type":"response.completed","response":{"id":"resp_done","model":"gpt-5.1","usage":{"input_tokens":1,"output_tokens":1}}}`)
		_, err := readPassthroughLifecycleFrame(t, client, 3*time.Second)
		require.NoError(t, err)
	}
}
