package site

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestEgressSettingsCanonicalizesPriorityAndLegacyFallback(t *testing.T) {
	legacy, err := (EgressSettings{Forward: "http://legacy:17982"}).Canonical()
	require.NoError(t, err)
	require.Equal(t, []ForwardProxySetting{{URL: "http://legacy:17982", Priority: 1}}, legacy.ForwardProxies)

	modern, err := (EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://backup:17983", Priority: 20},
		{URL: "http://primary:17982", Priority: 10},
	}}).Canonical()
	require.NoError(t, err)
	require.Equal(t, "http://primary:17982", modern.Forward)
	require.Equal(t, []ForwardProxySetting{
		{URL: "http://primary:17982", Priority: 10},
		{URL: "http://backup:17983", Priority: 20},
	}, modern.ForwardProxies)

	for _, invalid := range []EgressSettings{
		{ForwardProxies: []ForwardProxySetting{{URL: "http://one:1", Priority: 1}, {URL: "http://two:2", Priority: 1}}},
		{ForwardProxies: []ForwardProxySetting{{URL: "http://one:1", Priority: 1}, {URL: "http://one:1", Priority: 2}}},
		{ForwardProxies: []ForwardProxySetting{{URL: "http://one:1", Priority: 0}}},
	} {
		require.Error(t, invalid.Validate())
	}
}

func TestEgressSettingsModernJSONKeepsLegacyHighestPriorityField(t *testing.T) {
	settings, err := (EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://backup:17983", Priority: 20},
		{URL: "http://primary:17982", Priority: 10},
	}}).Canonical()
	require.NoError(t, err)
	raw, err := json.Marshal(settings)
	require.NoError(t, err)

	var legacy struct {
		Forward string `json:"forward_proxy_url"`
	}
	require.NoError(t, json.Unmarshal(raw, &legacy))
	require.Equal(t, "http://primary:17982", legacy.Forward)
}

func TestForwardFailoverUsesRealTransportEvidenceAndReturnsAfterContinuousHealth(t *testing.T) {
	routes, err := NewEgressRoutes(EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17982", Priority: 10},
		{URL: "http://backup:17983", Priority: 20},
	}})
	require.NoError(t, err)
	primary, _ := url.Parse("https://primary.test")
	controller := newForwardFailoverController(routes, primary, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	controller.start(ctx)

	var mu sync.Mutex
	healthy := map[string]bool{"http://primary:17982": false, "http://backup:17983": true}
	controller.probe = func(_ context.Context, target forwardTarget) bool {
		mu.Lock()
		defer mu.Unlock()
		return healthy[target.raw]
	}
	stamp, _ := routes.snapshot()
	failure := func(request, connection string) {
		controller.forwardFailed(forwardObservation{Route: stamp, RequestID: request, ConnectionID: connection, Kind: "unexpected_eof"})
	}
	failure("request-1", "connection-1")
	require.Eventually(t, func() bool {
		controller.mu.Lock()
		defer controller.mu.Unlock()
		return controller.incident != nil && controller.incident.score == 1 && controller.incident.activePathFailed
	}, time.Second, time.Millisecond)
	failure("request-2", "connection-2")
	failure("request-3", "connection-3")
	failure("request-4", "connection-4")
	require.Eventually(t, func() bool {
		active, _ := routes.snapshot()
		return active.index == 1 && active.target.raw == "http://backup:17983"
	}, time.Second, time.Millisecond)

	require.NoError(t, routes.Apply(EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17982", Priority: 10},
		{URL: "http://backup:17983", Priority: 20},
	}}))
	fallback, _ := routes.snapshot()
	require.Equal(t, 1, fallback.index, "unchanged five-second sync settings must not force traffic back to the failed primary")
	controller.forwardFailed(forwardObservation{Route: fallback, RequestID: "slow", ConnectionID: "slow", Kind: "timeout_response_headers"})
	controller.forwardFailed(forwardObservation{Route: fallback, RequestID: "duplicate-a", ConnectionID: "same", Kind: "unexpected_eof"})
	controller.forwardFailed(forwardObservation{Route: fallback, RequestID: "duplicate-b", ConnectionID: "same", Kind: "unexpected_eof"})
	controller.mu.Lock()
	require.NotNil(t, controller.incident)
	require.Equal(t, 1, controller.incident.score)
	controller.mu.Unlock()

	controller.forwardSucceeded(forwardObservation{Route: fallback, RequestID: "healthy", ConnectionID: "fresh", Reused: false})
	controller.mu.Lock()
	require.Nil(t, controller.incident)
	controller.mu.Unlock()

	mu.Lock()
	healthy["http://primary:17982"] = true
	mu.Unlock()
	now := time.Now()
	controller.now = func() time.Time { return now }
	controller.policy.recoveryHealthy = 60 * time.Second
	controller.recoveryStep(ctx)
	active, _ := routes.snapshot()
	require.Equal(t, 1, active.index)
	now = now.Add(59 * time.Second)
	controller.recoveryStep(ctx)
	active, _ = routes.snapshot()
	require.Equal(t, 1, active.index)
	now = now.Add(time.Second)
	controller.recoveryStep(ctx)
	active, _ = routes.snapshot()
	require.Equal(t, 0, active.index)
	require.Equal(t, "http://primary:17982", active.target.raw)
}

