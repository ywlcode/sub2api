// Secondary egress is chosen by the caller's role, independently of the target
// hostname. Forwarding, configuration synchronization and billing delivery use
// the same selected forwarding route; local model processing remains separate.
package site

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

const maxForwardProxies = 8

type ForwardProxySetting struct {
	URL      string `json:"url"`
	Priority int    `json:"priority"`
}

type EgressSettings struct {
	Processing string `json:"processing_proxy_url"`
	// Forward remains the mixed-version compatibility field. New primaries set
	// it to the highest-priority entry so an old secondary keeps working.
	Forward        string                `json:"forward_proxy_url"`
	ForwardProxies []ForwardProxySetting `json:"forward_proxies,omitempty"`
}

func parseProxy(raw string) (*url.URL, error) {
	if raw == "" {
		return nil, nil
	}
	u, e := url.Parse(raw)
	if e != nil || len(raw) > 1024 || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, errors.New("expected an HTTP(S) proxy origin with an explicit port and no credentials or path")
	}
	port, e := strconv.Atoi(u.Port())
	if e != nil || port <= 0 || port > 65535 {
		return nil, errors.New("invalid proxy port")
	}
	return u, nil
}

// Canonical validates and sorts the forwarding list. A legacy single URL is
// represented as priority 1; a modern list always republishes its first URL in
// the legacy field for old-secondary compatibility.
func (s EgressSettings) Canonical() (EgressSettings, error) {
	if _, err := parseProxy(s.Processing); err != nil {
		return EgressSettings{}, err
	}
	if len(s.ForwardProxies) > maxForwardProxies {
		return EgressSettings{}, errors.New("too many forwarding proxies")
	}
	out := EgressSettings{Processing: s.Processing, Forward: s.Forward}
	out.ForwardProxies = append([]ForwardProxySetting(nil), s.ForwardProxies...)
	if len(out.ForwardProxies) == 0 && out.Forward != "" {
		out.ForwardProxies = []ForwardProxySetting{{URL: out.Forward, Priority: 1}}
	}
	seenPriority := make(map[int]bool, len(out.ForwardProxies))
	seenURL := make(map[string]bool, len(out.ForwardProxies))
	for i := range out.ForwardProxies {
		entry := &out.ForwardProxies[i]
		entry.URL = strings.TrimSpace(entry.URL)
		if entry.Priority <= 0 || entry.Priority > 1_000_000 {
			return EgressSettings{}, errors.New("forwarding proxy priority must be between 1 and 1000000")
		}
		if seenPriority[entry.Priority] {
			return EgressSettings{}, errors.New("forwarding proxy priorities must be unique")
		}
		if _, err := parseProxy(entry.URL); err != nil {
			return EgressSettings{}, err
		}
		if entry.URL == "" || seenURL[entry.URL] {
			return EgressSettings{}, errors.New("forwarding proxy URLs must be non-empty and unique")
		}
		seenPriority[entry.Priority], seenURL[entry.URL] = true, true
	}
	slices.SortFunc(out.ForwardProxies, func(a, b ForwardProxySetting) int {
		if a.Priority != b.Priority {
			return a.Priority - b.Priority
		}
		return strings.Compare(a.URL, b.URL)
	})
	if len(out.ForwardProxies) > 0 {
		out.Forward = out.ForwardProxies[0].URL
	} else {
		if _, err := parseProxy(out.Forward); err != nil {
			return EgressSettings{}, err
		}
		out.Forward = ""
	}
	return out, nil
}

func (s EgressSettings) Validate() error {
	_, err := s.Canonical()
	return err
}

type forwardTarget struct {
	raw      string
	proxy    *url.URL
	priority int
}

type forwardRouteStamp struct {
	target   forwardTarget
	index    int
	sequence uint64
}

func (s forwardRouteStamp) key() string { return s.target.raw }

type egressPair struct {
	processing string
	forward    forwardRouteStamp
}

type forwardRouteChangeKind uint8

const (
	forwardRouteChangeConfigured forwardRouteChangeKind = iota
	forwardRouteChangeCommitted
	forwardRouteChangeProvisional
	forwardRouteChangeRestored
)

