//go:build unit

package service

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/Wei-Shaw/sub2api/internal/pkg/apicompat"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

// requireReturnsWithin 在 limit 内等待 fn 返回；上游挂住且读循环不理会
// stream_data_interval_timeout 时，测试以失败结束而不是一直挂起。
func requireReturnsWithin(t *testing.T, limit time.Duration, fn func()) time.Duration {
	t.Helper()
	start := time.Now()
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	select {
	case <-done:
		return time.Since(start)
	case <-time.After(limit):
		t.Fatalf("stream did not end within %s; stream_data_interval_timeout was not applied", limit)
		return 0
	}
}

// newHangingUpstreamBody 返回先写出 frames、随后既不发数据也不断连的上游 body。
func newHangingUpstreamBody(t *testing.T, frames string) io.ReadCloser {
	t.Helper()
	pr, pw := io.Pipe()
	t.Cleanup(func() { _ = pw.Close() })
	if frames != "" {
		go func() { _, _ = io.WriteString(pw, frames) }()
	}
	return pr
}

func ccIdleTimeoutTestConfig(intervalSeconds int) *config.Config {
	cfg := rawChatCompletionsTestConfig()
	cfg.Gateway.StreamDataIntervalTimeout = intervalSeconds
	return cfg
}

func TestScanCCStream_IdleTimeoutEndsHungStream(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		frames := `data: {"id":"chatcmpl_idle","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"he"},"finish_reason":null}]}` + "\n\n" +
			`data: {"id":"chatcmpl_idle","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}` + "\n\n"
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: newHangingUpstreamBody(t, frames)}
		svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1)}

		var st ccStreamScanState
		emitted := 0
		elapsed := requireReturnsWithin(t, 10*time.Second, func() {
			st = svc.scanCCStream(c, resp, rawChatCompletionsTestAccount(), "deepseek-v4-pro", "test cc stream", "rid_idle", time.Now(),
				func(*apicompat.ChatCompletionsChunk) { emitted++ }, nil)
		})

		require.GreaterOrEqual(t, elapsed, 900*time.Millisecond, "do not shorten the configured idle interval")
		require.ErrorIs(t, st.Err, errAnthropicNativeStreamIdle)
		require.False(t, st.SawDone)
		require.Equal(t, 2, emitted)
		require.Equal(t, 4, st.Usage.InputTokens, "usage observed before the stall must be kept")
		require.Equal(t, 1, st.Usage.OutputTokens)
		require.NotNil(t, st.FirstTokenMs)
	})
}

// 数据持续到达时间隔计时器逐行重置，总时长超过间隔的慢流不得被截断。
func TestScanCCStream_IdleTimeoutResetsOnEachLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gin.SetMode(gin.TestMode)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", nil)

		pr, pw := io.Pipe()
		go func() {
			defer func() { _ = pw.Close() }()
			for _, part := range []string{"a", "b", "c", "d"} {
				if _, err := io.WriteString(pw, rawStreamFlushTestEvent(part)); err != nil {
					return
				}
				time.Sleep(400 * time.Millisecond)
			}
			_, _ = io.WriteString(pw, "data: [DONE]\n\n")
		}()
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}, Body: pr}
		svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1)}

		var st ccStreamScanState
		emitted := 0
		requireReturnsWithin(t, 10*time.Second, func() {
			st = svc.scanCCStream(c, resp, rawChatCompletionsTestAccount(), "gpt-5.4", "test cc stream", "rid_alive", time.Now(),
				func(*apicompat.ChatCompletionsChunk) { emitted++ }, nil)
		})

		require.NoError(t, st.Err)
		require.True(t, st.SawDone)
		require.Equal(t, 4, emitted)
	})
}

