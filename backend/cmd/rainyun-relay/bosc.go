package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Wei-Shaw/sub2api/internal/pkg/bodycompression"
)

const hopHeader = "X-Ark-Relay-Token"

type peerTokens map[netip.Addr][sha256.Size]byte

// Every identity is selected by its TCP source, never by a forwarded header.
// Only hop tokens live on A. Ark credentials come from the current request.
func loadPeers(dir string) (peerTokens, error) {
	peerRoot, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer func() { _ = peerRoot.Close() }()
	entries, err := fs.ReadDir(peerRoot.FS(), ".")
	if err != nil || len(entries) == 0 {
		return nil, errors.New("missing relay peers")
	}
	out := peerTokens{}
	seen := map[[sha256.Size]byte]bool{}
	for _, entry := range entries {
		addr, err := netip.ParseAddr(entry.Name())
		if err != nil || !addr.Is4() || addr.String() != entry.Name() || !entry.Type().IsRegular() {
			return nil, errors.New("invalid relay peer file")
		}
		data, err := fs.ReadFile(peerRoot.FS(), entry.Name())
		token := strings.TrimSpace(string(data))
		if err != nil || len(token) < 32 || len(token) > 256 || !validToken(token) {
			return nil, errors.New("invalid relay peer token")
		}
		val := sha256.Sum256([]byte(token))
		if seen[val] {
			return nil, errors.New("each peer needs a different hop token")
		}
		seen[val] = true
		out[addr] = val
	}
	return out, nil
}

func validToken(s string) bool {
	if len(s) == 0 || len(s) > 1024 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] <= ' ' || s[i] >= 127 || s[i] == ',' {
			return false
		}
	}
	return true
}

func (peers peerTokens) authorize(r *http.Request, src netip.Addr, bearer, other string) (string, int) {
	want, ok := peers[src]
	if !ok {
		return "", 403
	}
	proof := sha256.Sum256([]byte(r.Header.Get(hopHeader)))
	if len(r.Header.Values(hopHeader)) != 1 || subtle.ConstantTimeCompare(proof[:], want[:]) != 1 {
		return "", 401
	}
	auth, xkeys := r.Header.Values("Authorization"), r.Header.Values("X-Api-Key")
	if len(auth) > 1 || len(xkeys) > 1 || (len(auth) > 0 && bearer == "") || (len(xkeys) > 0 && other == "") || (bearer != "" && other != "" && bearer != other) {
		return "", 401
	}
	if bearer == "" {
		bearer = other
	}
	if !validToken(bearer) {
		return "", 401
	}
	// A stale account must never send any site's hop token to the provider.
	keyProof := sha256.Sum256([]byte(bearer))
	for _, v := range peers {
		if subtle.ConstantTimeCompare(keyProof[:], v[:]) == 1 {
			return "", 401
		}
	}
	return bearer, 0
}

func httpTransport(h2 bool, cfg *tls.Config) *http.Transport {
	return &http.Transport{Proxy: nil, DialContext: (&net.Dialer{Timeout: 12 * time.Second, KeepAlive: 30 * time.Second}).DialContext, ForceAttemptHTTP2: h2, MaxIdleConns: 96, MaxIdleConnsPerHost: 64, IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 12 * time.Second, ResponseHeaderTimeout: 10 * time.Minute, DisableCompression: true, TLSClientConfig: cfg}
}

func compressOnBosc(dest *url.URL, tr http.RoundTripper, token string) http.Handler {
	proxy := &httputil.ReverseProxy{Transport: tr, FlushInterval: -1, ErrorLog: log.New(io.Discard, "", 0), ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
		http.Error(w, "relay unavailable", http.StatusBadGateway)
	}, Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(dest)
		pr.Out.Host = dest.Host
		pr.Out.Header.Set(hopHeader, token)
		pr.Out.Header.Del("Proxy-Authorization")
		pr.Out.Header.Del("Cookie")
		pr.Out.Header.Del("Forwarded")
	}}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		addr, _, _ := net.SplitHostPort(r.RemoteAddr)
		if addr != "127.0.0.1" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		path, get := route(r.URL.Path)
		if path == "" || r.URL.RawPath != "" || r.URL.IsAbs() {
			http.NotFound(w, r)
			return
		}
		if (get && r.Method != "GET") || (!get && r.Method != "POST") {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if !get {
			if r.ContentLength > maxBody {
				http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
				return
			}
			switch strings.ToLower(strings.TrimSpace(strings.Join(r.Header.Values("Content-Encoding"), ","))) {
			case "gzip", "zstd":
				r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			case "", "identity":
				raw, n, err := body(http.MaxBytesReader(w, r.Body, maxBody), maxBody)
				if err != nil {
					var too *http.MaxBytesError
					if errors.Is(err, errBodyTooLarge) || errors.As(err, &too) {
						http.Error(w, "body too large", http.StatusRequestEntityTooLarge)
					} else {
						http.Error(w, "cannot read request body", http.StatusBadRequest)
					}
					return
				}
				defer func() { _ = raw.Close() }()
				r = r.Clone(r.Context())
				r.GetBody = nil
				r.TransferEncoding = nil
				r.Header.Del("Content-Length")
				r.Header.Del("Content-Encoding")
				r.Header.Del("Expect")
				r.ContentLength = n
				if n >= bodycompression.MinSize {
					var dst io.Writer
					var small bytes.Buffer
					var file *os.File
					if n <= memoryBody {
						dst = &small
					} else {
						file, err = os.CreateTemp("", "bosc-ark-wire-")
						if err != nil {
							http.Error(w, "temporary storage unavailable", http.StatusServiceUnavailable)
							return
						}
						defer func() { _ = file.Close() }()
						if err = os.Remove(file.Name()); err != nil {
							http.Error(w, "temporary storage unavailable", http.StatusServiceUnavailable)
							return
						}
						dst = file
					}
					encoding, err := bodycompression.Write(r.Context(), dst, raw, n, true)
					if err != nil {
						http.Error(w, "compression failed", http.StatusServiceUnavailable)
						return
					}
					var size int64
					if file != nil {
						size, err = file.Seek(0, io.SeekCurrent)
						if err == nil {
							_, err = file.Seek(0, io.SeekStart)
						}
						if err != nil {
							http.Error(w, "temporary storage unavailable", http.StatusServiceUnavailable)
							return
						}
					} else {
						size = int64(small.Len())
					}
					if encoding != "" {
						if file != nil {
							r.Body = io.NopCloser(file)
						} else {
							r.Body = io.NopCloser(bytes.NewReader(small.Bytes()))
						}
						r.ContentLength = size
						r.Header.Set("Content-Encoding", encoding)
					} else {
						if s, ok := raw.(io.Seeker); ok {
							_, err = s.Seek(0, io.SeekStart)
						} else {
							err = errors.New("body is not rewindable")
						}
						if err != nil {
							http.Error(w, "cannot rewind request", http.StatusServiceUnavailable)
							return
						}
						r.Body = raw
					}
				} else {
					r.Body = raw
				}
			default:
				http.Error(w, "unsupported content encoding", http.StatusUnsupportedMediaType)
				return
			}
		}
		proxy.ServeHTTP(w, r)
	})
}