type EgressRoutes struct {
	mu        sync.Mutex
	bootstrap egressPair
	defaults  []forwardTarget
	targets   []forwardTarget
	sequence  uint64
	active    atomic.Pointer[egressPair]
	onChange  func(forwardRouteStamp, forwardRouteStamp, forwardRouteChangeKind)
}

type bootstrapProxyKey struct{}
type forwardProxyOverrideKey struct{}
type forwardRouteRefKey struct{}

type forwardRouteRef struct {
	mu    sync.Mutex
	stamp forwardRouteStamp
}

func (r *forwardRouteRef) set(stamp forwardRouteStamp) {
	r.mu.Lock()
	r.stamp = stamp
	r.mu.Unlock()
}
func (r *forwardRouteRef) get() forwardRouteStamp {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.stamp
}

func targetsFromSettings(s EgressSettings) []forwardTarget {
	out := make([]forwardTarget, 0, max(1, len(s.ForwardProxies)))
	for _, entry := range s.ForwardProxies {
		u, _ := parseProxy(entry.URL)
		out = append(out, forwardTarget{raw: entry.URL, proxy: u, priority: entry.Priority})
	}
	if len(out) == 0 {
		out = append(out, forwardTarget{priority: 1}) // deployment-default direct route
	}
	return out
}

func NewEgressRoutes(defaults EgressSettings) (*EgressRoutes, error) {
	canonical, err := defaults.Canonical()
	if err != nil {
		return nil, err
	}
	targets := targetsFromSettings(canonical)
	r := &EgressRoutes{defaults: targets, targets: append([]forwardTarget(nil), targets...), sequence: 1}
	r.bootstrap = egressPair{processing: canonical.Processing, forward: forwardRouteStamp{target: targets[0], index: 0, sequence: 1}}
	initial := r.bootstrap
	r.active.Store(&initial)
	return r, nil
}

func sameTargets(a, b []forwardTarget) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].raw != b[i].raw || a[i].priority != b[i].priority {
			return false
		}
	}
	return true
}

func (r *EgressRoutes) setOnForwardChange(fn func(forwardRouteStamp, forwardRouteStamp, forwardRouteChangeKind)) {
	r.mu.Lock()
	r.onChange = fn
	r.mu.Unlock()
}

func (r *EgressRoutes) Apply(s EgressSettings) error {
	canonical, err := s.Canonical()
	if err != nil {
		return err
	}
	processing := canonical.Processing
	if processing == "" {
		processing = r.bootstrap.processing
	}
	targets := targetsFromSettings(canonical)
	if len(canonical.ForwardProxies) == 0 {
		targets = append([]forwardTarget(nil), r.defaults...)
	}

	r.mu.Lock()
	oldPair := r.active.Load()
	if oldPair.processing == processing && sameTargets(r.targets, targets) {
		r.mu.Unlock()
		return nil
	}
	r.targets = targets
	r.sequence++
	newPair := &egressPair{processing: processing, forward: forwardRouteStamp{target: targets[0], index: 0, sequence: r.sequence}}
	r.active.Store(newPair)
	callback := r.onChange
	old, next := oldPair.forward, newPair.forward
	r.mu.Unlock()
	if callback != nil {
		callback(old, next, forwardRouteChangeConfigured)
	}
	return nil
}

func (r *EgressRoutes) snapshot() (forwardRouteStamp, []forwardTarget) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active.Load().forward, append([]forwardTarget(nil), r.targets...)
}

func (r *EgressRoutes) selectTarget(expectedSequence uint64, index int) bool {
	return r.selectTargetFor(expectedSequence, index, forwardRouteChangeCommitted)
}

func (r *EgressRoutes) selectProvisionalTarget(expectedSequence uint64, index int) bool {
	return r.selectTargetFor(expectedSequence, index, forwardRouteChangeProvisional)
}

func (r *EgressRoutes) restoreProvisionalTarget(expectedSequence uint64, index int) bool {
	return r.selectTargetFor(expectedSequence, index, forwardRouteChangeRestored)
}

