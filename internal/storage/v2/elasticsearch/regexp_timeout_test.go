// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	es "github.com/jaegertracing/jaeger/internal/storage/elasticsearch"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
)

// TestDefaultConfigBoundsQueryWait checks the timeout a deployment gets when it does not set
// query_timeout. Zero means the search client waits for the cluster with no deadline, so a
// regexp the cluster is still compiling holds the query goroutine until the cluster finishes.
func TestDefaultConfigBoundsQueryWait(t *testing.T) {
	cfg := DefaultConfig()
	require.Greater(t, cfg.QueryTimeout, time.Duration(0))
	require.LessOrEqual(t, cfg.QueryTimeout, 15*time.Second)

	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case <-started:
		default:
			close(started)
		}
		<-release
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	cfg.Servers = []string{srv.URL}
	cfg.Version = uint(es.ElasticV7)
	client, err := esclient.NewClient(context.Background(), &cfg, zap.NewNop(), nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })

	done := make(chan error, 1)
	go func() {
		_, err := esclient.SearchClient{Client: client}.Search(context.Background(), []string{"jaeger-span"}, esclient.SearchRequest{})
		done <- err
	}()

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("search was not sent")
	}
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(cfg.QueryTimeout + 2*time.Second):
		t.Fatal("search with the default query timeout waited past the deadline")
	}
}
