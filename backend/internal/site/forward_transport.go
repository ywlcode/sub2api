package site

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/ctxkey"
)

type forwardTimeouts struct{ uploadIdle, headers, responseIdle time.Duration }

func (c Config) forwardTimeouts() forwardTimeouts {
	seconds := func(n *int, fallback int) time.Duration {
		if n == nil {
			return time.Duration(fallback) * time.Second
		}
		return time.Duration(*n) * time.Second
	}
	return forwardTimeouts{seconds(c.ForwardUploadIdleTimeoutSeconds, 120), seconds(c.ForwardResponseHeaderTimeoutSeconds, 600), seconds(c.ForwardResponseIdleTimeoutSeconds, 600)}
}

// This wrapper never retries a submitted generation. Cancellation retires the
// active HTTP/1.1 connection or resets this request's HTTP/2 stream.
// A reset/timeout after output remains a truncated stream, never a forged success.
type forwardRoundTripper struct {
	base     http.RoundTripper
	timeouts forwardTimeouts
	observer forwardRouteObserver
}

func (t *forwardRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	ctx, cancel := context.WithCancelCause(req.Context())
	route := new(forwardRouteRef)
	ctx = context.WithValue(ctx, forwardRouteRefKey{}, route)
	g := &forwardGuard{ctx: ctx, cancel: cancel, timeouts: t.timeouts, requestID: req.Context().Value(ctxkey.RequestID), route: route, observer: t.observer}
	g.setPhase("upload_idle", t.timeouts.uploadIdle)
	trace := &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			g.mu.Lock()
			defer g.mu.Unlock()
			if info.Err == nil && !g.response && !g.closed {
				g.uploaded = true
				g.setPhaseLocked("response_headers", t.timeouts.headers)
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			g.mu.Lock()
			g.reused = info.Reused
			g.connectionID = fmt.Sprintf("%p", info.Conn)
			g.mu.Unlock()
		},
	}
	upstream := req.Clone(httptrace.WithClientTrace(ctx, trace))
	if req.Body != nil && req.Body != http.NoBody {
		upstream.Body = &forwardUploadBody{ReadCloser: req.Body, guard: g}
	}
	resp, err := t.base.RoundTrip(upstream)
	if err != nil {
		err = g.cause(err)
		g.failure(err)
		g.close()
		return resp, err
	}
	g.mu.Lock()
	g.response, g.protocol = true, resp.Proto
	g.stopTimerLocked()
	g.mu.Unlock()
	if err = context.Cause(ctx); err != nil {
		_ = resp.Body.Close()
		g.failure(err)
		g.close()
		return nil, err
	}
	// Bound the WebSocket handshake as well, but preserve duplex I/O and do not
	// apply an HTTP body idle budget to an established interactive session.
	if resp.StatusCode == http.StatusSwitchingProtocols {
		if duplex, ok := resp.Body.(io.ReadWriteCloser); ok {
			resp.Body = &forwardUpgradeBody{ReadWriteCloser: duplex, guard: g}
			return resp, nil
		}
	}
	resp.Body = &forwardResponseBody{ReadCloser: resp.Body, guard: g}
	return resp, nil
}

type forwardTimeoutError struct{ phase string }

func (e *forwardTimeoutError) Error() string { return "primary forwarding timed out during " + e.phase }
func (e *forwardTimeoutError) Timeout() bool { return true }
func (e *forwardTimeoutError) Unwrap() error { return context.DeadlineExceeded }

type forwardGuard struct {
	ctx                                context.Context
	cancel                             context.CancelCauseFunc
	timeouts                           forwardTimeouts
	requestID                          any
	mu                                 sync.Mutex
	timer                              *time.Timer
	deadline                           time.Time
	phase, protocol, connectionID      string
	closed, response, uploaded, reused bool
	responseBytes                      int64
	logged, completed                  sync.Once
	route                              *forwardRouteRef
	observer                           forwardRouteObserver
}

func (g *forwardGuard) setPhase(phase string, timeout time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if !g.closed {
		g.setPhaseLocked(phase, timeout)
	}
}

func (g *forwardGuard) setPhaseLocked(phase string, timeout time.Duration) {
	g.stopTimerLocked()
	g.phase = phase
	if timeout <= 0 {
		return
	}
	g.deadline = time.Now().Add(timeout)
	if g.timer == nil {
		g.timer = time.AfterFunc(timeout, g.expire)
	} else {
		g.timer.Reset(timeout)
	}
}

func (g *forwardGuard) stopTimerLocked() {
	g.deadline = time.Time{}
	if g.timer != nil {
		g.timer.Stop()
	}
}

func (g *forwardGuard) expire() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed || g.deadline.IsZero() {
		return
	}
	// A callback already runnable before Reset must not cancel a phase that
	// has since progressed. Check the current monotonic deadline under the lock.
	if left := time.Until(g.deadline); left > 0 {
		g.timer.Reset(left)
		return
	}
	g.cancel(&forwardTimeoutError{phase: g.phase})
}

func (g *forwardGuard) close() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	g.stopTimerLocked()
	g.cancel(context.Canceled)
}

func (g *forwardGuard) cause(err error) error {
	if cause := context.Cause(g.ctx); cause != nil {
		return cause
	}
	return err
}

