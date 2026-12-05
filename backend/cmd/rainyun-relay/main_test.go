package main

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strings"
	"testing"

	"github.com/klauspost/compress/zstd"
)

func zipped(s string) []byte {
	var b bytes.Buffer
	g := gzip.NewWriter(&b)
	_, _ = io.WriteString(g, s)
	_ = g.Close()
	return b.Bytes()
}
func TestRelay(t *testing.T) {
	for _, tc := range []struct {
		name, src, path, want string
		enc                   string
		allow, valid          bool
		code                  int
	}{
		{"gzip", "{\"kept\": true}", "/v1/responses", "/api/v3/responses", "gzip", true, true, 201},
		{"spooled", strings.Repeat("x", int(memoryBody+100)), "/api/v3/chat/completions", "/api/v3/chat/completions", "gzip", true, true, 201},
		{"zstd-spooled", strings.Repeat("y", int(memoryBody+100)), "/v1/responses", "/api/v3/responses", "zstd", true, true, 201},
		{"zstd-decoded-limit", strings.Repeat("y", int(memoryBody+2000)), "/v1/responses", "", "zstd", true, true, 413},
		{"zstd-bad-crc", "original", "/v1/responses", "", "zstd-crc", true, true, 400},
		{"zstd-truncated", "original", "/v1/responses", "", "zstd-truncated", true, true, 400},
		{"zstd-empty-wire", "", "/v1/responses", "", "zstd-empty", true, true, 400},
		{"stacked", "stacked", "/v1/responses", "", "gzip, zstd", true, true, 415},
		{"zstd-compressed-limit", strings.Repeat("x", int(memoryBody+3000)), "/v1/responses", "", "zstd-wire-limit", true, true, 413},
		{"ordinary", "small", "/api/compatible/v1/messages", "/api/compatible/v1/messages", "", true, true, 201},
		{"broken", "cut", "/v1/responses", "", "truncated", true, true, 400},
		{"cap", strings.Repeat("x", int(memoryBody+2000)), "/v1/responses", "", "gzip", true, true, 413},
		{"unsupported", "raw", "/v1/responses", "", "br", true, true, 415},
		{"secret", "raw", "/v1/responses", "", "", true, false, 401},
		{"source", "raw", "/v1/responses", "", "", false, true, 403},
		{"unknown", "raw", "/bad", "", "", true, true, 404},
	} {
		t.Run(tc.name, func(t *testing.T) {
			called := make(chan bool, 2)
			u := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				called <- true
				got, err := io.ReadAll(r.Body)
				if err != nil || string(got) != tc.src || r.ContentLength != int64(len(got)) || r.Header.Get("Content-Encoding") != "" {
					t.Error("changed upstream entity")
				}
				if r.URL.Path != tc.want || r.Header.Get("Authorization") != "Bearer upstream-only" || r.Header.Get(hopHeader) != "" || r.Header.Get("Cookie") != "" || r.Header.Get("X-Forwarded-For") != "" {
					t.Error("incorrect path/headers")
				}
				if r.URL.Path == "/api/compatible/v1/messages" && r.Header.Get("X-Api-Key") != "upstream-only" {
					t.Error("messages auth")
				}
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(201)
				fmt.Fprint(w, "data: OK\n\n")
				if err := http.NewResponseController(w).Flush(); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer u.Close()
			upstream, _ := url.Parse(u.URL)
			peers := peerTokens{netip.MustParseAddr("192.0.2.2"): sha256.Sum256([]byte("client-only"))}
			h := forwardArk(upstream, http.DefaultTransport, peers.authorize, memoryBody+1000)
			data := []byte(tc.src)
			coding := tc.enc
			if coding == "gzip" || coding == "truncated" {
				data = zipped(tc.src)
				if coding == "truncated" {
					data = data[:len(data)-3]
					coding = "gzip"
				}
			}
			if strings.HasPrefix(coding, "zstd") {
				writer, err := zstd.NewWriter(nil, zstd.WithEncoderConcurrency(1))
				if err != nil {
					t.Fatal(err)
				}
				frame := writer.EncodeAll(data, nil)
				_ = writer.Close()
				switch coding {
				case "zstd-crc":
					frame[len(frame)-1] ^= 0xff
				case "zstd-truncated":
					frame = frame[:len(frame)-2]
				case "zstd-empty":
					frame = nil
				case "zstd-wire-limit":
					// A legal skippable frame exercises the compressed wire cap
					// without first exceeding the decoded cap.
					skip := binary.LittleEndian.AppendUint32(nil, 0x184D2A50)
					skip = binary.LittleEndian.AppendUint32(skip, uint32(len(data)))
					skip = append(skip, data...)
					frame = append(skip, frame...)
				}
				data, coding = frame, "zstd"
			}
			r := httptest.NewRequest("POST", tc.path, bytes.NewReader(data))
			if tc.enc == "zstd-wire-limit" {
				r.ContentLength = -1
			}
			r.RemoteAddr = "192.0.2.2:501"
			if !tc.allow {
				r.RemoteAddr = "192.0.2.9:501"
			}
			if tc.valid {
				r.Header.Set(hopHeader, "client-only")
				r.Header.Set("Authorization", "Bearer upstream-only")
			}
			r.Header.Set("Content-Encoding", coding)
			r.Header.Set("X-Forwarded-For", "192.0.2.2")
			r.Header.Set("Cookie", "do-not-forward")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != tc.code {
				t.Fatalf("status %d", w.Code)
			}
			if (len(called) > 0) != (tc.code == 201) {
				t.Fatal("unexpected upstream call count", len(called))
			}
			if tc.code == 201 && (!strings.Contains(w.Body.String(), "[DONE]") || !w.Flushed) {
				t.Fatal("incomplete stream")
			}
		})
	}
}
