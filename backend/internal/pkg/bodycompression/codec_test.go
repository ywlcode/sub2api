package bodycompression

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/rand"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/require"
)

func TestWireBoundaries(t *testing.T) {
	for _, tc := range []struct {
		size   int
		modern bool
		want   string
	}{
		{1023, true, ""}, {1024, true, "gzip"}, {524288, true, "gzip"}, {524289, true, "zstd"}, {524289, false, "gzip"},
	} {
		raw := bytes.Repeat([]byte("x"), tc.size)
		b, enc, err := Pack(t.Context(), raw, tc.modern)
		require.NoError(t, err)
		require.Equal(t, tc.want, enc)
		var got []byte
		switch enc {
		case "":
			got = b
		case "gzip":
			d, err := gzip.NewReader(bytes.NewReader(b))
			require.NoError(t, err)
			got, err = io.ReadAll(d)
			require.NoError(t, err)
			require.NoError(t, d.Close())
		case "zstd":
			d, err := zstd.NewReader(nil)
			require.NoError(t, err)
			got, err = d.DecodeAll(b, nil)
			d.Close()
			require.NoError(t, err)
		}
		require.Equal(t, raw, got)
	}
	for _, n := range []int{4096, 600 << 10, 3 << 20} {
		raw := make([]byte, n)
		_, err := rand.Read(raw)
		require.NoError(t, err)
		b, enc, err := Pack(t.Context(), raw, true)
		require.NoError(t, err)
		require.Empty(t, enc)
		require.Same(t, &raw[0], &b[0])
	}
}

type gatedReader struct {
	enter, release chan struct{}
	src            io.Reader
	once           sync.Once
}

func (r *gatedReader) Read(buf []byte) (int, error) {
	r.once.Do(func() { r.enter <- struct{}{}; <-r.release })
	return r.src.Read(buf)
}

func TestWaitingForEncoderHonorsCancellationAndLeavesPoolUsable(t *testing.T) {
	raw := bytes.Repeat([]byte("context"), 90000)
	enter, release := make(chan struct{}, cap(slots)), make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	errs := make(chan error, cap(slots))
	for range cap(slots) {
		go func() {
			b, enc, err := Compress(t.Context(), &gatedReader{enter: enter, release: release, src: bytes.NewReader(raw)}, int64(len(raw)), true)
			if err == nil && (enc != "zstd" || len(b) == 0) {
				err = errors.New("missing compressed result")
			}
			errs <- err
		}()
	}
	for range cap(slots) {
		<-enter
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { _, _, err := Pack(ctx, raw, true); done <- err }()
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	unblock()
	for range cap(slots) {
		require.NoError(t, <-errs)
	}
}