func proxyConnectStatus(err error) (int, bool) {
	if err == nil {
		return 0, false
	}
	// net/http exposes a CONNECT rejection as url.Error{Err: errors.New(
	// response.Status)}. In current Go releases Response.Status is reduced to
	// the status text, so preserve both that form and older proxyconnect text.
	var requestError *url.Error
	if errors.As(err, &requestError) && requestError.Err != nil {
		inner := strings.TrimSpace(requestError.Err.Error())
		for status := 400; status <= 599; status++ {
			if inner == http.StatusText(status) {
				return status, true
			}
		}
	}
	text := err.Error()
	marker := "proxyconnect tcp:"
	index := strings.Index(strings.ToLower(text), marker)
	if index < 0 {
		return 0, false
	}
	for _, field := range strings.Fields(text[index+len(marker):]) {
		field = strings.Trim(field, "()[]{}:;,.")
		status, parseErr := strconv.Atoi(field)
		if parseErr == nil && status >= 100 && status <= 599 {
			return status, true
		}
	}
	return 0, true
}

func classifyForwardFailure(err error, responseStarted bool) (string, bool) {
	if errors.Is(err, context.Canceled) {
		return "", false
	}
	// EOF after a response body has started is the normal end of a complete HTTP
	// message. EOF returned by RoundTrip before any response is a transport loss
	// and must remain visible to the route-failure controller.
	if errors.Is(err, io.EOF) {
		if responseStarted {
			return "", false
		}
		return "unexpected_eof", true
	}
	kind := "transport_error"
	var phase *forwardTimeoutError
	var network net.Error
	switch {
	case errors.As(err, &phase):
		kind = "timeout_" + phase.phase
	case strings.Contains(err.Error(), "http2: client connection lost"):
		kind = "http2_connection_lost"
	case strings.Contains(err.Error(), "received from peer"):
		kind = "http2_peer_reset"
	case errors.Is(err, syscall.ETIMEDOUT):
		// Linux returns ETIMEDOUT for TCP_USER_TIMEOUT and keepalive failure.
		// This is the decisive signal for a silent traffic blackhole, even though
		// syscall.Errno also implements net.Error.Timeout.
		kind = "kernel_transport_timeout"
	case errors.Is(err, context.DeadlineExceeded):
		// A caller deadline is not evidence about the network path. The site's
		// own phase timers were classified above as forwardTimeoutError.
		kind = "request_deadline"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, syscall.EPIPE):
		kind = "transport_reset"
	default:
		if status, proxyConnect := proxyConnectStatus(err); proxyConnect {
			if status == http.StatusServiceUnavailable || status == http.StatusGatewayTimeout {
				kind = "proxy_connect_unavailable"
			} else if status != 0 {
				kind = "proxy_connect_rejected"
			}
		} else if errors.As(err, &network) && network.Timeout() {
			kind = "network_timeout"
		} else if errors.Is(err, io.ErrUnexpectedEOF) {
			kind = "unexpected_eof"
		}
	}
	return kind, true
}

func (g *forwardGuard) observation(kind string) forwardObservation {
	g.mu.Lock()
	defer g.mu.Unlock()
	requestID, _ := g.requestID.(string)
	return forwardObservation{
		Route: g.route.get(), RequestID: requestID, ConnectionID: g.connectionID,
		Kind: kind, Phase: g.phase, Reused: g.reused,
		RequestUploaded: g.uploaded, ResponseStarted: g.response,
	}
}

func (g *forwardGuard) failure(err error) {
	g.mu.Lock()
	responseStarted := g.response
	g.mu.Unlock()
	kind, record := classifyForwardFailure(err, responseStarted)
	if !record {
		return
	}
	g.logged.Do(func() {
		observation := g.observation(kind)
		g.mu.Lock()
		phase, protocol, uploaded, responseBytes := g.phase, g.protocol, g.uploaded, g.responseBytes
		g.mu.Unlock()
		slog.Warn("site primary forwarding failed", "request_id", g.requestID, "kind", kind,
			"phase", phase, "protocol", protocol, "connection_reused", observation.Reused,
			"response_started", observation.ResponseStarted, "request_uploaded", uploaded, "response_bytes_read", responseBytes,
			"proxy_priority", observation.Route.target.priority, "route_sequence", observation.Route.sequence)
		if g.observer != nil {
			g.observer.forwardFailed(observation)
		}
	})
}

func (g *forwardGuard) success() {
	g.completed.Do(func() {
		if g.observer != nil {
			g.observer.forwardSucceeded(g.observation("complete"))
		}
	})
}

type forwardUploadBody struct {
	io.ReadCloser
	guard *forwardGuard
}

func (b *forwardUploadBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		g := b.guard
		g.mu.Lock()
		if !g.closed && !g.response && !g.uploaded {
			g.setPhaseLocked("upload_idle", g.timeouts.uploadIdle)
		}
		g.mu.Unlock()
	}
	return n, err
}

type forwardResponseBody struct {
	io.ReadCloser
	guard *forwardGuard
}

type forwardUpgradeBody struct {
	io.ReadWriteCloser
	guard *forwardGuard
}

func (b *forwardUpgradeBody) Close() error {
	b.guard.close()
	return b.ReadWriteCloser.Close()
}

func (b *forwardResponseBody) Read(p []byte) (int, error) {
	g := b.guard
	// Count only blocked upstream reads, excluding downstream backpressure.
	g.setPhase("response_idle", g.timeouts.responseIdle)
	n, err := b.ReadCloser.Read(p)
	g.mu.Lock()
	g.responseBytes += int64(n)
	g.stopTimerLocked()
	g.mu.Unlock()
	err = g.cause(err)
	if errors.Is(err, io.EOF) {
		g.success()
	}
	if err != nil {
		g.failure(err)
		g.close()
	}
	return n, err
}
func (b *forwardResponseBody) Close() error {
	b.guard.close()
	return b.ReadCloser.Close()
}
