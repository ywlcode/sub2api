package site

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sync"
	"time"
)

type forwardObservation struct {
	Route           forwardRouteStamp
	RequestID       string
	ConnectionID    string
	Kind            string
	Phase           string
	Reused          bool
	RequestUploaded bool
	ResponseStarted bool
}

type forwardRouteObserver interface {
	forwardFailed(forwardObservation)
	forwardSucceeded(forwardObservation)
}

type forwardFailoverPolicy struct {
	threshold       int
	window          time.Duration
	probeTimeout    time.Duration
	recoveryEvery   time.Duration
	recoveryHealthy time.Duration
}

var defaultForwardFailoverPolicy = forwardFailoverPolicy{
	threshold:       4,
	window:          6 * time.Second,
	probeTimeout:    3 * time.Second,
	recoveryEvery:   5 * time.Second,
	recoveryHealthy: 60 * time.Second,
}

type forwardFaultIncident struct {
	sequence         uint64
	started          time.Time
	connections      map[string]bool
	requests         map[string]bool
	activePathFailed bool
	proactiveRun     bool
	verifying        bool
	score            int
}

type forwardFailoverController struct {
	routes       *EgressRoutes
	primary      *url.URL
	build        func(*url.URL) (*http.Transport, error)
	closeControl func()
	policy       forwardFailoverPolicy
	now          func() time.Time
	probe        func(context.Context, forwardTarget) bool

	mu            sync.Mutex
	ctx           context.Context
	incident      *forwardFaultIncident
	recoverySince map[string]time.Time
}

func newForwardFailoverController(routes *EgressRoutes, primary *url.URL, build func(*url.URL) (*http.Transport, error), closeControl func()) *forwardFailoverController {
	c := &forwardFailoverController{
		routes: routes, primary: primary, build: build, closeControl: closeControl,
		policy: defaultForwardFailoverPolicy, now: time.Now, recoverySince: map[string]time.Time{},
	}
	c.probe = c.probeTarget
	return c
}

func (c *forwardFailoverController) start(ctx context.Context) {
	c.mu.Lock()
	c.ctx = ctx
	c.mu.Unlock()
}

func (c *forwardFailoverController) routeChanged(old, next forwardRouteStamp) {
	c.mu.Lock()
	c.incident = nil
	c.recoverySince = map[string]time.Time{}
	c.mu.Unlock()
	if c.closeControl != nil {
		c.closeControl()
	}
	slog.Info("site forwarding proxy changed",
		"old_priority", old.target.priority, "new_priority", next.target.priority,
		"old_proxy", old.target.raw, "new_proxy", next.target.raw,
		"route_sequence", next.sequence)
}

func failoverEligibleForwardObservation(observation forwardObservation) bool {
	// The threshold describes independent failures to establish/use fresh
	// tunnels. A reset on a reused connection or after response headers may hurt
	// that request, but it does not prove that new traffic cannot use the route.
	if observation.Reused || observation.ResponseStarted {
		return false
	}
	switch observation.Kind {
	case "network_timeout":
		// A fresh TCP dial, CONNECT or TLS handshake can disappear into a
		// silent blackhole without yielding syscall.ETIMEDOUT. It is transport
		// evidence only before net/http has submitted the request. Application
		// header/stream deadlines remain separate forwardTimeoutError kinds.
		return observation.Phase == "upload_idle" && !observation.RequestUploaded
	case "proxy_connect_unavailable", "kernel_transport_timeout", "transport_reset", "transport_error", "unexpected_eof", "http2_connection_lost":
		return true
	default:
		return false
	}
}

func (c *forwardFailoverController) forwardFailed(observation forwardObservation) {
	if !failoverEligibleForwardObservation(observation) {
		return
	}
	active, _ := c.routes.snapshot()
	if observation.Route.sequence == 0 || observation.Route.sequence != active.sequence {
		return
	}
	now := c.now()
	c.mu.Lock()
	if c.ctx == nil || c.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	if c.incident == nil || c.incident.sequence != active.sequence || now.Sub(c.incident.started) > c.policy.window {
		c.incident = &forwardFaultIncident{
			sequence: active.sequence, started: now,
			connections: map[string]bool{}, requests: map[string]bool{},
		}
	}
	incident := c.incident
	requestKey := observation.RequestID
	if requestKey == "" {
		requestKey = fmt.Sprintf("anonymous-%d", now.UnixNano())
	}
	connectionKey := observation.ConnectionID
	if connectionKey == "" {
		connectionKey = "request:" + requestKey
	}
	if !incident.requests[requestKey] && !incident.connections[connectionKey] {
		incident.requests[requestKey] = true
		incident.connections[connectionKey] = true
		incident.score++
	}
	startProactive := incident.score == 1 && !incident.proactiveRun
	if startProactive {
		incident.proactiveRun = true
	}
	// Real request failures open the incident, but route selection cannot move
	// until a fresh end-to-end check confirms that the active proxy is also
	// broken. This prevents a short origin/application failure burst from
	// switching network paths merely because it affected several connections.
	startFailover := incident.activePathFailed && incident.score >= c.policy.threshold && !incident.verifying
	if startFailover {
		incident.verifying = true
	}
	ctx := c.ctx
	c.mu.Unlock()

	if startProactive {
		go c.proactiveCheck(ctx, active, incident)
	}
	if startFailover {
		go c.verifyAndFailover(ctx, active, incident)
	}
}