func TestForwardFailoverRequiresFourEvidenceWithinSixSeconds(t *testing.T) {
	routes, err := NewEgressRoutes(EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17982", Priority: 1}, {URL: "http://backup:17983", Priority: 2},
	}})
	require.NoError(t, err)
	primary, _ := url.Parse("https://primary.test")
	controller := newForwardFailoverController(routes, primary, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	controller.start(ctx)
	controller.probe = func(_ context.Context, target forwardTarget) bool { return target.raw == "http://backup:17983" }
	now := time.Now()
	controller.now = func() time.Time { return now }
	stamp, _ := routes.snapshot()
	controller.forwardFailed(forwardObservation{Route: stamp, RequestID: "one", ConnectionID: "one", Kind: "unexpected_eof"})
	require.Eventually(t, func() bool {
		controller.mu.Lock()
		defer controller.mu.Unlock()
		return controller.incident != nil && controller.incident.score == 1 && controller.incident.activePathFailed
	}, time.Second, time.Millisecond)
	now = now.Add(7 * time.Second)
	controller.forwardFailed(forwardObservation{Route: stamp, RequestID: "two", ConnectionID: "two", Kind: "unexpected_eof"})
	controller.forwardFailed(forwardObservation{Route: stamp, RequestID: "three", ConnectionID: "three", Kind: "unexpected_eof"})
	active, _ := routes.snapshot()
	require.Equal(t, 0, active.index)
}

func TestForwardFailoverWaitsForActivePathVerificationFailure(t *testing.T) {
	routes, err := NewEgressRoutes(EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17982", Priority: 1}, {URL: "http://backup:17983", Priority: 2},
	}})
	require.NoError(t, err)
	primary, _ := url.Parse("https://primary.test")
	controller := newForwardFailoverController(routes, primary, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	controller.start(ctx)

	activeStarted := make(chan struct{})
	releaseActive := make(chan struct{})
	var once sync.Once
	controller.probe = func(_ context.Context, target forwardTarget) bool {
		if target.raw == "http://primary:17982" {
			once.Do(func() { close(activeStarted) })
			<-releaseActive
			return true
		}
		return true
	}
	stamp, _ := routes.snapshot()
	for i := 0; i < 4; i++ {
		controller.forwardFailed(forwardObservation{
			Route: stamp, RequestID: fmt.Sprintf("request-%d", i), ConnectionID: fmt.Sprintf("connection-%d", i), Kind: "unexpected_eof",
		})
	}
	<-activeStarted
	active, _ := routes.snapshot()
	require.Equal(t, 0, active.index, "user failures alone must not switch before the active path check finishes")
	close(releaseActive)
	require.Eventually(t, func() bool {
		controller.mu.Lock()
		defer controller.mu.Unlock()
		return controller.incident == nil
	}, time.Second, time.Millisecond)
	active, _ = routes.snapshot()
	require.Equal(t, 0, active.index, "a successful active-path check must keep the higher-priority route")
}

