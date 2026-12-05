// A single-upstream HTTPS relay. The caller owns its Ark credential.
package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/bodycompression"
	"github.com/klauspost/compress/zstd"
)

const maxBody int64 = 128 << 20
const memoryBody int64 = 256 << 10
const destination = "https://ark.cn-beijing.volces.com"

var errBodyTooLarge = errors.New("body exceeds limit")

// Validate compressed input through the end of the frame before sending any bytes upstream. Large requests
// spill to an unlinked file; both cases provide an accurate decompressed length.
type seekableMemory struct{ *bytes.Reader }

func (seekableMemory) Close() error { return nil }

func body(src io.Reader, limit int64) (io.ReadCloser, int64, error) {
	first, err := io.ReadAll(io.LimitReader(src, min(limit, memoryBody)+1))
	if err != nil {
		return nil, 0, err
	}
	n := int64(len(first))
	if n > limit {
		return nil, 0, errBodyTooLarge
	}
	if n <= memoryBody {
		return seekableMemory{bytes.NewReader(first)}, n, nil
	}
	f, err := os.CreateTemp("", "ark-body-")
	if err != nil {
		return nil, 0, err
	}
	if err = os.Remove(f.Name()); err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if _, err = f.Write(first); err == nil {
		var nn int64
		nn, err = io.Copy(f, io.LimitReader(src, limit-n+1))
		n += nn
	}
	if err == nil && n > limit {
		err = errBodyTooLarge
	}
	if err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	return f, n, nil
}

func route(p string) (string, bool) {
	switch p {
	case "/api/v3/chat/completions", "/v1/chat/completions":
		return "/api/v3/chat/completions", false
	case "/api/v3/responses", "/v1/responses":
		return "/api/v3/responses", false
	case "/api/compatible/v1/messages", "/v1/messages":
		return "/api/compatible/v1/messages", false
	case "/api/v3/models", "/v1/models":
		return "/api/v3/models", true
	}
	return "", false
}

type upstreamKeyContext struct{}

func forwardArk(up *url.URL, transport http.RoundTripper, authorize func(*http.Request, netip.Addr, string, string) (string, int), limit int64) http.Handler {
	proxy := &httputil.ReverseProxy{
		Transport: transport, FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			p, _ := route(pr.In.URL.Path)
			pr.SetURL(up)
			pr.Out.URL.Path = p
			pr.Out.URL.RawPath = ""
			pr.Out.Host = up.Host
			headers := make(http.Header)
			for _, k := range []string{"Content-Type", "Accept", "Accept-Encoding", "User-Agent", "Anthropic-Version", "Anthropic-Beta", "OpenAI-Beta", "Session_Id", "Conversation_Id", "X-Client-Request-Id", "X-Request-Id", "X-Codex-Parent-Thread-Id"} {
				if vv, ok := pr.Out.Header[http.CanonicalHeaderKey(k)]; ok {
					headers[k] = vv
				}
			}
			key, _ := pr.In.Context().Value(upstreamKeyContext{}).(string)
			headers.Set("Authorization", "Bearer "+key)
			if p == "/api/compatible/v1/messages" {
				headers.Set("X-Api-Key", key)
			}
			pr.Out.Header = headers
			pr.Out.Trailer = nil
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			http.Error(w, "upstream connection failed", http.StatusBadGateway)
		},
		ErrorLog: log.New(io.Discard, "", 0),
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, _ := net.SplitHostPort(r.RemoteAddr)
		addr, err := netip.ParseAddr(host)
		if err != nil {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		auth := ""
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			auth = strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		}
		key, status := authorize(r, addr.Unmap(), auth, r.Header.Get("X-Api-Key"))
		if status != 0 {
			http.Error(w, http.StatusText(status), status)
			return
		}
		p, get := route(r.URL.Path)
		if p == "" || r.URL.RawPath != "" || r.URL.IsAbs() {
			http.NotFound(w, r)
			return
		}
		if (get && r.Method != "GET") || (!get && r.Method != "POST") {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !get {
			if r.ContentLength > limit {
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
			// Some decoders turn a shortened skippable frame into an encoding
			// error. Count a sentinel byte independently of the decoder.
			wire := &io.LimitedReader{R: http.MaxBytesReader(w, r.Body, limit+1), N: limit + 1}
			src, e := bodycompression.Reader(wire, strings.Join(r.Header.Values("Content-Encoding"), ","))
			if e != nil {
				var over *http.MaxBytesError
				switch {
				case errors.Is(e, bodycompression.ErrUnsupported):
					http.Error(w, "unsupported content encoding", http.StatusUnsupportedMediaType)
				case wire.N == 0, errors.As(e, &over):
					http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				default:
					http.Error(w, "invalid compressed body", http.StatusBadRequest)
				}
				return
			}
			defer func() { _ = src.Close() }()
			decoded, n, e := body(src, limit)
			if e != nil {
				var rawLimit *http.MaxBytesError
				var fileErr *os.PathError
				switch {
				case wire.N == 0, errors.Is(e, errBodyTooLarge), errors.Is(e, zstd.ErrWindowSizeExceeded), errors.Is(e, zstd.ErrDecoderSizeExceeded), errors.As(e, &rawLimit):
					http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				case errors.As(e, &fileErr):
					http.Error(w, "temporary storage unavailable", http.StatusServiceUnavailable)
				default:
					http.Error(w, "invalid request body", http.StatusBadRequest)
				}
				return
			}
			defer func() { _ = decoded.Close() }()
			if wire.N == 0 {
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
			inbound := r.Clone(r.Context())
			inbound.Body = decoded
			inbound.ContentLength = n
			inbound.TransferEncoding = nil
			inbound.GetBody = nil
			inbound.Header.Del("Content-Encoding")
			inbound.Header.Del("Content-Length")
			inbound.Header.Del("Expect")
			if n == 0 {
				inbound.Body = http.NoBody
			}
			r = inbound
		} else if r.ContentLength != 0 || len(r.TransferEncoding) > 0 {
			http.Error(w, "unexpected body", http.StatusBadRequest)
			return
		}
		query := r.URL.Query()
		for k := range query {
			switch strings.ToLower(k) {
			case "key", "api_key", "api-key", "access_token", "authorization":
				http.Error(w, "unexpected credential in query", http.StatusBadRequest)
				return
			}
		}
		proxy.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), upstreamKeyContext{}, key)))
	})
}

func main() {
	if err := runRelay(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}
