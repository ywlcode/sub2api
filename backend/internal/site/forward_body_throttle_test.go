package site

import (
	"bytes"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func newThrottleTestGuard(ctx context.Context) *forwardGuard {
	ctx, cancel := context.WithCancelCause(ctx)
	return &forwardGuard{
		ctx:    ctx,
		cancel: cancel,
		route:  new(forwardRouteRef),
	}
}

func TestForwardBodyThrottleUsesDecimalEightMegabitsPerSecond(t *testing.T) {
	require.Equal(t, 65*time.Millisecond+536*time.Microsecond, forwardBodyThrottleDelay(64<<10, 8_000_000))
	require.Equal(t, time.Second, forwardBodyThrottleDelay(1_000_000, 8_000_000))
}

func TestForwardUploadBodyAllowanceIsPerRequest(t *testing.T) {
	policy := forwardBodyThrottlePolicy{unthrottledBytes: 4, rateBitsPerSecond: 8_000_000}
	for range 2 {
		body := newForwardUploadBody(io.NopCloser(strings.NewReader("abcdefghijkl")), newThrottleTestGuard(t.Context()), policy)
		var waited []int
		body.waitN = func(_ context.Context, n int) error {
			waited = append(waited, n)
			return nil
		}

		got, err := io.ReadAll(body)
		require.NoError(t, err)
		require.Equal(t, "abcdefghijkl", string(got))
		require.Equal(t, []int{8}, waited)
		require.EqualValues(t, 12, body.wireBytes)
		require.EqualValues(t, 8, body.throttledBytes)
	}
}

func TestForwardUploadBodyCancellationInterruptsThrottleWait(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	guard := newThrottleTestGuard(ctx)
	body := newForwardUploadBody(io.NopCloser(strings.NewReader("abcde")), guard, forwardBodyThrottlePolicy{
		unthrottledBytes:  4,
		rateBitsPerSecond: 8_000_000,
	})
	waiting := make(chan struct{})
	body.waitN = func(ctx context.Context, _ int) error {
		close(waiting)
		<-ctx.Done()
		return ctx.Err()
	}

	buf := make([]byte, 8)
	n, err := body.Read(buf)
	require.NoError(t, err)
	require.Equal(t, 4, n)

	result := make(chan error, 1)
	go func() {
		_, readErr := body.Read(buf)
		result <- readErr
	}()
	<-waiting
	cancel()
	select {
	case err := <-result:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(time.Second):
		t.Fatal("throttle wait did not stop after request cancellation")
	}
}

func TestForwardBodyThrottlePreservesHTTP1ConnectionReuse(t *testing.T) {
	var newConnections atomic.Int32
	var mu sync.Mutex
	var remoteAddresses []string
	serverErrors := make(chan error, 2)
	primary := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, err := io.Copy(io.Discard, r.Body)
		serverErrors <- err
		mu.Lock()
		remoteAddresses = append(remoteAddresses, r.RemoteAddr)
		mu.Unlock()
		w.WriteHeader(http.StatusNoContent)
	}))
	primary.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			newConnections.Add(1)
		}
	}
	primary.Start()
	defer primary.Close()

	m, err := New(Config{
		Mode:                         Secondary,
		ID:                           "office",
		Token:                        strings.Repeat("s", 32),
		AllowHTTP:                    true,
		PrimaryURL:                   primary.URL,
		ForwardHTTP1Only:             true,
		ForwardBodyUnthrottledBytes:  4,
		ForwardBodyRateBitsPerSecond: 100_000_000_000,
	}, &deliveryTestStore{}, 1<<20)
	require.NoError(t, err)
	defer m.Stop()
	require.Equal(t, 160, m.forwardTransport.MaxIdleConnsPerHost)

	client := &http.Client{Transport: m.proxy.Transport}
	for i := range 2 {
		req, err := http.NewRequestWithContext(context.WithValue(t.Context(), ctxkey.RequestID, "throttle-reuse-"+string(rune('0'+i))), http.MethodPost, primary.URL+"/v1/responses", bytes.NewReader(bytes.Repeat([]byte("x"), 128<<10)))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, http.StatusNoContent, resp.StatusCode)
	}

	for range 2 {
		require.NoError(t, <-serverErrors)
	}
	mu.Lock()
	require.Len(t, remoteAddresses, 2)
	require.Equal(t, remoteAddresses[0], remoteAddresses[1], "both requests should reuse the same HTTP/1.1 connection")
	mu.Unlock()
	require.EqualValues(t, 1, newConnections.Load())
}

