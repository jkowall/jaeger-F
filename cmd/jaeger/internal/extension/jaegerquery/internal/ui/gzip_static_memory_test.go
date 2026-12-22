// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package ui

import (
	"io"
	"net"
	"net/http"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/cmd/jaeger/internal/extension/jaegerquery/internal/ui/testdata"
)

// embeddedAssetSize is the decompressed size of testdata/actual/static/app.js.gz.
const embeddedAssetSize = 4 << 20

// concurrentEmbeddedReads is how many responses for that asset are held open.
const concurrentEmbeddedReads = 8

func TestEmbeddedUIAssetsDoNotRetainPerRequestDecompressedCopies(t *testing.T) {
	previous := actualAssetsFS
	actualAssetsFS = testdata.TestFS
	t.Cleanup(func() { actualAssetsFS = previous })

	assets := GetStaticFiles(zap.NewNop())
	mux := http.NewServeMux()
	// Same registration the query static handler uses for /static/.
	mux.Handle("/static/", http.FileServer(assets))

	var inFlight atomic.Int32
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	srv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			inFlight.Add(1)
			defer inFlight.Add(-1)
			mux.ServeHTTP(w, r)
		}),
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

	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}
	url := "http://" + ln.Addr().String() + "/static/app.js"

	before := heapAlloc()
	responses := make([]*http.Response, concurrentEmbeddedReads)
	errs := make([]error, concurrentEmbeddedReads)
	var wg sync.WaitGroup
	wg.Add(concurrentEmbeddedReads)
	for i := 0; i < concurrentEmbeddedReads; i++ {
		go func() {
			defer wg.Done()
			responses[i], errs[i] = client.Get(url)
		}()
	}
	wg.Wait()
	served := 0
	for i := range errs {
		require.NoError(t, errs[i])
		require.Less(t, responses[i].StatusCode, http.StatusInternalServerError)
		if responses[i].StatusCode == http.StatusOK {
			served++
			continue
		}
		require.NoError(t, responses[i].Body.Close())
		responses[i] = nil
	}
	if served == concurrentEmbeddedReads {
		require.Eventually(t, func() bool {
			return inFlight.Load() > 0
		}, 5*time.Second, 10*time.Millisecond, "server finished the static responses before the client read them")
	}

	after := heapAlloc()
	var growth uint64
	if after > before {
		growth = after - before
	}
	for _, held := range responses {
		if held != nil {
			require.NoError(t, held.Body.Close())
		}
	}

	const maxRetained = embeddedAssetSize * 3
	if growth > maxRetained {
		t.Fatalf("in-flight GET /static/app.js retained %d heap bytes across %d responses of a %d byte embedded asset; each open kept its own decompressed copy until the response finished",
			growth, concurrentEmbeddedReads, embeddedAssetSize)
	}

	resp, err := client.Get(url)
	require.NoError(t, err)
	body, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Len(t, body, embeddedAssetSize)
	require.Equal(t, byte('A'), body[0])
	require.Equal(t, byte('A'), body[len(body)-1])
}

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

func heapAlloc() uint64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}
