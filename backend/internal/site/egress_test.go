package site

import (
	"context"
	"crypto/tls"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestRoleEgressRotationAndControlRecovery(t *testing.T) {
	const origin = "http://origin.invalid:9876"
	endpoint := func(label string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "origin.invalid:9876", r.Host)
			_, _ = io.WriteString(w, label)
		}))
	}
	one, two := endpoint("one"), endpoint("two")
	defer one.Close()
	defer two.Close()
	m, err := New(Config{Mode: Secondary, ID: "office", Token: strings.Repeat("x", 32), AllowHTTP: true, PrimaryURL: origin, ForwardProxyURL: one.URL, ProcessingProxyURL: two.URL}, &deliveryTestStore{}, 1<<20)
	require.NoError(t, err)
	defer m.Stop()
	read := func(c *http.Client, ctx context.Context) string {
		req, err := http.NewRequestWithContext(ctx, "GET", origin, nil)
		require.NoError(t, err)
		res, err := c.Do(req)
		require.NoError(t, err)
		defer func() { _ = res.Body.Close() }()
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return string(b)
	}
	for _, c := range []*http.Client{m.syncClients[0], m.deliveryClient, m.catalogClient, {Transport: m.proxy.Transport}} {
		require.Equal(t, "one", read(c, context.Background()))
	}
	require.Equal(t, two.URL, m.cfg.Egress.Processing(""))
	require.NoError(t, m.cfg.Egress.Apply(EgressSettings{Forward: two.URL, Processing: one.URL}))
	for _, c := range []*http.Client{m.syncClients[0], m.deliveryClient, m.catalogClient, {Transport: m.proxy.Transport}} {
		require.Equal(t, "two", read(c, context.Background()))
	}
	require.Equal(t, one.URL, m.cfg.Egress.Processing(""))
	require.Equal(t, "one", read(m.syncClients[1], context.WithValue(context.Background(), bootstrapProxyKey{}, true)))
	require.NoError(t, m.cfg.Egress.Apply(EgressSettings{Processing: one.URL, ForwardProxies: []ForwardProxySetting{{URL: two.URL, Priority: 10}, {URL: one.URL, Priority: 20}}}))
	alternate, ok := m.cfg.Egress.alternateControlTarget()
	require.True(t, ok)
	require.Equal(t, "one", read(m.syncClients[1], context.WithValue(context.Background(), forwardProxyOverrideKey{}, alternate)))
	require.Error(t, m.cfg.Egress.Apply(EgressSettings{Forward: "http://127.0.0.1:8888/invalid"}))
	require.Equal(t, "two", read(m.deliveryClient, context.Background()))
	two.Close()
	req, _ := http.NewRequest("GET", origin, nil)
	_, err = m.deliveryClient.Do(req)
	require.Error(t, err)
	require.NoError(t, m.cfg.Egress.Apply(EgressSettings{}))
	require.Equal(t, "one", read(m.deliveryClient, context.Background()))
}

func TestForwardProxyRotationKeepsLiveStream(t *testing.T) {
	t.Run("HTTP2", func(t *testing.T) { testForwardProxyRotation(t, false, 2) })
	t.Run("HTTP1Only", func(t *testing.T) { testForwardProxyRotation(t, true, 1) })
}

