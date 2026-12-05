package main

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func TestBoscCompressedHopAndCredentialIsolation(t *testing.T) {
	bosc := netip.MustParseAddr("192.0.2.10")
	for _, test := range []struct {
		name, upstream, relay string
		blob                  []byte
		enc, supplied         string
		status                int
	}{
		{"normal", "original-one", "hop-token", bytes.Repeat([]byte("manifest row x: 4, 328 \n"), 17000), "gzip", "", 201},
		{"uncompressible", "original-two", "hop-token", make([]byte, 9000), "", "", 201},
		{"small", "original-three", "hop-token", []byte("short"), "", "", 201},
		{"exact gzip limit", "one", "hop-token", bytes.Repeat([]byte("p"), 512<<10), "gzip", "", 201},
		{"first zstd", "two", "hop-token", bytes.Repeat([]byte("q"), 512<<10+1), "zstd", "", 201},
		{"large spooled", "two", "hop-token", bytes.Repeat([]byte("q"), 12<<20), "zstd", "", 201},
		{"preencoded", "one", "hop-token", bytes.Repeat([]byte("q"), 600000), "zstd", "zstd", 201},
		{"old large gzip", "one", "hop-token", bytes.Repeat([]byte("q"), 600000), "gzip", "gzip", 201},
		{"bad hop", "original-three", "other-token", []byte("short"), "", "", 401},
		{"no Ark key", "", "hop-token", []byte("short"), "", "", 401},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "uncompressible" {
				if _, e := rand.Read(test.blob); e != nil {
					t.Fatal(e)
				}
			}
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if test.status != 201 {
					t.Error("unexpected upstream request")
				}
				if r.Header.Get(hopHeader) != "" || r.Header.Get("Content-Encoding") != "" || r.Header.Get("X-Api-Key") != test.upstream || r.Header.Get("Authorization") != "Bearer "+test.upstream {
					t.Error("incorrect upstream headers")
				}
				data, err := io.ReadAll(r.Body)
				if err != nil || !bytes.Equal(data, test.blob) || r.ContentLength != int64(len(test.blob)) {
					t.Error("upstream body mismatch")
				}
				w.WriteHeader(201)
				_, _ = io.WriteString(w, "data: hi\n\n")
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
			}))
			defer upstream.Close()
			u, _ := url.Parse(upstream.URL)
			server := forwardArk(u, http.DefaultTransport, peerTokens{bosc: sha256.Sum256([]byte("hop-token"))}.authorize, maxBody)
			wire := test.blob
			switch test.supplied {
			case "gzip":
				wire = zipped(string(test.blob))
			case "zstd":
				enc, err := zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedFastest))
				if err != nil {
					t.Fatal(err)
				}
				wire = enc.EncodeAll(test.blob, nil)
				_ = enc.Close()
			}
			a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Content-Encoding") != test.enc {
					t.Error("wrong inter-site encoding")
				}
				if test.supplied != "" {
					in, err := io.ReadAll(r.Body)
					if err != nil || !bytes.Equal(in, wire) {
						t.Error("pre-encoded bytes changed")
					}
					r.Body = io.NopCloser(bytes.NewReader(in))
				}
				r.RemoteAddr = "192.0.2.10:51792"
				server.ServeHTTP(w, r)
			}))
			defer a.Close()
			u, _ = url.Parse(a.URL)
			req := httptest.NewRequest("POST", "/api/compatible/v1/messages", bytes.NewReader(wire))
			if test.supplied != "" {
				req.Header.Set("Content-Encoding", test.supplied)
			}
			req.RemoteAddr = "127.0.0.1:4000"
			req.Header.Set("X-Api-Key", test.upstream)
			req.Header.Set(hopHeader, "untrusted-client-supplied")
			out := httptest.NewRecorder()
			compressOnBosc(u, http.DefaultTransport, test.relay).ServeHTTP(out, req)
			if out.Code != test.status {
				t.Fatal(out.Code)
			}
			if test.status == 201 && !strings.Contains(out.Body.String(), "[DONE]") {
				t.Fatal("SSE incomplete")
			}
		})
	}
	h := peerTokens{bosc: sha256.Sum256([]byte("right"))}.authorize
	req := httptest.NewRequest("GET", "/v1/models", nil)
	req.Header.Set(hopHeader, "right")
	if _, s := h(req, netip.MustParseAddr("192.0.2.11"), "user-key", ""); s != 403 {
		t.Fatal("wrong source was allowed")
	}
	if _, s := h(req, bosc, "key1", "key2"); s != 401 {
		t.Fatal("ambiguous upstream credential")
	}
}
