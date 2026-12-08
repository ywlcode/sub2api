package site

import (
	"context"
	"encoding/json"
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

func newTestForwardFailoverController(t *testing.T, settings EgressSettings) (*EgressRoutes, *forwardFailoverController, context.Context) {
	t.Helper()
	routes, err := NewEgressRoutes(settings)
	require.NoError(t, err)
	primary, err := url.Parse("https://primary.test")
	require.NoError(t, err)
	controller := newForwardFailoverController(routes, primary, nil, nil)
	routes.setOnForwardChange(controller.routeChanged)
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	controller.start(ctx)
	return routes, controller, ctx
}

func TestForwardFailoverDivertsImmediatelyAndRestoresOnSuccessfulVerification(t *testing.T) {
	routes, controller, _ := newTestForwardFailoverController(t, EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17984", Priority: 10},
		{URL: "http://backup:17985", Priority: 20},
	}})

	probeStarted := make(chan struct{})
	releaseProbe := make(chan struct{})
	var once sync.Once
	controller.probe = func(ctx context.Context, target forwardTarget) bool {
		require.Equal(t, "http://primary:17984", target.raw)
		once.Do(func() { close(probeStarted) })
		select {
		case <-releaseProbe:
			return true
		case <-ctx.Done():
			return false
		}
	}
	original, _ := routes.snapshot()
	controller.forwardFailed(forwardObservation{
		Route: original, RequestID: "request-1", ConnectionID: "connection-1",
		Kind: "transport_error", Phase: "upload_idle",
	})
	diverted, _ := routes.snapshot()
	require.Equal(t, 1, diverted.index, "new traffic must divert synchronously after the first eligible failure")
	require.Equal(t, "http://backup:17985", diverted.target.raw)
	<-probeStarted
	close(releaseProbe)
	require.Eventually(t, func() bool {
		active, _ := routes.snapshot()
		return active.index == 0 && active.target.raw == "http://primary:17984"
	}, time.Second, time.Millisecond)
}

func TestForwardFailoverKeepsBackupWhenConfirmationWindowFindsNoHealthyPrimary(t *testing.T) {
	routes, controller, ctx := newTestForwardFailoverController(t, EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17984", Priority: 10},
		{URL: "http://backup:17985", Priority: 20},
	}})
	controller.policy.window = 30 * time.Millisecond
	var mu sync.Mutex
	healthy := map[string]bool{"http://primary:17984": false, "http://backup:17985": true}
	controller.probe = func(_ context.Context, target forwardTarget) bool {
		mu.Lock()
		defer mu.Unlock()
		return healthy[target.raw]
	}
	original, _ := routes.snapshot()
	controller.forwardFailed(forwardObservation{Route: original, RequestID: "request-1", ConnectionID: "connection-1", Kind: "proxy_connect_unavailable"})
	require.Equal(t, 1, routes.active.Load().forward.index)
	require.Eventually(t, func() bool {
		controller.mu.Lock()
		defer controller.mu.Unlock()
		return controller.incident == nil
	}, time.Second, time.Millisecond)
	active, _ := routes.snapshot()
	require.Equal(t, 1, active.index)

	mu.Lock()
	healthy["http://primary:17984"] = true
	mu.Unlock()
	now := time.Now()
	controller.now = func() time.Time { return now }
	controller.policy.recoveryHealthy = 60 * time.Second
	controller.recoveryStep(ctx)
	require.Equal(t, 1, routes.active.Load().forward.index)
	now = now.Add(59 * time.Second)
	controller.recoveryStep(ctx)
	require.Equal(t, 1, routes.active.Load().forward.index)
	now = now.Add(time.Second)
	controller.recoveryStep(ctx)
	require.Equal(t, 0, routes.active.Load().forward.index)
}

func TestForwardFailoverFreshOriginalSuccessEndsProvisionalDiversion(t *testing.T) {
	routes, controller, _ := newTestForwardFailoverController(t, EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17984", Priority: 10},
		{URL: "http://backup:17985", Priority: 20},
	}})
	controller.probe = func(ctx context.Context, _ forwardTarget) bool {
		<-ctx.Done()
		return false
	}
	original, _ := routes.snapshot()
	controller.forwardFailed(forwardObservation{Route: original, RequestID: "failed", ConnectionID: "failed", Kind: "kernel_transport_timeout"})
	require.Equal(t, 1, routes.active.Load().forward.index)
	controller.forwardSucceeded(forwardObservation{Route: original, RequestID: "healthy", ConnectionID: "fresh", Reused: false})
	require.Eventually(t, func() bool { return routes.active.Load().forward.index == 0 }, time.Second, time.Millisecond)
}