// The local compression client and the public HTTPS relay have separate roles.
func runRelay(args []string) error {
	if len(args) != 2 || (args[0] != "relay-client" && args[0] != "relay-server" && args[0] != "bosc-client" && args[0] != "bosc-server") {
		return errors.New("usage: ark-relay relay-client|relay-server /absolute/config-directory")
	}
	dir := args[1]
	if !filepath.IsAbs(dir) {
		return errors.New("absolute config directory required")
	}
	configRoot, err := os.OpenRoot(dir)
	if err != nil {
		return errors.New("cannot open configuration directory")
	}
	defer func() { _ = configRoot.Close() }()
	read := func(name string) string {
		b, _ := fs.ReadFile(configRoot.FS(), name)
		return strings.TrimSpace(string(b))
	}
	listen := read("listen")
	hp, err := netip.ParseAddrPort(listen)
	if err != nil || !hp.Addr().Is4() || hp.Port() == 0 {
		return errors.New("invalid relay listen address")
	}
	var h http.Handler
	var tlsConfig *tls.Config
	if args[0] == "relay-client" || args[0] == "bosc-client" {
		token := read("relay-token")
		if len(token) < 32 || !validToken(token) {
			return errors.New("invalid relay credential")
		}
		if hp.Addr().String() != "127.0.0.1" {
			return errors.New("client must bind to loopback")
		}
		ep, err := netip.ParseAddrPort(read("relay-address"))
		if err != nil || !ep.Addr().Is4() || ep.Port() == 0 {
			return errors.New("invalid relay address")
		}
		ca, err := fs.ReadFile(configRoot.FS(), "ca.crt")
		if err != nil {
			return errors.New("missing relay CA")
		}
		roots := x509.NewCertPool()
		if !roots.AppendCertsFromPEM(ca) {
			return errors.New("invalid relay CA")
		}
		h = compressOnBosc(&url.URL{Scheme: "https", Host: ep.String()}, httpTransport(false, &tls.Config{ServerName: ep.Addr().String(), RootCAs: roots, MinVersion: tls.VersionTLS12}), token)
	} else {
		peers, err := loadPeers(filepath.Join(dir, "peers"))
		if err != nil {
			return err
		}
		up, _ := url.Parse(destination)
		h = forwardArk(up, httpTransport(true, nil), peers.authorize, maxBody)
		certFile, keyFile := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
		loadCert := func() (*tls.Certificate, error) { c, e := tls.LoadX509KeyPair(certFile, keyFile); return &c, e }
		cert, e := loadCert()
		if e != nil {
			return errors.New("invalid relay certificate")
		}
		// The renewal service atomically installs the renewed pair. Always retain
		// a last-known-good certificate during the small interval between renames.

		var current atomic.Pointer[tls.Certificate]
		current.Store(cert)
		signals := make(chan os.Signal, 1)
		signal.Notify(signals, syscall.SIGHUP)
		defer signal.Stop(signals)
		stop := make(chan struct{})
		defer close(stop)
		go func() {
			for {
				select {
				case <-signals:
					if n, e := loadCert(); e == nil {
						current.Store(n)
					} else {
						log.Print("certificate reload failed")
					}
				case <-stop:
					return
				}
			}
		}()
		tlsConfig = &tls.Config{MinVersion: tls.VersionTLS12, GetCertificate: func(*tls.ClientHelloInfo) (*tls.Certificate, error) { return current.Load(), nil }}
	}
	ln, err := net.Listen("tcp4", hp.String())
	if err != nil {
		return err
	}
	if tlsConfig != nil {
		ln = tls.NewListener(ln, tlsConfig)
	}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 10 * time.Minute, IdleTimeout: 90 * time.Second, MaxHeaderBytes: 65536, ErrorLog: log.New(io.Discard, "", 0)}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, os.Interrupt)
	defer stop()
	closed := make(chan struct{})
	drained := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			d, cancel := context.WithTimeout(context.Background(), 60*time.Second)
			defer cancel()
			_ = srv.Shutdown(d)
		case <-closed:
		}
		close(drained)
	}()
	err = srv.Serve(ln)
	close(closed)
	<-drained
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
