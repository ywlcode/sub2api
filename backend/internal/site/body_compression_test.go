package site

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/bodycompression"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestControlCompressionBothDirectionsAndExactWireBytes(t *testing.T) {
	r := gin.New()
	type coding struct{ in, out string }
	seen := make(chan coding, 1)
	for _, path := range []string{SyncPath, DeliveryPath} {
		r.POST(path, func(c *gin.Context) {
			var in SyncRequest
			if err := decodeSiteRequest(c, &in); err != nil {
				c.AbortWithStatus(400)
				return
			}
			encodeSiteResponse(c, in)
			seen <- coding{c.GetHeader("Content-Encoding"), c.Writer.Header().Get("Content-Encoding")}
		})
	}
	srv := httptest.NewServer(r)
	defer srv.Close()
	m, err := New(Config{Mode: Secondary, ID: "s", PrimaryURL: srv.URL, AllowHTTP: true, Token: strings.Repeat("x", 32)}, &testStore{}, 2<<20)
	require.NoError(t, err)
	defer m.Stop()
	m.peerZstd.Store(true)
	for _, path := range []string{SyncPath, DeliveryPath} {
		for _, tc := range []struct {
			n   int
			enc string
		}{{1023, ""}, {1024, "gzip"}, {524288, "gzip"}, {524289, "zstd"}} {
			t.Run(fmt.Sprintf("%s/%d", path, tc.n), func(t *testing.T) {
				input := SyncRequest{Protocol: ProtocolVersion, NodeID: "s"}
				base, err := json.Marshal(input)
				require.NoError(t, err)
				input.Schema = strings.Repeat("x", tc.n-len(base))
				var out SyncRequest
				st, err := m.postSite(t.Context(), srv.Client(), path, &input, &out)
				require.NoError(t, err)
				require.Equal(t, input, out)
				require.Equal(t, coding{tc.enc, tc.enc}, <-seen)
				require.Equal(t, tc.n, st.uploadJSON)
				require.EqualValues(t, tc.n, st.downloadJSON)
				require.EqualValues(t, st.uploadWire, st.downloadWire)
				if tc.enc == "" {
					require.Equal(t, tc.n, st.uploadWire)
				} else {
					require.Less(t, st.uploadWire, tc.n)
				}
			})
		}
	}
}

func TestCodecRollbackKeepsOutboxUntilLegacyReceipt(t *testing.T) {
	token := strings.Repeat("s", 32)
	remote := &deliveryTestStore{wait: make(chan struct{})}
	close(remote.wait)
	p, err := New(Config{Mode: Primary, ID: "primary", Peers: []Peer{{ID: "office", Token: token}}}, remote, 2<<20)
	require.NoError(t, err)
	router := gin.New()
	router.POST(SyncPath, p.SyncHandler)
	router.POST(DeliveryPath, p.DeliveryHandler)
	var legacy atomic.Bool
	deliveries := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == DeliveryPath {
			deliveries <- r.Header.Get("Content-Encoding")
		}
		if !legacy.Load() {
			router.ServeHTTP(w, r)
			return
		}
		if r.Header.Get("Content-Encoding") == "zstd" {
			w.WriteHeader(400)
			return
		}
		r.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, r)
		for k, v := range rec.Header() {
			if k != "Accept-Encoding" {
				w.Header()[k] = v
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	}))
	defer server.Close()
	local := &deliveryTestStore{}
	m, err := New(Config{Mode: Secondary, ID: "office", Token: token, PrimaryURL: server.URL, AllowHTTP: true}, local, 2<<20)
	require.NoError(t, err)
	defer m.Stop()
	require.False(t, m.peerZstd.Load())
	require.NoError(t, m.syncOnce(t.Context()))
	require.True(t, m.peerZstd.Load())
	event := Event{ID: 24, Kind: "usage", Payload: json.RawMessage(`{"cost":1.23456789,"pad":"` + strings.Repeat("a", 600<<10) + `"}`)}
	local.pending = []Event{event}
	legacy.Store(true)
	ok, err := m.deliverOnce(t.Context())
	require.Error(t, err)
	require.False(t, ok)
	require.False(t, m.peerZstd.Load())
	require.Equal(t, []Event{event}, local.pending)
	require.Equal(t, "zstd", <-deliveries)
	require.Empty(t, deliveries, "must never immediately replay an event")
	ok, err = m.deliverOnce(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "gzip", <-deliveries)
	require.Empty(t, local.pending)
	require.NoError(t, m.syncOnce(t.Context()))
	require.False(t, m.peerZstd.Load())
	legacy.Store(false)
	require.NoError(t, m.syncOnce(t.Context()))
	require.True(t, m.peerZstd.Load())
	legacy.Store(true)
	require.NoError(t, m.syncOnce(t.Context()))
	require.False(t, m.peerZstd.Load(), "small legacy heartbeat withdraws capability")
}