func TestForwardFailoverCountsOnlyFreshPreResponseTransportFailures(t *testing.T) {
	routes, controller, _ := newTestForwardFailoverController(t, EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17984", Priority: 10},
		{URL: "http://backup:17985", Priority: 20},
	}})
	controller.probe = func(ctx context.Context, _ forwardTarget) bool {
		<-ctx.Done()
		return false
	}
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
	require.Equal(t, 0, routes.active.Load().forward.index)
	controller.mu.Lock()
	require.Nil(t, controller.incident)
	controller.mu.Unlock()

	controller.forwardFailed(forwardObservation{
		Route: stamp, RequestID: "eligible", ConnectionID: "eligible",
		Kind: "network_timeout", Phase: "upload_idle", RequestUploaded: false,
	})
	require.Equal(t, 1, routes.active.Load().forward.index)
}

func TestForwardFailoverCascadesProvisionalDiversionAcrossPriorities(t *testing.T) {
	routes, controller, _ := newTestForwardFailoverController(t, EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://direct:17984", Priority: 10},
		{URL: "http://cpe-relay:17985", Priority: 20},
		{URL: "http://office-relay:17983", Priority: 30},
	}})
	controller.probe = func(ctx context.Context, _ forwardTarget) bool {
		<-ctx.Done()
		return false
	}
	primary, _ := routes.snapshot()
	controller.forwardFailed(forwardObservation{Route: primary, RequestID: "direct-failed", ConnectionID: "direct-failed", Kind: "proxy_connect_unavailable"})
	relay, _ := routes.snapshot()
	require.Equal(t, 1, relay.index)
	controller.forwardFailed(forwardObservation{Route: relay, RequestID: "relay-failed", ConnectionID: "relay-failed", Kind: "proxy_connect_unavailable"})
	office, _ := routes.snapshot()
	require.Equal(t, 2, office.index)
	require.Equal(t, "http://office-relay:17983", office.target.raw)
}

func TestForwardFailoverUnchangedSettingsDoNotCancelProvisionalDiversion(t *testing.T) {
	targets := []ForwardProxySetting{
		{URL: "http://primary:17984", Priority: 10},
		{URL: "http://backup:17985", Priority: 20},
	}
	routes, controller, _ := newTestForwardFailoverController(t, EgressSettings{ForwardProxies: targets})
	controller.probe = func(ctx context.Context, _ forwardTarget) bool {
		<-ctx.Done()
		return false
	}
	primary, _ := routes.snapshot()
	controller.forwardFailed(forwardObservation{Route: primary, RequestID: "failed", ConnectionID: "failed", Kind: "transport_reset"})
	require.Equal(t, 1, routes.active.Load().forward.index)
	require.NoError(t, routes.Apply(EgressSettings{ForwardProxies: targets}))
	require.Equal(t, 1, routes.active.Load().forward.index)
	controller.mu.Lock()
	require.NotNil(t, controller.incident)
	controller.mu.Unlock()
}

func TestForwardFailoverDeduplicatesLateOriginalFailuresDuringDiversion(t *testing.T) {
	routes, controller, _ := newTestForwardFailoverController(t, EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: "http://primary:17984", Priority: 10},
		{URL: "http://backup:17985", Priority: 20},
	}})
	controller.probe = func(ctx context.Context, _ forwardTarget) bool {
		<-ctx.Done()
		return false
	}
	original, _ := routes.snapshot()
	controller.forwardFailed(forwardObservation{Route: original, RequestID: "one", ConnectionID: "same", Kind: "transport_reset"})
	controller.forwardFailed(forwardObservation{Route: original, RequestID: "two", ConnectionID: "same", Kind: "transport_reset"})
	controller.forwardFailed(forwardObservation{Route: original, RequestID: "one", ConnectionID: "other", Kind: "transport_reset"})
	controller.mu.Lock()
	require.NotNil(t, controller.incident)
	require.Equal(t, 1, controller.incident.score)
	controller.mu.Unlock()
	require.Equal(t, 1, routes.active.Load().forward.index)
}
