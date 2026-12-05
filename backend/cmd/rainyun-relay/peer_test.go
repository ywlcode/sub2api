package main

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTwoSitesForwardOnlyTheirRequestCredential(t *testing.T) {
	dir := t.TempDir()
	a, b := strings.Repeat("a", 40), strings.Repeat("b", 40)
	for peer, token := range map[string]string{"192.0.2.1": a, "192.0.2.2": b} {
		if e := os.WriteFile(filepath.Join(dir, peer), []byte(token+"\n"), 0600); e != nil {
			t.Fatal(e)
		}
	}
	peers, e := loadPeers(dir)
	if e != nil {
		t.Fatal(e)
	}
	for _, tc := range []struct {
		name, src, hop, ark, other string
		status                     int
	}{
		{"first", "192.0.2.1", a, "key-one", "", 204},
		{"second", "192.0.2.2", b, "key-two", "key-two", 204},
		{"rotation without editing A", "192.0.2.2", b, "new-key", "", 204},
		{"no fallback", "192.0.2.1", a, "", "", 401},
		{"crossed source", "192.0.2.2", a, "key-one", "", 401},
		{"old account token", "192.0.2.1", a, a, "", 401},
		{"other hop token as upstream", "192.0.2.1", a, b, "", 401},
		{"conflicting credentials", "192.0.2.1", a, "key-one", "key-two", 401},
		{"duplicate upstream", "192.0.2.1", a, "key-one", "", 401},
		{"duplicate hop", "192.0.2.1", a, "key-one", "", 401},
		{"wrong source", "192.0.2.3", a, "key-one", "", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := make(chan bool, 1)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called <- true
				if r.Header.Get(hopHeader) != "" || r.Header.Get("Authorization") != "Bearer "+tc.ark || r.Header.Get("X-Api-Key") != tc.ark {
					t.Error("upstream got incorrect credentials")
				}
				w.WriteHeader(204)
			}))
			defer up.Close()
			u, _ := url.Parse(up.URL)
			handler := forwardArk(u, http.DefaultTransport, peers.authorize, maxBody)
			req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader("{}"))
			req.RemoteAddr = netip.AddrPortFrom(netip.MustParseAddr(tc.src), 1234).String()
			req.Header.Set(hopHeader, tc.hop)
			if tc.ark != "" {
				req.Header.Set("Authorization", "Bearer "+tc.ark)
			}
			if tc.other != "" {
				req.Header.Set("X-Api-Key", tc.other)
			}
			if tc.name == "duplicate upstream" {
				req.Header.Add("Authorization", "Bearer extra")
			}
			if tc.name == "duplicate hop" {
				req.Header.Add(hopHeader, tc.hop)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)
			if w.Code != tc.status || (len(called) > 0) != (tc.status == 204) {
				t.Fatalf("got %d; upstream calls %d", w.Code, len(called))
			}
		})
	}
	if err := os.WriteFile(filepath.Join(dir, "192.0.2.2"), []byte(a), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := loadPeers(dir); err == nil {
		t.Fatal("shared hop credential accepted")
	}
}
