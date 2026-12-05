// Package bodycompression chooses the wire representation of an HTTP JSON body.
package bodycompression

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/klauspost/compress/zstd"
)

const (
	MinSize = 1 << 10
	GzipMax = 512 << 10
)

// Keep a bounded number of single-threaded encoders across all request paths.
// A nil slot is initialized lazily; cancelled waiters never start compression.
var slots = func() chan *zstd.Encoder {
	c := make(chan *zstd.Encoder, 8)
	for range cap(c) {
		c <- nil
	}
	return c
}()

func Encoding(size int64, peerZstd bool) string {
	switch {
	case size < MinSize:
		return ""
	case size > GzipMax && peerZstd:
		return "zstd"
	default:
		return "gzip"
	}
}

var ErrUnsupported = errors.New("unsupported content encoding")

var errNoSavings = errors.New("compressed body is no smaller")

type boundedWriter struct {
	dst  io.Writer
	left int64
}

func (w *boundedWriter) Write(p []byte) (int, error) {
	if int64(len(p)) > w.left {
		return 0, errNoSavings
	}
	n, err := w.dst.Write(p)
	w.left -= int64(n)
	return n, err
}

type contextReader struct {
	ctx context.Context
	src io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := context.Cause(r.ctx); err != nil {
		return 0, err
	}
	return r.src.Read(p)
}

// Compress reads a rewindable view, never the caller's original request body.
// Empty encoding means keep the original bytes. No partial result is returned.
func Compress(ctx context.Context, src io.Reader, size int64, peerZstd bool) ([]byte, string, error) {
	var dst bytes.Buffer
	enc, err := Write(ctx, &dst, src, size, peerZstd)
	if enc == "" || err != nil {
		return nil, "", err
	}
	return dst.Bytes(), enc, nil
}

// Write streams a candidate to scratch storage. An empty encoding means that
// the caller must discard the scratch output and use the original input.
func Write(ctx context.Context, output io.Writer, src io.Reader, size int64, peerZstd bool) (string, error) {
	enc := Encoding(size, peerZstd)
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	if enc == "" {
		return "", nil
	}
	dst := &boundedWriter{dst: output, left: size - 1}
	var w io.WriteCloser
	if enc == "gzip" {
		w, _ = gzip.NewWriterLevel(dst, gzip.BestSpeed)
	} else {
		var e *zstd.Encoder
		select {
		case <-ctx.Done():
			return "", context.Cause(ctx)
		case e = <-slots:
		}
		defer func() {
			if e != nil {
				e.Reset(io.Discard)
			}
			slots <- e
		}()
		if e == nil {
			var err error
			e, err = zstd.NewWriter(nil, zstd.WithEncoderLevel(zstd.SpeedBetterCompression), zstd.WithEncoderConcurrency(1), zstd.WithWindowSize(1<<20))
			if err != nil {
				return "", err
			}
		}
		e.ResetContentSize(dst, size)
		w = e
	}
	n, copyErr := io.Copy(w, contextReader{ctx, src})
	closeErr := w.Close()
	if err := context.Cause(ctx); err != nil {
		return "", err
	}
	for _, err := range []error{copyErr, closeErr} {
		if err != nil && !errors.Is(err, errNoSavings) {
			return "", err
		}
	}
	if copyErr != nil || closeErr != nil {
		return "", nil
	}
	if n != size {
		return "", fmt.Errorf("body length changed during compression: got %d, expected %d", n, size)
	}
	return enc, nil
}

func Pack(ctx context.Context, raw []byte, peerZstd bool) ([]byte, string, error) {
	b, enc, err := Compress(ctx, bytes.NewReader(raw), int64(len(raw)), peerZstd)
	if enc == "" && err == nil {
		return raw, "", nil
	}
	return b, enc, err
}

// Reader decodes a single content coding. Its caller must bound both the
// source and the decompressed bytes, and read through EOF to verify checksums.
func Reader(src io.Reader, encoding string) (io.ReadCloser, error) {
	switch strings.ToLower(strings.TrimSpace(encoding)) {
	case "", "identity":
		return io.NopCloser(src), nil
	case "gzip":
		return gzip.NewReader(src)
	case "zstd":
		buffered := bufio.NewReader(src)
		// An empty HTTP body is not a zstd frame.
		if _, err := buffered.Peek(1); err != nil {
			return nil, err
		}
		d, err := zstd.NewReader(buffered, zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxWindow(8<<20), zstd.WithDecoderMaxMemory(8<<20))
		if err != nil {
			return nil, err
		}
		return d.IOReadCloser(), nil
	default:
		return nil, ErrUnsupported
	}
}
