package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/Wei-Shaw/sub2api/internal/pkg/bodycompression"
	infraerrors "github.com/Wei-Shaw/sub2api/internal/pkg/errors"
	"github.com/Wei-Shaw/sub2api/internal/pkg/tlsfingerprint"
)

const AccountExtraRequestGzipEnabled = "request_gzip_enabled"

const upstreamRequestGzipMinBytes = bodycompression.MinSize

// RequestGzipEnabled is opt-in for API-key HTTP relays. OAuth and signed
// provider requests must not have their wire representation changed here.
func (a *Account) RequestGzipEnabled() bool {
	if a == nil || a.Type != AccountTypeAPIKey {
		return false
	}
	enabled, _ := a.Extra[AccountExtraRequestGzipEnabled].(bool)
	return enabled
}

func ValidateRequestGzipExtra(extra map[string]any) error {
	if value, exists := extra[AccountExtraRequestGzipEnabled]; exists && value != nil {
		if _, ok := value.(bool); !ok {
			return infraerrors.BadRequest("INVALID_REQUEST_GZIP_ENABLED", "request_gzip_enabled must be a boolean")
		}
	}
	return nil
}

// Wrap the selected account, not the shared client pool: switching accounts or
// updating settings must not leak the opt-in to another request/account.
func accountRequestGzipHTTP(upstream HTTPUpstream, account *Account) HTTPUpstream {
	if !account.RequestGzipEnabled() {
		return upstream
	}
	return &requestGzipUpstream{HTTPUpstream: upstream}
}

// Admin account probes should exercise the same opt-in as gateway traffic.
func (s *AccountTestService) accountHTTPUpstream(account *Account) HTTPUpstream {
	maxEventSize := defaultMaxLineSize
	if s.cfg != nil && s.cfg.RequestGateway().MaxLineSize > 0 {
		maxEventSize = s.cfg.RequestGateway().MaxLineSize
	}
	return timedAccountTestUpstream(accountVolcengineHTTP(accountRequestGzipHTTP(s.httpUpstream, account), account, maxEventSize))
}

type requestGzipUpstream struct{ HTTPUpstream }

func (u *requestGzipUpstream) Do(req *http.Request, proxy string, accountID int64, concurrency int) (*http.Response, error) {
	return u.send(req, func(prepared *http.Request) (*http.Response, error) {
		return u.HTTPUpstream.Do(prepared, proxy, accountID, concurrency)
	})
}

func (u *requestGzipUpstream) DoWithTLS(req *http.Request, proxy string, accountID int64, concurrency int, profile *tlsfingerprint.Profile) (*http.Response, error) {
	return u.send(req, func(prepared *http.Request) (*http.Response, error) {
		return u.HTTPUpstream.DoWithTLS(prepared, proxy, accountID, concurrency, profile)
	})
}

func (u *requestGzipUpstream) send(req *http.Request, send func(*http.Request) (*http.Response, error)) (*http.Response, error) {
	prepared, err := gzipUpstreamRequest(req)
	// The transport owns the compressed body. Close the displaced original on
	// every exit, including preparation failures, just as Client.Do would.
	if (err != nil || prepared != req) && req != nil && req.Body != nil {
		defer func() { _ = req.Body.Close() }()
	}
	if err != nil {
		return nil, err
	}
	return send(prepared)
}

func gzipUpstreamRequest(req *http.Request) (*http.Request, error) {
	if req == nil || req.Body == nil || req.GetBody == nil || req.ContentLength < upstreamRequestGzipMinBytes {
		return req, nil
	}
	if req.Method != http.MethodPost && req.Method != http.MethodPut && req.Method != http.MethodPatch {
		return req, nil
	}
	if getHeaderRaw(req.Header, "upgrade") != "" || len(req.Trailer) != 0 {
		return req, nil
	}
	// Native Messages preserves wire casing, including lowercase content-type.
	// Never double-compress an existing encoding or leave two encoding headers.
	for key, values := range req.Header {
		if strings.EqualFold(key, "Content-Encoding") {
			encoding := strings.TrimSpace(strings.Join(values, ","))
			if encoding != "" && !strings.EqualFold(encoding, "identity") {
				return req, nil
			}
		}
	}
	mediaType, _, err := mime.ParseMediaType(getHeaderRaw(req.Header, "content-type"))
	if err != nil || (mediaType != "application/json" && (!strings.HasPrefix(mediaType, "application/") || !strings.HasSuffix(mediaType, "+json"))) {
		return req, nil
	}
	if err := context.Cause(req.Context()); err != nil {
		return nil, err
	}
	// Read a separate, rewindable view. Never consume the canonical request used
	// by protocol fallbacks, retries, request hashing or billing.
	body, err := req.GetBody()
	if err != nil {
		return nil, fmt.Errorf("prepare compressed upstream request: %w", err)
	}
	if body == nil {
		return nil, errors.New("prepare compressed upstream request: GetBody returned no body")
	}
	defer func() { _ = body.Close() }()
	data, encoding, err := bodycompression.Compress(req.Context(), body, req.ContentLength, true)
	if err != nil {
		return nil, fmt.Errorf("compress upstream request: %w", err)
	}
	if encoding == "" {
		return req, nil
	}
	// Retain the logical body for late transport rewrites, such as timezone
	// binding after regional egress selection. Those rewrites reselect the encoding.
	ctx := context.WithValue(req.Context(), upstreamRequestGzipBodyKey{}, req.GetBody)
	prepared := req.Clone(ctx)
	prepared.Body = io.NopCloser(bytes.NewReader(data))
	prepared.GetBody = func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil }
	prepared.ContentLength = int64(len(data))
	prepared.TransferEncoding = nil
	deleteOpenAIHeaderEqualFold(prepared.Header, "Content-Encoding")
	deleteOpenAIHeaderEqualFold(prepared.Header, "Content-Length")
	prepared.Header.Set("Content-Encoding", encoding)
	return prepared, nil
}

type upstreamRequestGzipBodyKey struct{}

func upstreamRequestBodyForRewrite(req *http.Request) (io.ReadCloser, bool, error) {
	getBody, compressed := req.Context().Value(upstreamRequestGzipBodyKey{}).(func() (io.ReadCloser, error))
	encoding := req.Header.Get("Content-Encoding")
	compressed = compressed && (strings.EqualFold(encoding, "gzip") || strings.EqualFold(encoding, "zstd"))
	if !compressed {
		getBody = req.GetBody
	}
	body, err := getBody()
	return body, compressed, err
}

func recompressRewrittenUpstreamRequest(req *http.Request) (*http.Request, error) {
	// The rewritten Body/GetBody now contain JSON. Clear the old encoding even
	// if the new body is too small or no longer benefits from compression.
	req = req.WithContext(context.WithValue(req.Context(), upstreamRequestGzipBodyKey{}, nil))
	req.Header.Del("Content-Encoding")
	req.Header.Del("Content-Length")
	prepared, err := gzipUpstreamRequest(req)
	if err != nil || prepared != req {
		_ = req.Body.Close()
	}
	return prepared, err
}
