package site

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"time"
)

const forwardBodyThrottleChunkBytes = 64 << 10

type forwardBodyThrottlePolicy struct {
	unthrottledBytes  int64
	rateBitsPerSecond int64
	report            func(forwardBodyThrottleRecord)
}

func (c Config) forwardBodyThrottlePolicy() forwardBodyThrottlePolicy {
	return forwardBodyThrottlePolicy{
		unthrottledBytes:  c.ForwardBodyUnthrottledBytes,
		rateBitsPerSecond: c.ForwardBodyRateBitsPerSecond,
	}
}

func (p forwardBodyThrottlePolicy) enabled() bool {
	return p.unthrottledBytes > 0 && p.rateBitsPerSecond > 0
}

type forwardUploadBody struct {
	io.ReadCloser
	guard  *forwardGuard
	policy forwardBodyThrottlePolicy
	waitN  func(context.Context, int) error

	unthrottledRemaining int64
	wireBytes            int64
	throttledBytes       int64
	throttleWait         time.Duration
	finishOnce           sync.Once
	throttleErr          error
}

func newForwardUploadBody(body io.ReadCloser, guard *forwardGuard, policy forwardBodyThrottlePolicy) *forwardUploadBody {
	wrapped := &forwardUploadBody{ReadCloser: body, guard: guard, policy: policy, unthrottledRemaining: policy.unthrottledBytes}
	if !policy.enabled() {
		return wrapped
	}
	wrapped.waitN = func(ctx context.Context, n int) error {
		// Pace every byte after the per-request allowance. Waiting before each
		// chunk prevents a second token-bucket burst at the 4 MiB boundary.
		timer := time.NewTimer(forwardBodyThrottleDelay(n, policy.rateBitsPerSecond))
		defer timer.Stop()
		select {
		case <-timer.C:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return wrapped
}

func forwardBodyThrottleDelay(bytes int, bitsPerSecond int64) time.Duration {
	nanoseconds := (int64(bytes)*8*int64(time.Second) + bitsPerSecond - 1) / bitsPerSecond
	return time.Duration(nanoseconds)
}

func (b *forwardUploadBody) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if b.waitN != nil {
		if b.unthrottledRemaining > 0 && int64(len(p)) > b.unthrottledRemaining {
			p = p[:b.unthrottledRemaining]
		} else if b.unthrottledRemaining <= 0 && len(p) > forwardBodyThrottleChunkBytes {
			p = p[:forwardBodyThrottleChunkBytes]
		}
	}
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.wireBytes += int64(n)
		if b.waitN != nil && b.unthrottledRemaining > 0 {
			free := min(int64(n), b.unthrottledRemaining)
			b.unthrottledRemaining -= free
		}
		if b.waitN != nil && b.unthrottledRemaining <= 0 && b.wireBytes > b.policy.unthrottledBytes {
			throttled := min(int64(n), b.wireBytes-b.policy.unthrottledBytes-b.throttledBytes)
			if throttled > 0 {
				started := time.Now()
				waitErr := b.waitN(b.guard.ctx, int(throttled))
				b.throttleWait += time.Since(started)
				b.throttledBytes += throttled
				if waitErr != nil {
					b.throttleErr = waitErr
					b.finish(waitErr)
					return 0, waitErr
				}
			}
		}
		b.resetUploadIdle()
	}
	if err != nil {
		b.finish(err)
	}
	return n, err
}

func (b *forwardUploadBody) resetUploadIdle() {
	g := b.guard
	g.mu.Lock()
	if !g.closed && !g.response && !g.uploaded {
		g.setPhaseLocked("upload_idle", g.timeouts.uploadIdle)
	}
	g.mu.Unlock()
}

func (b *forwardUploadBody) Close() error {
	err := b.ReadCloser.Close()
	if b.throttleErr != nil {
		b.finish(b.throttleErr)
	} else {
		b.finish(err)
	}
	return err
}

func (b *forwardUploadBody) finish(err error) {
	if b.throttledBytes == 0 {
		return
	}
	b.finishOnce.Do(func() {
		outcome := "uploaded"
		switch {
		case err == nil || err == io.EOF:
		case b.guard.ctx.Err() != nil:
			outcome = "canceled"
		default:
			outcome = "failed"
		}
		requestID, _ := b.guard.requestID.(string)
		route := b.guard.route.get()
		record := forwardBodyThrottleRecord{
			Time:                 time.Now(),
			RequestID:            requestID,
			WireBytes:            b.wireBytes,
			UnthrottledBytes:     b.policy.unthrottledBytes,
			ThrottledBytes:       b.throttledBytes,
			RateBitsPerSecond:    b.policy.rateBitsPerSecond,
			ThrottleWaitMillis:   b.throttleWait.Milliseconds(),
			Outcome:              outcome,
			ProxyPriority:        route.target.priority,
			ForwardRouteSequence: route.sequence,
		}
		slog.Info("site forwarding request body throttled",
			"request_id", record.RequestID,
			"wire_bytes", record.WireBytes,
			"unthrottled_bytes", record.UnthrottledBytes,
			"throttled_bytes", record.ThrottledBytes,
			"rate_bits_per_second", record.RateBitsPerSecond,
			"throttle_wait_ms", record.ThrottleWaitMillis,
			"outcome", record.Outcome,
			"proxy_priority", record.ProxyPriority,
			"route_sequence", record.ForwardRouteSequence,
		)
		if b.policy.report != nil {
			b.policy.report(record)
		}
	})
}