func TestModelForwardThrottleCountsCompressedWireBytes(t *testing.T) {
	type captured struct {
		coding     string
		wireBytes  int64
		throttled  int64
		contentLen int64
	}
	seen := make(chan captured, 1)
	base := roundTripperFunc(func(r *http.Request) (*http.Response, error) {
		body, ok := r.Body.(*forwardUploadBody)
		require.True(t, ok)
		_, err := io.Copy(io.Discard, body)
		require.NoError(t, err)
		seen <- captured{
			coding:     r.Header.Get("Content-Encoding"),
			wireBytes:  body.wireBytes,
			throttled:  body.throttledBytes,
			contentLen: r.ContentLength,
		}
		return &http.Response{
			StatusCode: http.StatusNoContent,
			Header:     make(http.Header),
			Body:       http.NoBody,
			Request:    r,
		}, nil
	})

	m, err := New(Config{
		Mode:                         Secondary,
		ID:                           "office",
		Token:                        strings.Repeat("s", 32),
		PrimaryURL:                   "https://primary.test",
		ForwardHTTP1Only:             true,
		ForwardBodyUnthrottledBytes:  4,
		ForwardBodyRateBitsPerSecond: 100_000_000_000,
	}, &testStore{}, 4<<20)
	require.NoError(t, err)
	defer m.Stop()
	guarded, ok := m.proxy.Transport.(*forwardRoundTripper)
	require.True(t, ok)
	guarded.base = base
	m.current.Store(&lease{expires: time.Now().Add(time.Hour)})
	m.peerZstd.Store(true)

	router := gin.New()
	router.Use(m.Ingress())
	router.POST("/v1/responses", func(c *gin.Context) { c.AbortWithStatus(http.StatusInternalServerError) })
	secondary := httptest.NewServer(router)
	defer secondary.Close()
	raw := []byte(`{"model":"foreign","input":"` + strings.Repeat("compressible input ", 80_000) + `"}`)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, secondary.URL+"/v1/responses", bytes.NewReader(raw))
	require.NoError(t, err)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.Equal(t, http.StatusNoContent, resp.StatusCode)
	require.NoError(t, resp.Body.Close())

	got := <-seen
	require.Equal(t, "zstd", got.coding)
	require.Equal(t, got.contentLen, got.wireBytes)
	require.Less(t, got.wireBytes, int64(len(raw)))
	require.Equal(t, got.wireBytes-4, got.throttled)
}

func TestForwardBodyThrottleDoesNotWrapControlPlaneTransports(t *testing.T) {
	m, err := New(Config{
		Mode:                         Secondary,
		ID:                           "office",
		Token:                        strings.Repeat("s", 32),
		PrimaryURL:                   "https://primary.test",
		ForwardBodyUnthrottledBytes:  4,
		ForwardBodyRateBitsPerSecond: 8_000_000,
	}, &deliveryTestStore{}, 1<<20)
	require.NoError(t, err)
	defer m.Stop()

	_, modelWrapped := m.proxy.Transport.(*forwardRoundTripper)
	require.True(t, modelWrapped)
	for _, transport := range []http.RoundTripper{m.syncClients[0].Transport, m.deliveryClient.Transport, m.catalogClient.Transport} {
		_, throttled := transport.(*forwardRoundTripper)
		require.False(t, throttled, "control-plane traffic must use its separate unthrottled transport")
	}
}

type roundTripperFunc func(*http.Request) (*http.Response, error)

func (f roundTripperFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestForwardBodyThrottleConfigRequiresCompletePair(t *testing.T) {
	for _, cfg := range []Config{
		{ForwardBodyUnthrottledBytes: 4 << 20},
		{ForwardBodyRateBitsPerSecond: 8_000_000},
		{ForwardBodyUnthrottledBytes: -1, ForwardBodyRateBitsPerSecond: 8_000_000},
		{ForwardBodyUnthrottledBytes: 4 << 20, ForwardBodyRateBitsPerSecond: -1},
	} {
		require.Error(t, cfg.Validate())
	}
	require.NoError(t, (Config{}).Validate(), "two zero values disable throttling")
	require.NoError(t, (Config{ForwardBodyUnthrottledBytes: 4 << 20, ForwardBodyRateBitsPerSecond: 8_000_000}).Validate())
}