// Responses → CC 回退：上游输出过一段后挂住，必须在间隔超时后结束，
// 不补发 response.completed，且已收到的 usage 随结果带回计费。
func TestForwardResponses_ChatFallbackStreamIdleTimeoutSkipsFinalize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gin.SetMode(gin.TestMode)

		body := []byte(`{"model":"gpt-5.4","input":"hello","stream":true}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		frames := strings.Join([]string{
			`data: {"id":"chatcmpl_idle","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`,
			"",
			`data: {"id":"chatcmpl_idle","object":"chat.completion.chunk","model":"gpt-5.4","choices":[{"index":0,"delta":{"content":"he"},"finish_reason":null}]}`,
			"",
			`data: {"id":"chatcmpl_idle","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":1,"total_tokens":5}}`,
			"",
			"",
		}, "\n")
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_resp_chat_idle"}},
			Body:       newHangingUpstreamBody(t, frames),
		}}
		svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1), httpUpstream: upstream}

		var result *OpenAIForwardResult
		var err error
		requireReturnsWithin(t, 10*time.Second, func() {
			result, err = svc.Forward(context.Background(), c, forceChatResponsesFallbackAccount(), body)
		})

		require.Error(t, err)
		require.True(t, errors.Is(err, errAnthropicNativeStreamIdle), "got %v", err)
		require.Contains(t, err.Error(), "stream usage incomplete")
		require.NotNil(t, result)
		require.Equal(t, 4, result.Usage.InputTokens)
		require.Equal(t, 1, result.Usage.OutputTokens)
		out := rec.Body.String()
		require.Contains(t, out, `"delta":"he"`)
		require.NotContains(t, out, "event: response.completed")
	})
}

// 上游 200 后一个字节都不发也不断连：间隔超时后响应头仍未提交，应换号重试。
func TestForwardAsRawChatCompletions_StreamIdleBeforeOutputTriggersFailover(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gin.SetMode(gin.TestMode)

		body := []byte(`{"model":"deepseek-v4-pro","messages":[{"role":"user","content":"hello"}],"stream":true}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_idle_pre"}},
			Body:       newHangingUpstreamBody(t, ""),
		}}
		svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1), httpUpstream: upstream}

		var result *OpenAIForwardResult
		var err error
		elapsed := requireReturnsWithin(t, 10*time.Second, func() {
			result, err = svc.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
		})

		require.GreaterOrEqual(t, elapsed, 900*time.Millisecond, "do not shorten the configured idle interval")
		require.Nil(t, result)
		var failoverErr *UpstreamFailoverError
		require.ErrorAs(t, err, &failoverErr)
		require.Equal(t, http.StatusBadGateway, failoverErr.StatusCode)
		require.True(t, failoverErr.ShouldRetryNextAccount())
		require.False(t, c.Writer.Written(), "换号重试前不得提交 200 响应头")
		require.Empty(t, rec.Body.String())
	})
}

// 已向客户端写出内容后上游挂住：不能再 failover，按带类型的上游读错误结束，
// handler 据此补发 SSE error 帧；已写出的内容与首 token 时延保留。
func TestForwardAsRawChatCompletions_StreamIdleAfterOutputFailsRequest(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gin.SetMode(gin.TestMode)

		body := []byte(`{"model":"deepseek-v4-pro","messages":[{"role":"user","content":"hello"}],"stream":true}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		frames := `data: {"id":"chatcmpl_idle","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"half an ans"},"finish_reason":null}]}` + "\n\n"
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_idle_post"}},
			Body:       newHangingUpstreamBody(t, frames),
		}}
		svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1), httpUpstream: upstream}

		var result *OpenAIForwardResult
		var err error
		requireReturnsWithin(t, 10*time.Second, func() {
			result, err = svc.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
		})

		require.Error(t, err)
		require.ErrorIs(t, err, errAnthropicNativeStreamIdle)
		var failoverErr *UpstreamFailoverError
		require.False(t, errors.As(err, &failoverErr), "已写出语义字节后不得再 failover")
		_, _, ok := OpenAIUpstreamStreamReadErrorDetails(err)
		require.True(t, ok)
		require.NotNil(t, result)
		require.NotNil(t, result.FirstTokenMs)
		require.Contains(t, rec.Body.String(), `"content":"half an ans"`)
		require.NotContains(t, rec.Body.String(), "data: [DONE]")
	})
}

// 终止信号（finish_reason + usage）已到、上游只是不关连接：间隔超时后按正常收流计费。
func TestForwardAsRawChatCompletions_StreamIdleAfterTerminalChunkKeepsUsage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gin.SetMode(gin.TestMode)

		body := []byte(`{"model":"deepseek-v4-pro","messages":[{"role":"user","content":"hello"}],"stream":true}`)
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")

		frames := `data: {"id":"chatcmpl_idle","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[{"index":0,"delta":{"content":"done"},"finish_reason":"stop"}]}` + "\n\n" +
			`data: {"id":"chatcmpl_idle","object":"chat.completion.chunk","model":"deepseek-v4-pro","choices":[],"usage":{"prompt_tokens":4,"completion_tokens":3,"total_tokens":7}}` + "\n\n"
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "x-request-id": []string{"rid_idle_terminal"}},
			Body:       newHangingUpstreamBody(t, frames),
		}}
		svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1), httpUpstream: upstream}

		var result *OpenAIForwardResult
		var err error
		requireReturnsWithin(t, 10*time.Second, func() {
			result, err = svc.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
		})

		require.NoError(t, err)
		require.NotNil(t, result)
		require.Equal(t, 4, result.Usage.InputTokens)
		require.Equal(t, 3, result.Usage.OutputTokens)
		require.Contains(t, rec.Body.String(), `"content":"done"`)
	})
}

