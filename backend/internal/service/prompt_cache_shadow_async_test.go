package service

import (
	"context"
	"io"
	"net/http"
	"net/http/httptrace"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/promptcache"
	"github.com/stretchr/testify/require"
)

// Unit tests that call only the send boundary model a transport returning headers.
func capturePromptCacheShadowHTTP(request *http.Request) {
	_, sent := preparePromptCacheShadowHTTP(request)
	sent()
}

func awaitShadowSignal(t *testing.T, ch <-chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for shadow event")
	}
}

func (a *promptCacheShadowAttempt) lookupForTest(t *testing.T) *promptcache.Attempt {
	t.Helper()
	if a.job == nil {
		return a.attempt
	}
	awaitShadowSignal(t, a.job.ready)
	return a.job.result
}

func (a *promptCacheShadowAttempt) finishForTest(t *testing.T, r *OpenAIForwardResult, err error) {
	t.Helper()
	a.finish(r, err)
	if a != nil && a.job != nil {
		awaitShadowSignal(t, a.job.done)
	}
}

func TestPromptCacheShadowAsyncEarlyReceiptAndRetryIsolation(t *testing.T) {
	svc, account, c, events := shadowTestService(t)
	ctx, a := svc.beginPromptCacheShadow(context.Background(), c, account)
	release, entered := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	a.capturePrepared("http", "upstream_wire", shadowWireScope{}, func() ([]byte, error) {
		close(entered)
		<-release
		return []byte(`{"model":"wrong-old-model","input":"wrong"}`), nil
	})
	abandoned := a.job
	awaitShadowSignal(t, entered)
	// A retry owns its own generation, including when the first generation is still running.
	a.captureWire(shadowTestBody(), "ws", "upstream_wire", "responses", nil)
	capturePromptCacheShadowOutput(ctx, `{"type":"response.completed","response":{"output":[{"role":"assistant","content":"ok"}]}}`)
	r := shadowTestResult()
	a.finish(r, nil)
	r.Usage.InputTokens = 1 // callers remain free to mutate their own result
	awaitShadowSignal(t, a.job.done)
	unblock()
	awaitShadowSignal(t, abandoned.done)
	require.Len(t, *events, 1)
	row := (*events)[0]
	require.EqualValues(t, 2048, row["input_tokens"])
	require.Equal(t, "gpt-6.2-astra", row["model"])
	require.Equal(t, "ws", row["transport"])
	require.Equal(t, true, row["output_prefix_indexed"])
	require.EqualValues(t, 1, a.engine.StateRevision(), "the superseded job must not write later")
	require.Empty(t, svc.promptCacheShadow.outputSlots)
}

func TestPromptCacheShadowAsyncCapAndShutdown(t *testing.T) {
	svc, account, c, _ := shadowTestService(t)
	s := &svc.promptCacheShadow
	svc.cfg.Gateway.PromptCacheShadow.MaxInflightRequests = 2
	ctx, a := svc.beginPromptCacheShadow(context.Background(), c, account)
	capturePromptCacheShadow(ctx, shadowTestBody(), "http")
	_ = a.lookupForTest(t) // waiting for upstream must release the compute slot
	ctx, b := svc.beginPromptCacheShadow(context.Background(), c, account)
	capturePromptCacheShadow(ctx, shadowTestBody(), "http")
	_ = b.lookupForTest(t)
	_, third := svc.beginPromptCacheShadow(context.Background(), c, account)
	third.capturePrepared("http", "upstream_wire", shadowWireScope{}, func() ([]byte, error) { panic("capacity must be checked before copying") })
	require.Equal(t, "observer_inflight_limit", third.lookupForTest(t).SkipReason)
	third.finishForTest(t, shadowTestResult(), nil)
	a.captureOutput(`{"output":[]}`)
	s.close() // abandoned/unsettled sockets cannot hang shutdown or hold output slots
	awaitShadowSignal(t, a.job.done)
	awaitShadowSignal(t, b.job.done)
	require.Empty(t, s.workers)
	require.Empty(t, s.liveJobs)
	require.Empty(t, s.outputSlots)
	require.Zero(t, s.engine.StateRevision())
}