func testForwardProxyRotation(t *testing.T, forwardHTTP1Only bool, wantMajor int) {
	t.Helper()
	releaseA := make(chan struct{})
	releaseB := make(chan struct{})
	onceA := sync.OnceFunc(func() { close(releaseA) })
	onceB := sync.OnceFunc(func() { close(releaseB) })
	defer onceA()
	defer onceB()
	origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor != wantMajor {
			t.Errorf("expected HTTP major version %d, got %s", wantMajor, r.Proto)
		}
		_, _ = io.WriteString(w, "headers\n")
		_ = http.NewResponseController(w).Flush()
		switch r.URL.Path {
		case "/stream-a":
			<-releaseA
		case "/stream-b":
			<-releaseB
		}
		_, _ = io.WriteString(w, "end")
	}))
	origin.EnableHTTP2 = true
	origin.TLS = &tls.Config{NextProtos: []string{"h2", "http/1.1"}, MinVersion: tls.VersionTLS12}
	origin.StartTLS()
	defer origin.Close()
	tunnel := func() (*httptest.Server, *atomic.Int32) {
		count := new(atomic.Int32)
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "CONNECT" {
				http.Error(w, "CONNECT only", http.StatusMethodNotAllowed)
				return
			}
			dst, err := net.Dial("tcp", origin.Listener.Addr().String())
			if err != nil {
				http.Error(w, "dial", http.StatusBadGateway)
				return
			}
			conn, buf, err := http.NewResponseController(w).Hijack()
			if err != nil {
				_ = dst.Close()
				return
			}
			count.Add(1)
			_, _ = buf.WriteString("HTTP/1.1 200 OK\r\n\r\n")
			_ = buf.Flush()
			go func() { _, _ = io.Copy(dst, conn); _ = dst.Close() }()
			_, _ = io.Copy(conn, dst)
			_ = conn.Close()
		})), count
	}
	a, na := tunnel()
	defer a.Close()
	b, nb := tunnel()
	defer b.Close()
	m, err := New(Config{Mode: Secondary, ID: "office", Token: strings.Repeat("x", 32), PrimaryURL: origin.URL, ForwardProxyURL: a.URL, ForwardHTTP1Only: forwardHTTP1Only}, &deliveryTestStore{}, 1<<20)
	require.NoError(t, err)
	defer m.Stop()
	originTransport, ok := origin.Client().Transport.(*http.Transport)
	require.True(t, ok)
	roots := originTransport.TLSClientConfig.RootCAs
	m.forwardTransport.TLSClientConfig.RootCAs = roots
	build := m.forwardPool.build
	m.forwardPool.build = func(u *url.URL) (*http.Transport, error) {
		tr, err := build(u)
		if err == nil {
			tr.TLSClientConfig.RootCAs = roots
		}
		return tr, err
	}
	c := &http.Client{Transport: m.proxy.Transport, Timeout: 10 * time.Second}
	finish := func(resp *http.Response) {
		t.Helper()
		body, err := io.ReadAll(resp.Body)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
		require.Equal(t, "headers\nend", string(body))
	}
	request := func(path string) *http.Response {
		t.Helper()
		resp, err := c.Get(origin.URL + path)
		require.NoError(t, err)
		return resp
	}

	// A live request on A must finish there while new requests move to B.
	streamA := request("/stream-a")
	require.NoError(t, m.cfg.Egress.Apply(EgressSettings{Forward: b.URL}))
	finish(request("/next-b"))
	require.EqualValues(t, 1, na.Load())
	require.EqualValues(t, 1, nb.Load())
	onceA()
	finish(streamA)

	// The reverse transition has the same drain behavior: B stays alive for
	// its active request, while new requests immediately use a fresh A pool.
	streamB := request("/stream-b")
	require.NoError(t, m.cfg.Egress.Apply(EgressSettings{Forward: a.URL}))
	finish(request("/next-a"))
	require.EqualValues(t, 2, na.Load())
	require.EqualValues(t, 1, nb.Load())
	onceB()
	finish(streamB)
}

func TestControlTargetsTraverseConfiguredChainWithoutBypass(t *testing.T) {
	routes, err := NewEgressRoutes(EgressSettings{Forward: "http://bootstrap:17980"})
	require.NoError(t, err)
	require.NoError(t, routes.Apply(EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://direct:17984", Priority: 10},
		{URL: "http://cpe-relay:17985", Priority: 20},
		{URL: "http://office-relay:17983", Priority: 30},
	}}))
	targets := routes.controlTargets(syncAttemptsPerRound)
	require.Equal(t, []string{
		"http://direct:17984", "http://cpe-relay:17985", "http://office-relay:17983",
	}, []string{targets[0].raw, targets[1].raw, targets[2].raw})
	require.Len(t, targets, 3, "an explicit proxy chain must never fall through to a direct/bootstrap route")
}
