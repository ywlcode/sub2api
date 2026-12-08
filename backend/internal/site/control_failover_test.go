package site

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestSiteControlPlaneTriesAllThreeForwardingProxies(t *testing.T) {
	gin.SetMode(gin.TestMode)
	token := strings.Repeat("c", 32)
	remote := &deliveryTestStore{wait: make(chan struct{}), started: make(chan struct{}, 1)}
	close(remote.wait)
	primary, err := New(Config{Mode: Primary, ID: "main", Peers: []Peer{{ID: "office", Token: token}}}, remote, 1<<20)
	require.NoError(t, err)
	defer primary.Stop()
	router := gin.New()
	router.POST(SyncPath, primary.SyncHandler)
	router.POST(DeliveryPath, primary.DeliveryHandler)

	type calls struct {
		sync.Mutex
		paths []string
	}
	bad := func(record *calls) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			record.Lock()
			record.paths = append(record.paths, r.URL.Path)
			record.Unlock()
			http.Error(w, "route unavailable", http.StatusServiceUnavailable)
		}))
	}
	var firstCalls, secondCalls, thirdCalls calls
	first := bad(&firstCalls)
	defer first.Close()
	second := bad(&secondCalls)
	defer second.Close()
	third := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		thirdCalls.Lock()
		thirdCalls.paths = append(thirdCalls.paths, r.URL.Path)
		thirdCalls.Unlock()
		router.ServeHTTP(w, r)
	}))
	defer third.Close()

	routes, err := NewEgressRoutes(EgressSettings{ForwardProxies: []ForwardProxySetting{
		{URL: first.URL, Priority: 10},
		{URL: second.URL, Priority: 20},
		{URL: third.URL, Priority: 30},
	}})
	require.NoError(t, err)
	local := &deliveryTestStore{}
	secondary, err := New(Config{
		Mode: "secondary", ID: "office", PrimaryURL: "http://primary.invalid", AllowHTTP: true,
		Token: token, Egress: routes,
	}, local, 1<<20)
	require.NoError(t, err)
	defer secondary.Stop()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, secondary.syncOnce(ctx), "configuration sync must reach the third proxy")
	active, _ := routes.snapshot()
	require.Equal(t, 0, active.index, "control fallback must not change the model forwarding route")

	local.mu.Lock()
	local.pending = []Event{{ID: 77, Kind: "billing", Payload: json.RawMessage(`{"amount":0.125}`)}}
	local.mu.Unlock()
	delivered, err := secondary.deliverOnce(ctx)
	require.NoError(t, err, "billing delivery must reach the third proxy")
	require.True(t, delivered)
	active, _ = routes.snapshot()
	require.Equal(t, 0, active.index)

	for _, observed := range []*calls{&firstCalls, &secondCalls, &thirdCalls} {
		observed.Lock()
		require.Contains(t, observed.paths, SyncPath)
		require.Contains(t, observed.paths, DeliveryPath)
		observed.Unlock()
	}
	pending, err := local.Pending(ctx, DeliveryBatch)
	require.NoError(t, err)
	require.Empty(t, pending)
}
