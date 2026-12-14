// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package file

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/testutils"
)

func startServerOn(t *testing.T, ip string, handler http.Handler) *httptest.Server {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	require.NoError(t, srv.Listener.Close())
	ln, err := net.Listen("tcp", net.JoinHostPort(ip, "0"))
	require.NoError(t, err)
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)
	return srv
}

func TestDownloadSamplingStrategiesFollowsSameHostRedirect(t *testing.T) {
	srv := startServerOn(t, "127.0.0.1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/strategies" {
			_, _ = io.WriteString(w, strategiesJSON(0.8))
			return
		}
		http.Redirect(w, r, "/strategies", http.StatusMovedPermanently)
	}))

	provider := &samplingProvider{logger: zap.NewNop()}
	body, err := provider.downloadSamplingStrategies(srv.URL + "/old")
	require.NoError(t, err)
	assert.JSONEq(t, strategiesJSON(0.8), string(body))
}

func TestDownloadSamplingStrategiesRefusesOtherOriginRedirects(t *testing.T) {
	const sentinel = "redirect-target-body-sentinel"
	var otherHits atomic.Int32
	other := startServerOn(t, "127.0.0.2", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherHits.Add(1)
		_, _ = io.WriteString(w, `{"default_strategy":{"type":"probabilistic","param":1},"x":"`+sentinel+`"}`)
	}))
	sameIPOtherPort := startServerOn(t, "127.0.0.1", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		otherHits.Add(1)
		_, _ = io.WriteString(w, sentinel)
	}))
	otherURL := strings.TrimPrefix(other.URL, "http://")

	tests := []struct {
		name   string
		status int
		target func(r *http.Request) string
	}{
		{name: "302 to other host", status: http.StatusFound, target: func(*http.Request) string { return other.URL + "/doc" }},
		{name: "301 to other host", status: http.StatusMovedPermanently, target: func(*http.Request) string { return other.URL + "/doc" }},
		{name: "307 to other host", status: http.StatusTemporaryRedirect, target: func(*http.Request) string { return other.URL + "/doc" }},
		{name: "308 to other host", status: http.StatusPermanentRedirect, target: func(*http.Request) string { return other.URL + "/doc" }},
		{name: "same IP other port", status: http.StatusFound, target: func(*http.Request) string { return sameIPOtherPort.URL + "/doc" }},
		{name: "userinfo naming configured host", status: http.StatusFound, target: func(r *http.Request) string { return "http://" + r.Host + "@" + otherURL + "/doc" }},
		{name: "protocol-relative", status: http.StatusFound, target: func(*http.Request) string { return "//" + otherURL + "/doc" }},
		{name: "scheme change on same host", status: http.StatusFound, target: func(r *http.Request) string { return "https://" + r.Host + "/doc" }},
		{
			name: "same-host hop then other host", status: http.StatusFound,
			target: func(r *http.Request) string {
				if r.URL.Path == "/hop" {
					return other.URL + "/doc"
				}
				return "/hop"
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			otherHits.Store(0)
			configured := startServerOn(t, "127.0.0.1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, tt.target(r), tt.status)
			}))

			logger, logs := testutils.NewLogger()
			provider := &samplingProvider{logger: logger}
			body, err := provider.downloadSamplingStrategies(configured.URL + "/start")
			require.ErrorContains(t, err, "redirects to a different scheme or host are not followed")
			assert.NotContains(t, err.Error(), sentinel)
			assert.Nil(t, body)
			assert.Zero(t, otherHits.Load())
			assert.NotContains(t, logs.String(), sentinel)
		})
	}
}

func TestDownloadSamplingStrategiesStopsRedirectLoop(t *testing.T) {
	srv := startServerOn(t, "127.0.0.1", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, r.URL.Path, http.StatusFound)
	}))

	provider := &samplingProvider{logger: zap.NewNop()}
	_, err := provider.downloadSamplingStrategies(srv.URL + "/loop")
	require.ErrorContains(t, err, "stopped after 10 redirects")
}

func TestDownloadSamplingStrategiesOmitsErrorBody(t *testing.T) {
	const sentinel = "error-body-sentinel"
	srv := startServerOn(t, "127.0.0.1", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, sentinel)
	}))

	provider := &samplingProvider{logger: zap.NewNop()}
	_, err := provider.downloadSamplingStrategies(srv.URL)
	require.EqualError(t, err, "receiving 403 Forbidden while downloading strategies file")
}

func TestDownloadSamplingStrategiesRejectsOversizedBody(t *testing.T) {
	srv := startServerOn(t, "127.0.0.1", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, strings.Repeat(" ", maxStrategiesResponseBytes+1))
	}))

	provider := &samplingProvider{logger: zap.NewNop()}
	_, err := provider.downloadSamplingStrategies(srv.URL)
	require.ErrorContains(t, err, "sampling strategies HTTP response body exceeds")
}

func TestUpdateSamplingStrategyDoesNotLogBody(t *testing.T) {
	const sentinel = "update-body-sentinel"
	logger, logs := testutils.NewLogger()
	provider := &samplingProvider{logger: logger}
	err := provider.updateSamplingStrategy([]byte(`{"service_strategies":[],"extra":"` + sentinel + `"}`))
	require.NoError(t, err)
	assert.Contains(t, logs.String(), "Updated sampling strategies")
	assert.NotContains(t, logs.String(), sentinel)
}