func TestForwardFailoverCancelsBackupSwitchAfterFreshActiveSuccess(t *testing.T) {
	routes, err := NewEgressRoutes(EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17982", Priority: 1}, {URL: "http://backup:17983", Priority: 2},
	}})
	require.NoError(t, err)
	primary, _ := url.Parse("https://primary.test")
	controller := newForwardFailoverController(routes, primary, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	controller.start(ctx)

	backupStarted := make(chan struct{})
	releaseBackup := make(chan struct{})
	var once sync.Once
	controller.probe = func(_ context.Context, target forwardTarget) bool {
		if target.raw == "http://primary:17982" {
			return false
		}
		once.Do(func() { close(backupStarted) })
		<-releaseBackup
		return true
	}
	stamp, _ := routes.snapshot()
	for i := 0; i < 4; i++ {
		controller.forwardFailed(forwardObservation{
			Route: stamp, RequestID: fmt.Sprintf("request-%d", i), ConnectionID: fmt.Sprintf("connection-%d", i), Kind: "unexpected_eof",
		})
	}
	<-backupStarted
	controller.forwardSucceeded(forwardObservation{Route: stamp, RequestID: "recovered", ConnectionID: "fresh", Reused: false})
	close(releaseBackup)
	time.Sleep(20 * time.Millisecond)
	active, _ := routes.snapshot()
	require.Equal(t, 0, active.index, "a fresh completed request must cancel an in-flight fallback decision")
}

func TestForwardFailoverCountsOnlyFreshPreResponseTransportFailures(t *testing.T) {
	routes, err := NewEgressRoutes(EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17984", Priority: 1}, {URL: "http://backup:17985", Priority: 2},
	}})
	require.NoError(t, err)
	primary, _ := url.Parse("https://primary.test")
	controller := newForwardFailoverController(routes, primary, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	controller.start(ctx)
	controller.probe = func(_ context.Context, target forwardTarget) bool { return target.raw != "http://primary:17984" }
	stamp, _ := routes.snapshot()

	ignored := []forwardObservation{
		{Route: stamp, RequestID: "reused", ConnectionID: "reused", Kind: "transport_reset", Reused: true},
		{Route: stamp, RequestID: "stream", ConnectionID: "stream", Kind: "transport_reset", ResponseStarted: true},
		{Route: stamp, RequestID: "slow", ConnectionID: "slow", Kind: "timeout_response_headers"},
		{Route: stamp, RequestID: "generic-timeout", ConnectionID: "generic-timeout", Kind: "network_timeout", Phase: "response_headers", RequestUploaded: true},
		{Route: stamp, RequestID: "caller-deadline", ConnectionID: "caller-deadline", Kind: "request_deadline", Phase: "upload_idle"},
		{Route: stamp, RequestID: "proxy-auth", ConnectionID: "proxy-auth", Kind: "proxy_connect_rejected"},
	}
	for _, observation := range ignored {
		controller.forwardFailed(observation)
	}
	controller.mu.Lock()
	require.Nil(t, controller.incident)
	controller.mu.Unlock()

	eligible := []forwardObservation{
		{Kind: "kernel_transport_timeout"},
		{Kind: "proxy_connect_unavailable"},
		{Kind: "network_timeout", Phase: "upload_idle", RequestUploaded: false},
		{Kind: "unexpected_eof"},
	}
	for i, observation := range eligible {
		observation.Route = stamp
		observation.RequestID = fmt.Sprintf("request-%d", i)
		observation.ConnectionID = fmt.Sprintf("connection-%d", i)
		controller.forwardFailed(observation)
	}
	require.Eventually(t, func() bool {
		active, _ := routes.snapshot()
		return active.index == 1
	}, time.Second, time.Millisecond)
}

func TestForwardFailoverTriesEveryLowerPriorityProxy(t *testing.T) {
	routes, err := NewEgressRoutes(EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://direct:17984", Priority: 10},
		{URL: "http://cpe-relay:17985", Priority: 20},
		{URL: "http://office-relay:17983", Priority: 30},
	}})
	require.NoError(t, err)
	primary, _ := url.Parse("https://primary.test")
	controller := newForwardFailoverController(routes, primary, nil, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	controller.start(ctx)
	var mu sync.Mutex
	var probed []string
	controller.probe = func(_ context.Context, target forwardTarget) bool {
		mu.Lock()
		probed = append(probed, target.raw)
		mu.Unlock()
		return target.raw == "http://office-relay:17983"
	}
	stamp, _ := routes.snapshot()
	for i := 0; i < 4; i++ {
		controller.forwardFailed(forwardObservation{
			Route: stamp, RequestID: fmt.Sprintf("request-%d", i), ConnectionID: fmt.Sprintf("connection-%d", i), Kind: "proxy_connect_unavailable",
		})
	}
	require.Eventually(t, func() bool {
		active, _ := routes.snapshot()
		return active.index == 2
	}, time.Second, time.Millisecond)
	mu.Lock()
	require.Contains(t, probed, "http://cpe-relay:17985")
	require.Contains(t, probed, "http://office-relay:17983")
	mu.Unlock()
}
