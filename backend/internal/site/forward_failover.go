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
	window          time.Duration
	probeTimeout    time.Duration
	recoveryEvery   time.Duration
	recoveryHealthy time.Duration
}

var defaultForwardFailoverPolicy = forwardFailoverPolicy{
	window:          6 * time.Second,
	probeTimeout:    3 * time.Second,
	recoveryEvery:   5 * time.Second,
	recoveryHealthy: 60 * time.Second,
}

type forwardFaultIncident struct {
	origin           forwardRouteStamp
	started          time.Time
	connections      map[string]bool
	requests         map[string]bool
	score            int
	dispatchSequence uint64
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

func routeChangeName(kind forwardRouteChangeKind) string {
	switch kind {
	case forwardRouteChangeConfigured:
		return "configured"
	case forwardRouteChangeProvisional:
		return "provisional"
	case forwardRouteChangeRestored:
		return "restored"
	default:
		return "committed"
	}
}

func (c *forwardFailoverController) routeChanged(old, next forwardRouteStamp, kind forwardRouteChangeKind) {
	c.mu.Lock()
	if kind == forwardRouteChangeProvisional && c.incident != nil && c.incident.origin.sequence == old.sequence {
		c.incident.dispatchSequence = next.sequence
	} else {
		c.incident = nil
	}
	c.recoverySince = map[string]time.Time{}
	c.mu.Unlock()
	if c.closeControl != nil {
		c.closeControl()
	}
	slog.Info("site forwarding proxy changed",
		"old_priority", old.target.priority, "new_priority", next.target.priority,
		"old_proxy", old.target.raw, "new_proxy", next.target.raw,
		"route_sequence", next.sequence, "change_kind", routeChangeName(kind))
}

func failoverEligibleForwardObservation(observation forwardObservation) bool {
	// Only a fresh connection that failed before any response can provisionally
	// divert new traffic. Existing streams continue independently and application
	// responses never change the network route.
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

func addForwardFailure(incident *forwardFaultIncident, observation forwardObservation, now time.Time) {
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
}

func (c *forwardFailoverController) forwardFailed(observation forwardObservation) {
	if !failoverEligibleForwardObservation(observation) {
		return
	}
	active, targets := c.routes.snapshot()
	now := c.now()

	c.mu.Lock()
	if c.ctx == nil || c.ctx.Err() != nil {
		c.mu.Unlock()
		return
	}
	// Requests admitted before a provisional diversion may finish later. Keep
	// their independent evidence on the original incident without sending any
	// new traffic back to that route.
	if c.incident != nil && observation.Route.sequence == c.incident.origin.sequence && now.Sub(c.incident.started) <= c.policy.window {
		addForwardFailure(c.incident, observation, now)
		c.mu.Unlock()
		return
	}
	if observation.Route.sequence == 0 || observation.Route.sequence != active.sequence {
		c.mu.Unlock()
		return
	}
	incident := &forwardFaultIncident{
		origin: active, started: now,
		connections: map[string]bool{}, requests: map[string]bool{},
	}
	addForwardFailure(incident, observation, now)
	c.incident = incident
	c.recoverySince = map[string]time.Time{}
	ctx := c.ctx
	c.mu.Unlock()

	// Divert synchronously so a burst arriving after this failure observes the
	// backup route. The triggering generation is never replayed.
	diverted := active.index+1 < len(targets) && c.routes.selectProvisionalTarget(active.sequence, active.index+1)
	if !diverted {
		slog.Warn("site forwarding provisional diversion found no lower-priority proxy",
			"priority", active.target.priority, "route_sequence", active.sequence)
	}
	go c.confirmProvisionalRoute(ctx, incident)
}

func (c *forwardFailoverController) forwardSucceeded(observation forwardObservation) {
	if observation.Reused {
		return
	}
	c.mu.Lock()
	incident := c.incident
	matches := incident != nil && observation.Route.sequence == incident.origin.sequence
	c.mu.Unlock()
	if matches {
		c.restoreProvisionalRoute(incident, "fresh completed request")
	}
}

func waitForContext(ctx context.Context, duration time.Duration) bool {
	if duration <= 0 {
		return true
	}
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}

func (c *forwardFailoverController) confirmProvisionalRoute(parent context.Context, incident *forwardFaultIncident) {
	// Two independent end-to-end checks span the six-second confirmation window.
	// Any success immediately returns new traffic to the original route; two
	// failures leave the already-working backup route in place.
	for attempt := 0; attempt < 2; attempt++ {
		checkAt := incident.started.Add(time.Duration(attempt) * c.policy.window / 2)
		if !waitForContext(parent, time.Until(checkAt)) {
			return
		}
		deadline := incident.started.Add(c.policy.window)
		if !deadline.After(c.now()) {
			break
		}
		ctx, cancel := context.WithDeadline(parent, deadline)
		ok := c.probe(ctx, incident.origin.target)
		cancel()
		if ok {
			c.restoreProvisionalRoute(incident, "active proxy verification")
			return
		}
		c.mu.Lock()
		current := c.incident == incident
		score := incident.score
		c.mu.Unlock()
		if !current {
			return
		}
		slog.Warn("site forwarding provisional active proxy verification failed",
			"priority", incident.origin.target.priority, "route_sequence", incident.origin.sequence,
			"attempt", attempt+1, "fault_evidence", score, "confirmation_window_ms", c.policy.window.Milliseconds())
	}
	if !waitForContext(parent, time.Until(incident.started.Add(c.policy.window))) {
		return
	}
	c.confirmProvisionalFailure(incident)
}

func (c *forwardFailoverController) restoreProvisionalRoute(incident *forwardFaultIncident, reason string) {
	active, _ := c.routes.snapshot()
	c.mu.Lock()
	if c.incident != incident {
		c.mu.Unlock()
		return
	}
	dispatchSequence := incident.dispatchSequence
	origin := incident.origin
	if dispatchSequence == 0 {
		c.incident = nil
		c.recoverySince = map[string]time.Time{}
		c.mu.Unlock()
		slog.Info("site forwarding network fault evidence cleared by "+reason,
			"priority", origin.target.priority, "route_sequence", origin.sequence)
		return
	}
	if active.sequence != dispatchSequence {
		c.mu.Unlock()
		return
	}
	c.mu.Unlock()
	if c.routes.restoreProvisionalTarget(active.sequence, origin.index) {
		slog.Info("site forwarding returned immediately after provisional verification succeeded",
			"from_priority", active.target.priority, "to_priority", origin.target.priority,
			"confirmation_reason", reason)
	}
}

func (c *forwardFailoverController) confirmProvisionalFailure(incident *forwardFaultIncident) {
	active, _ := c.routes.snapshot()
	c.mu.Lock()
	if c.incident != incident || (incident.dispatchSequence != 0 && active.sequence != incident.dispatchSequence) {
		c.mu.Unlock()
		return
	}
	c.incident = nil
	c.recoverySince = map[string]time.Time{}
	score := incident.score
	origin := incident.origin
	dispatchSequence := incident.dispatchSequence
	c.mu.Unlock()
	if dispatchSequence == 0 {
		slog.Warn("site forwarding proxy failure confirmed without a configured backup",
			"priority", origin.target.priority, "route_sequence", origin.sequence,
			"fault_evidence", score, "confirmation_window_ms", c.policy.window.Milliseconds())
		return
	}
	slog.Warn("site forwarding provisional diversion confirmed as failover",
		"from_priority", origin.target.priority, "to_priority", active.target.priority,
		"fault_evidence", score, "confirmation_window_ms", c.policy.window.Milliseconds())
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
	c.mu.Lock()
	provisional := c.incident != nil
	c.mu.Unlock()
	if provisional {
		return
	}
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
	if current.sequence != active.sequence || c.incident != nil {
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
