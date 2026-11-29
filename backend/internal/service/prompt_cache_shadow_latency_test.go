//go:build unit

package service

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type shadowVisibleFlush struct {
	gin.ResponseWriter
	rec     *httptest.ResponseRecorder
	visible chan struct{}
	once    sync.Once
}

func (w *shadowVisibleFlush) Flush() {
	w.ResponseWriter.Flush()
	if strings.Contains(w.rec.Body.String(), "VISIBLE_TOKEN") {
		w.once.Do(func() { close(w.visible) })
	}
}

// Uses the production HTTP sender and SSE forwarder. A sleeping tokenizer
// benchmark cannot prove that the first visible delta crosses the flush boundary.
func TestPromptCacheShadowSlowReplayDoesNotDelayFirstDelta(t *testing.T) {
	svc, account, _, _ := shadowTestService(t)
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest("POST", "/v1/responses", nil)
	seen := make(chan struct{})
	writer := &shadowVisibleFlush{ResponseWriter: c.Writer, rec: rec, visible: seen}
	c.Writer = writer
	ctx, a := svc.beginPromptCacheShadow(context.Background(), c, account)
	require.NotNil(t, a)
	body := []byte(`{"model":"gpt-6.2-sol","input":"` + strings.Repeat(" test", 20000) + `"}`)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://upstream.invalid/v1/responses", bytes.NewReader(body))
	require.NoError(t, err)
	replay := req.GetBody
	entered, release := make(chan struct{}), make(chan struct{})
	var block, unblock sync.Once
	req.GetBody = func() (io.ReadCloser, error) {
		block.Do(func() { close(entered) })
		<-release
		return replay()
	}
	reader, wire := io.Pipe()
	svc.httpUpstream = &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: reader}}
	terminal := make(chan struct{})
	var endTurn sync.Once
	finishTurn := func() { endTurn.Do(func() { close(terminal) }) }
	go func() {
		defer wire.Close()
		_, _ = io.WriteString(wire, "data: "+`{"type":"response.output_text.delta","delta":"VISIBLE_TOKEN"}`+"\n\n")
		<-terminal
		_, _ = io.WriteString(wire, "data: "+`{"type":"response.completed","response":{"id":"resp_fixture","status":"completed","output":[],"usage":{"input_tokens":2048,"output_tokens":1,"input_tokens_details":{"cached_tokens":0}}}}`+"\n\n")
	}()
	done := make(chan struct{})
	var streamErr error
	go func() {
		defer close(done)
		resp, err := svc.doOpenAIUpstream(req, "", account)
		if err == nil {
			_, err = svc.handleStreamingResponsePassthrough(ctx, resp, c, account, time.Now(), "", "")
		}
		a.finish(shadowTestResult(), err)
		streamErr = err
	}()
	defer func() { unblock.Do(func() { close(release) }); finishTurn(); _ = reader.Close(); <-done }()
	select {
	case <-entered:
	case <-time.After(4 * time.Second):
		t.Fatal("observer never obtained the replay reader")
	}
	select {
	case <-seen:
	case <-time.After(2 * time.Second):
		t.Fatal("first visible SSE token waited for the observer's replay reader")
	}
	finishTurn()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("terminal response waited for unfinished observer")
	}
	require.NoError(t, streamErr)
	unblock.Do(func() { close(release) })
}