func (c *forwardFailoverController) forwardSucceeded(observation forwardObservation) {
	if observation.Reused {
		return
	}
	active, _ := c.routes.snapshot()
	if observation.Route.sequence == 0 || observation.Route.sequence != active.sequence {
		return
	}
	c.mu.Lock()
	if c.incident != nil && c.incident.sequence == active.sequence {
		c.incident = nil
		slog.Info("site forwarding network fault evidence cleared by a fresh completed request",
			"priority", active.target.priority, "route_sequence", active.sequence)
	}
	c.mu.Unlock()
}

func (c *forwardFailoverController) proactiveCheck(ctx context.Context, expected forwardRouteStamp, incident *forwardFaultIncident) {
	ok := c.probe(ctx, expected.target)
	active, _ := c.routes.snapshot()
	c.mu.Lock()
	if c.incident != incident || incident.sequence != expected.sequence || active.sequence != expected.sequence {
		c.mu.Unlock()
		return
	}
	if ok {
		c.incident = nil
		c.mu.Unlock()
		slog.Info("site forwarding network fault evidence cleared by active proxy verification",
			"priority", expected.target.priority, "route_sequence", expected.sequence)
		return
	}
	if c.now().Sub(incident.started) > c.policy.window {
		c.incident = nil
		c.mu.Unlock()
		slog.Info("site forwarding network fault evidence expired before active proxy verification",
			"priority", expected.target.priority, "route_sequence", expected.sequence)
		return
	}
	// The active check confirms the path diagnosis, but is not a user-request
	// failure and therefore does not count toward the four independent tunnels.
	incident.activePathFailed = true
	startFailover := incident.score >= c.policy.threshold && !incident.verifying
	if startFailover {
		incident.verifying = true
	}
	score := incident.score
	c.mu.Unlock()
	slog.Warn("site active forwarding proxy verification failed",
		"priority", expected.target.priority, "route_sequence", expected.sequence,
		"fault_evidence", score, "real_request_failures", score, "fault_threshold", c.policy.threshold)
	if startFailover {
		go c.verifyAndFailover(ctx, expected, incident)
	}
}

func (c *forwardFailoverController) incidentCurrent(expected forwardRouteStamp, incident *forwardFaultIncident) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.incident == incident && incident.sequence == expected.sequence && incident.activePathFailed && incident.verifying
}

func (c *forwardFailoverController) verifyAndFailover(ctx context.Context, expected forwardRouteStamp, incident *forwardFaultIncident) {
	active, targets := c.routes.snapshot()
	if active.sequence != expected.sequence || !c.incidentCurrent(expected, incident) {
		return
	}
	for index := active.index + 1; index < len(targets); index++ {
		if !c.probe(ctx, targets[index]) {
			continue
		}
		// A fresh completed request on the active path may have cleared the
		// incident while the backup check was in flight. Do not switch then.
		if !c.incidentCurrent(expected, incident) {
			return
		}
		if c.routes.selectTarget(expected.sequence, index) {
			slog.Warn("site forwarding failed over to a lower-priority proxy",
				"from_priority", expected.target.priority, "to_priority", targets[index].priority,
				"fault_threshold", c.policy.threshold, "fault_window_ms", c.policy.window.Milliseconds())
		}
		return
	}
	c.mu.Lock()
	if c.incident == incident {
		incident.verifying = false
	}
	c.mu.Unlock()
	slog.Warn("site forwarding proxy failover found no reachable lower-priority proxy",
		"priority", expected.target.priority, "route_sequence", expected.sequence)
}

func (c *forwardFailoverController) probeTarget(parent context.Context, target forwardTarget) bool {
	if parent == nil || parent.Err() != nil || c.primary == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(parent, c.policy.probeTimeout)
	defer cancel()
	transport, err := c.build(target.proxy)
	if err != nil {
		return false
	}
	transport.DisableKeepAlives = true
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	endpoint := c.primary.ResolveReference(&url.URL{Path: "/readyz"})
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, endpoint.String(), nil)
	if err != nil {
		return false
	}
	resp, err := client.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	// Any origin HTTP response proves that CONNECT, TLS and the end-to-end HTTP
	// path worked. A 503 is an application/readiness issue, not a proxy failure.
	return true
}

func (c *forwardFailoverController) runRecovery(ctx context.Context) {
	ticker := time.NewTicker(c.policy.recoveryEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			c.recoveryStep(ctx)
		}
	}
}

func (c *forwardFailoverController) recoveryStep(ctx context.Context) {
	active, targets := c.routes.snapshot()
	if active.index <= 0 || active.index >= len(targets) {
		return
	}
	type result struct {
		index int
		ok    bool
	}
	results := make([]result, 0, active.index)
	for index := 0; index < active.index; index++ {
		results = append(results, result{index: index, ok: c.probe(ctx, targets[index])})
		if ctx.Err() != nil {
			return
		}
	}
	now := c.now()
	c.mu.Lock()
	current, _ := c.routes.snapshot()
	if current.sequence != active.sequence {
		c.mu.Unlock()
		return
	}
	selected := -1
	for _, result := range results {
		key := targets[result.index].raw
		if !result.ok {
			delete(c.recoverySince, key)
			continue
		}
		if c.recoverySince[key].IsZero() {
			c.recoverySince[key] = now
		}
		if selected < 0 && now.Sub(c.recoverySince[key]) >= c.policy.recoveryHealthy {
			selected = result.index
		}
	}
	c.mu.Unlock()
	if selected >= 0 && c.routes.selectTarget(active.sequence, selected) {
		slog.Info("site forwarding returned to a healthy higher-priority proxy",
			"from_priority", active.target.priority, "to_priority", targets[selected].priority,
			"healthy_seconds", c.policy.recoveryHealthy.Seconds())
	}
}