func (r *EgressRoutes) selectTargetFor(expectedSequence uint64, index int, kind forwardRouteChangeKind) bool {
	r.mu.Lock()
	oldPair := r.active.Load()
	if oldPair.forward.sequence != expectedSequence || index < 0 || index >= len(r.targets) || index == oldPair.forward.index {
		r.mu.Unlock()
		return false
	}
	r.sequence++
	newPair := &egressPair{processing: oldPair.processing, forward: forwardRouteStamp{target: r.targets[index], index: index, sequence: r.sequence}}
	r.active.Store(newPair)
	callback := r.onChange
	old, next := oldPair.forward, newPair.forward
	r.mu.Unlock()
	if callback != nil {
		callback(old, next, kind)
	}
	return true
}

func (r *EgressRoutes) alternateControlTarget() (forwardTarget, bool) {
	active, targets := r.snapshot()
	if len(targets) <= 1 {
		return forwardTarget{}, false
	}
	return targets[(active.index+1)%len(targets)], true
}

// controlTargets returns a stable route order for one bounded synchronization
// or billing round. Start with the user-traffic route, then walk every lower
// priority and finally any higher priority route. Single-proxy nodes may append
// a distinct deployment-time bootstrap route. minAttempts preserves the
// historical reconnect-on-a-fresh-pool behavior.
func (r *EgressRoutes) controlTargets(minAttempts int) []forwardTarget {
	active, targets := r.snapshot()
	ordered := make([]forwardTarget, 0, max(len(targets)+1, minAttempts))
	appendUnique := func(target forwardTarget) {
		for _, existing := range ordered {
			if existing.raw == target.raw {
				return
			}
		}
		ordered = append(ordered, target)
	}
	if active.index >= 0 && active.index < len(targets) {
		for index := active.index; index < len(targets); index++ {
			appendUnique(targets[index])
		}
		for index := 0; index < active.index; index++ {
			appendUnique(targets[index])
		}
	}
	// Preserve the old one-proxy bootstrap recovery without bypassing an
	// explicitly configured multi-proxy chain.
	if len(targets) <= 1 {
		appendUnique(r.bootstrap.forward.target)
	}
	if len(ordered) == 0 {
		ordered = append(ordered, forwardTarget{priority: 1})
	}
	for len(ordered) < minAttempts {
		ordered = append(ordered, ordered[0])
	}
	return ordered
}

func (r *EgressRoutes) Processing(original string) string {
	if r != nil {
		if p := r.active.Load().processing; p != "" {
			return p
		}
	}
	return original
}
func (r *EgressRoutes) forwarding(fallback func(*http.Request) (*url.URL, error)) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		proxy := r.active.Load().forward.target.proxy
		if override, ok := req.Context().Value(forwardProxyOverrideKey{}).(forwardTarget); ok {
			proxy = override.proxy
		} else if req.Context().Value(bootstrapProxyKey{}) == true && r.bootstrap.forward.target.proxy != nil {
			proxy = r.bootstrap.forward.target.proxy
		}
		if proxy != nil {
			return proxy, nil
		}
		if fallback != nil {
			return fallback(req)
		}
		return nil, nil
	}
}

// The HTTP/2 transport can reuse by origin before evaluating Transport.Proxy.
// Separate pools on an egress change, even while an old SSE stream stays open.
type forwardEgressPool struct {
	mu       sync.Mutex
	routes   *EgressRoutes
	key      string
	sequence uint64
	current  *http.Transport
	build    func(*url.URL) (*http.Transport, error)
}

func (p *forwardEgressPool) RoundTrip(req *http.Request) (*http.Response, error) {
	p.mu.Lock()
	next := p.routes.active.Load().forward
	key := next.key()
	if key != p.key || next.sequence != p.sequence {
		t, err := p.build(next.target.proxy)
		if err != nil {
			p.mu.Unlock()
			return nil, err
		}
		p.current.CloseIdleConnections()
		p.current, p.key, p.sequence = t, key, next.sequence
	}
	if ref, ok := req.Context().Value(forwardRouteRefKey{}).(*forwardRouteRef); ok {
		ref.set(next)
	}
	tr := p.current
	p.mu.Unlock()
	return tr.RoundTrip(req)
}
func (p *forwardEgressPool) closeIdle() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.current.CloseIdleConnections()
}
