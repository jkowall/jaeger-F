// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"bytes"
	"compress/gzip"
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"testing/fstest"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/gzipfs"
	"github.com/jaegertracing/jaeger/internal/httpfs"
)

// decompressedAssetSize is large enough that one copy per in-flight response
// shows up in the heap, and small enough that a single shared copy does not.
const decompressedAssetSize = 4 << 20

// concurrentStaticReads is how many responses are held open together.
// Serving the asset may share one decompressed copy, stream it, or refuse
// excess concurrent static work. It must not keep a full private copy for
// every response that is still being written.
const concurrentStaticReads = 8

func TestStaticResponsesDoNotRetainPerRequestDecompressedCopies(t *testing.T) {
	member := gzipMember(t, bytes.Repeat([]byte("A"), decompressedAssetSize))
	index := gzipMember(t, []byte("<html></html>"))

	assets := httpfs.PrefixedFS("actual", http.FS(gzipfs.New(fstest.MapFS{
		"actual/index.html.gz":    {Data: index, Mode: 0o444},
		"actual/static/app.js.gz": {Data: member, Mode: 0o444},
	})))
	handler := &staticAssetsHandler{
		assetsFS:     assets,
		logger:       zap.NewNop(),
		backendCaps:  func(*http.Request) BackendCapabilities { return BackendCapabilities{} },
		indexHTMLRaw: []byte("<html></html>"),
	}
	mux := http.NewServeMux()
	handler.registerRoutes(mux)

	var inFlight atomic.Int32
	baseURL := startStallingServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inFlight.Add(1)
		defer inFlight.Add(-1)
		mux.ServeHTTP(w, r)
	}))
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	assetURL := baseURL + "/static/app.js"

	before := heapAlloc()
	responses := holdStaticResponses(t, client, assetURL, concurrentStaticReads)
	// When every request is actually being served, the write must still be in
	// progress. A full copy is retained for the life of that write. A server
	// that refuses the extra requests does not have to keep the handler running.
	if countStatus(responses, http.StatusOK) == len(responses) {
		require.Eventually(t, func() bool {
			return inFlight.Load() > 0
		}, 5*time.Second, 10*time.Millisecond, "server finished the static responses before the client read them")
	}

	after := heapAlloc()
	var growth uint64
	if after > before {
		growth = after - before
	}
	for _, resp := range responses {
		if resp != nil {
			require.NoError(t, resp.Body.Close())
		}
	}

	// One shared copy, with allocator slack and the bytes already buffered
	// toward the client, stays under this. A private copy per response does not.
	const maxRetained = decompressedAssetSize * 3
	if growth > maxRetained {
		t.Fatalf("in-flight GET /static/app.js retained %d heap bytes across %d responses of a %d byte asset; each open kept its own decompressed copy until the response finished",
			growth, concurrentStaticReads, decompressedAssetSize)
	}
	assertStaticAsset(t, client, assetURL)
}

func assertStaticAsset(t *testing.T, client *http.Client, url string) {
	t.Helper()
	resp, err := client.Get(url)
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Len(t, body, decompressedAssetSize)
	require.Equal(t, byte('A'), body[0])
	require.Equal(t, byte('A'), body[len(body)-1])
}

func startStallingServer(t *testing.T, handler http.Handler) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{
		Handler: handler,
		// The query server's default WriteTimeout is zero, so a slow client
		// holds the handler until the response write finishes.
		ReadHeaderTimeout: time.Minute,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = srv.Serve(limitedWriteListener{Listener: ln})
	}()
	t.Cleanup(func() {
		_ = srv.Close()
		<-done
	})
	return "http://" + ln.Addr().String()
}

// limitedWriteListener keeps the kernel from accepting the whole asset, so the
// handler stays inside the response write while the client holds the connection.
type limitedWriteListener struct {
	net.Listener
}

func (l limitedWriteListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetWriteBuffer(4096)
	}
	return c, nil
}

func holdStaticResponses(t *testing.T, client *http.Client, url string, n int) []*http.Response {
	t.Helper()
	responses := make([]*http.Response, n)
	errs := make([]error, n)
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			responses[i], errs[i] = client.Get(url)
		}()
	}
	wg.Wait()
	for i := range errs {
		require.NoError(t, errs[i])
		require.Less(t, responses[i].StatusCode, http.StatusInternalServerError)
		if responses[i].StatusCode != http.StatusOK {
			require.NoError(t, responses[i].Body.Close())
			responses[i] = nil
		}
	}
	return responses
}

func countStatus(responses []*http.Response, status int) int {
	n := 0
	for _, resp := range responses {
		if resp != nil && resp.StatusCode == status {
			n++
		}
	}
	return n
}

func heapAlloc() uint64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}

func gzipMember(t *testing.T, plain []byte) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, gzip.BestCompression)
	require.NoError(t, err)
	_, err = zw.Write(plain)
	require.NoError(t, err)
	require.NoError(t, zw.Close())
	return buf.Bytes()
}