// 启用间隔上限时，数据持续到达的慢流不得被截断，且已到达的事件照常 flush 给客户端。
func TestForwardAsRawChatCompletions_StreamIdleTimeoutResetsOnData(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gin.SetMode(gin.TestMode)

		body := []byte(`{"model":"gpt-5.4","messages":[{"role":"user","content":"hello"}],"stream":true}`)
		w := &flushCountingRecorder{ResponseRecorder: httptest.NewRecorder()}
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))

		pr, pw := io.Pipe()
		go func() {
			defer func() { _ = pw.Close() }()
			for _, part := range []string{"a", "b", "c", "d"} {
				if _, err := io.WriteString(pw, rawStreamFlushTestEvent(part)); err != nil {
					return
				}
				time.Sleep(400 * time.Millisecond)
			}
			_, _ = io.WriteString(pw, `data: {"id":"chatcmpl_f","object":"chat.completion.chunk","model":"gpt-5.4","choices":[],"usage":{"prompt_tokens":3,"completion_tokens":4,"total_tokens":7}}`+"\n\n"+"data: [DONE]\n\n")
		}()
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       pr,
		}}
		svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1), httpUpstream: upstream}

		var result *OpenAIForwardResult
		var err error
		requireReturnsWithin(t, 10*time.Second, func() {
			result, err = svc.forwardAsRawChatCompletions(context.Background(), c, rawChatCompletionsTestAccount(), body, "")
		})

		require.NoError(t, err)
		require.Equal(t, 4, result.Usage.OutputTokens)
		for _, part := range []string{"a", "b", "c", "d"} {
			require.Contains(t, w.Body.String(), `"content":"`+part+`"`)
		}
		require.Contains(t, w.Body.String(), "data: [DONE]")
		require.GreaterOrEqual(t, w.flushes, 4, "each event must be flushed before waiting for the next upstream read")
	})
}

func TestForwardMessages_ChatFallbackStreamIdleTimeoutSkipsFinalize(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		body := []byte(`{"model":"gpt-5.4","max_tokens":8,"messages":[{"role":"user","content":"hello"}],"stream":true}`)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(body))
		c.Request.Header.Set("Content-Type", "application/json")
		upstream := &httpUpstreamRecorder{resp: &http.Response{
			StatusCode: http.StatusOK, Header: http.Header{"Content-Type": []string{"text/event-stream"}},
			Body: newHangingUpstreamBody(t, rawStreamFlushTestEvent("partial")),
		}}
		svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1), httpUpstream: upstream}
		result, err := svc.ForwardAsAnthropic(context.Background(), c, forceChatMessagesFallbackAccount(), body, "", "")
		require.ErrorIs(t, err, errAnthropicNativeStreamIdle)
		require.NotNil(t, result)
		require.Contains(t, rec.Body.String(), "partial")
		require.NotContains(t, rec.Body.String(), "event: message_stop")
	})
}

func TestCCStreamIdlePartialLineAndSlowConsumer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pr, pw := io.Pipe()
		writerDone := make(chan struct{})
		defer func() {
			_ = pr.Close()
			<-writerDone // The writer may still be asleep when the idle timer fires.
		}()
		go func() {
			defer close(writerDone)
			defer pw.Close()
			if _, err := io.WriteString(pw, "data: first\r\n"); err != nil {
				return
			}
			for {
				time.Sleep(250 * time.Millisecond)
				if _, err := io.WriteString(pw, "x"); err != nil {
					return
				}
			}
		}()
		svc := &OpenAIGatewayService{cfg: ccIdleTimeoutTestConfig(1)}
		sc := svc.newUpstreamSSEScanner(svc.ccStreamReader(pr))
		require.True(t, sc.Scan())
		require.Equal(t, "data: first", sc.Text())
		time.Sleep(2 * time.Second)
		start := time.Now()
		for sc.Scan() { // ScanLines can yield the buffered fragment with the final error.
		}
		require.ErrorIs(t, sc.Err(), errAnthropicNativeStreamIdle)
		require.Equal(t, time.Second, time.Since(start))
	})
}