func TestPromptCacheShadowAsyncReplayPanicDoesNotBreakForward(t *testing.T) {
	svc, account, c, events := shadowTestService(t)
	_, a := svc.beginPromptCacheShadow(context.Background(), c, account)
	a.capturePrepared("http", "upstream_wire", shadowWireScope{}, func() ([]byte, error) { panic("broken replay") })
	a.finishForTest(t, shadowTestResult(), nil)
	require.Equal(t, "observer_compute_error", (*events)[0]["skip_reason"])
	require.Equal(t, false, (*events)[0]["committed"])
}

func TestPromptCacheShadowConfiguredPointBudget(t *testing.T) {
	svc, account, c, _ := shadowTestService(t)
	svc.cfg.Gateway.PromptCacheShadow.MaxRetainedPoints = 1
	ctx, a := svc.beginPromptCacheShadow(context.Background(), c, account)
	capturePromptCacheShadow(ctx, shadowTestBody(), "http")
	require.Equal(t, "observer_budget", a.lookupForTest(t).SkipReason)
	a.finishForTest(t, shadowTestResult(), nil)
	require.Empty(t, svc.promptCacheShadow.liveJobs)
}

func TestPromptCacheShadowAsyncSkipsOversizeReplayAndRecoversFromEncoderPanic(t *testing.T) {
	svc, account, c, events := shadowTestService(t)
	ctx, a := svc.beginPromptCacheShadow(context.Background(), c, account)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", nil)
	require.NoError(t, err)
	req.ContentLength = int64(a.engine.MaxBodyBytes()) + 1
	req.GetBody = func() (io.ReadCloser, error) { panic("oversized replay was opened") }
	capturePromptCacheShadowHTTP(req)
	a.finishForTest(t, shadowTestResult(), nil)
	require.Equal(t, "body_limit", (*events)[0]["skip_reason"])

	svc.promptCacheShadow.encode = func(string, string) ([]uint, error) { panic("encoder failed") }
	ctx, a = svc.beginPromptCacheShadow(context.Background(), c, account)
	capturePromptCacheShadow(ctx, shadowTestBody(), "http")
	a.finishForTest(t, shadowTestResult(), nil)
	require.Equal(t, "tokenizer_error", (*events)[1]["skip_reason"])
	require.Empty(t, svc.promptCacheShadow.workers)
}

func TestPromptCacheShadowCPUHeadroom(t *testing.T) {
	for _, c := range []struct{ limit, procs, want int }{{0, 16, 8}, {8, 4, 3}, {8, 2, 1}, {8, 1, 0}, {2, 16, 2}} {
		require.Equal(t, c.want, shadowComputeSlots(c.limit, c.procs))
	}
}

func TestPromptCacheShadowNativeContentBypassesUsageCapture(t *testing.T) {
	svc, account, c, _ := shadowTestService(t)
	ctx, a := svc.beginPromptCacheShadow(context.Background(), c, account)
	capturePromptCacheShadowNativeEvent(ctx, "content_block_delta", `{"usage":{"cache_read_input_tokens":123}}`)
	large := `{"message":{"usage":{"cache_read_input_tokens":123}},"data":"` + strings.Repeat("x", shadowInlineUsageLimit) + `"}`
	capturePromptCacheShadowNativeEvent(ctx, "message_start", large)
	require.False(t, a.nativeCacheKnown)
	capturePromptCacheShadowNativeEvent(ctx, "message_delta", `{"usage":{"cache_read_input_tokens":0}}`)
	require.True(t, a.nativeCacheKnown, "a small usage event still distinguishes an explicit zero from unknown")
}

func TestPromptCacheShadowHTTPUploadTakesPriority(t *testing.T) {
	svc, account, c, _ := shadowTestService(t)
	ctx, a := svc.beginPromptCacheShadow(context.Background(), c, account)
	calls := 0
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{WroteRequest: func(httptrace.WroteRequestInfo) { calls++ }})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/responses", strings.NewReader(string(shadowTestBody())))
	require.NoError(t, err)
	traced, headersReturned := preparePromptCacheShadowHTTP(req)
	require.Nil(t, a.job, "no replay or tokenizer may run during the upload")
	require.True(t, req.Body == traced.Body, "the transport must retain its original body")
	httptrace.ContextClientTrace(traced.Context()).WroteRequest(httptrace.WroteRequestInfo{})
	require.NotNil(t, a.job, "net/http need not wait for response headers to begin observing")
	require.Equal(t, 1, calls, "existing transport timing hooks must still run")
	headersReturned()
	require.Equal(t, 1, a.captures, "headers and WroteRequest must start the same computation only once")
	a.finishForTest(t, shadowTestResult(), nil)
}