func TestModelForwardCodingAndPreservedInput(t *testing.T) {
	type packet struct {
		coding string
		wire   []byte
		length int64
	}
	seen := make(chan packet, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(400)
			return
		}
		seen <- packet{r.Header.Get("Content-Encoding"), b, r.ContentLength}
		w.WriteHeader(204)
	}))
	defer server.Close()
	m, err := New(Config{Mode: Secondary, ID: "office", Token: strings.Repeat("z", 32), AllowHTTP: true, PrimaryURL: server.URL}, &testStore{}, 4<<20)
	require.NoError(t, err)
	defer m.Stop()
	m.current.Store(&lease{expires: time.Now().Add(time.Hour)})
	router := gin.New()
	router.Use(m.Ingress())
	router.POST("/v1/responses", func(c *gin.Context) { c.AbortWithStatus(500) })
	for _, tc := range []struct {
		n              int
		modern         bool
		supplied, want string
	}{
		{1023, true, "", ""}, {1024, true, "", "gzip"}, {524288, true, "", "gzip"}, {524289, true, "", "zstd"},
		{600000, false, "", "gzip"}, {600000, true, "identity", "zstd"}, {600000, true, "gzip", "gzip"}, {600000, true, "zstd", "zstd"},
	} {
		raw := []byte(`{"model":"foreign","input":""}`)
		raw = bytes.Replace(raw, []byte(`""`), []byte(`"`+strings.Repeat("w", tc.n-len(raw))+`"`), 1)
		wire := raw
		switch tc.supplied {
		case "gzip":
			wire, err = compress(raw)
		case "zstd":
			wire, _, err = bodycompression.Pack(t.Context(), raw, true)
		}
		require.NoError(t, err)
		r := httptest.NewRequestWithContext(t.Context(), "POST", "/v1/responses", bytes.NewReader(wire))
		r.Header.Set("Content-Type", "application/json")
		if tc.supplied != "" {
			r.Header.Set("Content-Encoding", tc.supplied)
		}
		m.peerZstd.Store(tc.modern)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, r)
		require.Equal(t, 204, rec.Code)
		got := <-seen
		require.Equal(t, tc.want, got.coding)
		require.EqualValues(t, len(got.wire), got.length)
		if tc.supplied == "gzip" || tc.supplied == "zstd" {
			require.Equal(t, wire, got.wire)
		}
		dec, err := bodycompression.Reader(bytes.NewReader(got.wire), got.coding)
		require.NoError(t, err)
		data, err := io.ReadAll(dec)
		require.NoError(t, err)
		require.NoError(t, dec.Close())
		require.Equal(t, raw, data)
	}
}

func TestDamagedOrExcessiveControlBodyDoesNotReachLedger(t *testing.T) {
	token := strings.Repeat("x", 32)
	store := &deliveryTestStore{wait: make(chan struct{}), started: make(chan struct{}, 1)}
	close(store.wait)
	p, err := New(Config{Mode: Primary, ID: "primary", Peers: []Peer{{ID: "office", Token: token}}}, store, 2<<20)
	require.NoError(t, err)
	router := gin.New()
	router.POST(DeliveryPath, p.DeliveryHandler)
	raw, err := json.Marshal(SyncRequest{Protocol: ProtocolVersion, NodeID: "office", Schema: store.Schema(), Events: []Event{{ID: 9, Kind: "usage", Payload: json.RawMessage(`{"n":1.0000001,"text":"` + strings.Repeat("a", 600000) + `"}`)}}})
	require.NoError(t, err)
	frame, enc, err := bodycompression.Pack(t.Context(), raw, true)
	require.NoError(t, err)
	require.Equal(t, "zstd", enc)
	damaged := bytes.Clone(frame)
	damaged[len(damaged)-1] ^= 0x80
	// A stream of valid frames that expands past the JSON cap must not reach
	// receipt processing even if every individual frame is valid.
	bomb := bytes.Repeat(frame, maxSyncBody/len(raw)+1)
	for _, tc := range []struct {
		enc  string
		data []byte
	}{{"zstd", damaged}, {"zstd", frame[:len(frame)-2]}, {"zstd", bomb}, {"gzip, zstd", frame}} {
		r := httptest.NewRequestWithContext(t.Context(), "POST", DeliveryPath, bytes.NewReader(tc.data))
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Set("Content-Encoding", tc.enc)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, r)
		require.Equal(t, 400, w.Code)
		require.Empty(t, store.started, "invalid control body must never reach the ledger")
	}
}
