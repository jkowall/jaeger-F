// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package internal

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

const (
	metricsDisclosureChildEnv = "JAEGER_METRICS_DISCLOSURE_CHILD"
	// Same value cmd/jaeger/Dockerfile sets for the release and debug images.
	imageListenHost = "0.0.0.0"
	metricsPort     = "8888"
	otlpHTTPPort    = "4318"
)

// TestDefaultAllInOnePrometheusMetricsAreNotNetworkReadable starts jaeger the
// way the official image does: no --config argument, so the embedded
// all-in-one configuration is used, and JAEGER_LISTEN_HOST set to all IPv4
// interfaces. It then requests /metrics on port 8888 from a non-loopback
// address with no credential and with a placeholder credential.
//
// The process must not return its operational metrics to that client. While
// the embedded reader is published on the image listen host with no
// authenticator, this test fails.
func TestDefaultAllInOnePrometheusMetricsAreNotNetworkReadable(t *testing.T) {
	if os.Getenv(metricsDisclosureChildEnv) == "1" {
		serveEmbeddedAllInOne()
		return
	}

	targets := nonLoopbackIPv4(t)
	output, exited := startOfficialImageAllInOne(t)
	waitUntilReady(t, output, exited)

	// One accepted span makes the receiver record request and outcome counters
	// before the scrape. The scrape is the check under test.
	postProbeSpan(t, targets)

	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:              nil,
			DisableCompression: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	t.Cleanup(client.CloseIdleConnections)

	headers := []struct {
		name  string
		value string
	}{
		{name: "no Authorization header", value: ""},
		{name: "Authorization set to a placeholder", value: "Bearer placeholder-not-a-credential"},
	}

	var exposed []string
	var refused int
	for _, target := range targets {
		metricsURL := "http://" + net.JoinHostPort(target, metricsPort) + "/metrics"
		for _, header := range headers {
			status, body, err := getMetrics(client, metricsURL, header.value)
			if err != nil {
				refused++
				t.Logf("%s %s: %v", metricsURL, header.name, err)
				continue
			}
			if status == http.StatusUnauthorized || status == http.StatusForbidden {
				refused++
				t.Logf("%s %s: HTTP %d", metricsURL, header.name, status)
				continue
			}
			lines := operationalMetricLines(body)
			if len(lines) == 0 {
				head := body
				if len(head) > 400 {
					head = head[:400]
				}
				t.Fatalf("%s %s returned HTTP %d without the Jaeger telemetry series; body starts %q",
					metricsURL, header.name, status, head)
			}
			exposed = append(exposed, fmt.Sprintf("%s with %s returned HTTP %d\n%s",
				metricsURL, header.name, status, strings.Join(lines, "\n")))
		}
	}

	if len(exposed) > 0 {
		t.Fatalf("non-loopback client read Jaeger process metrics from the default all-in-one Prometheus reader:\n%s",
			strings.Join(exposed, "\n"))
	}
	if refused == 0 {
		t.Fatal("no non-loopback metrics request was attempted")
	}
}

func serveEmbeddedAllInOne() {
	factories, err := Components()
	if err != nil {
		panic(err)
	}
	cmd := NewCommand(factories)
	// Non-nil empty args: do not parse the test binary's flags, and do not pass --config.
	cmd.SetArgs([]string{})
	if err := cmd.Execute(); err != nil {
		panic(err)
	}
}

func startOfficialImageAllInOne(t *testing.T) (*threadSafeBuffer, <-chan struct{}) {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestDefaultAllInOnePrometheusMetricsAreNotNetworkReadable$", "-test.v", "-test.count=1")
	cmd.Env = replaceEnv(os.Environ(), "JAEGER_LISTEN_HOST", imageListenHost)
	cmd.Env = append(cmd.Env, metricsDisclosureChildEnv+"=1")
	wd, err := os.Getwd()
	require.NoError(t, err)
	cmd.Dir = wd
	output := &threadSafeBuffer{}
	cmd.Stdout = output
	cmd.Stderr = output
	require.NoError(t, cmd.Start())

	exited := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(exited)
	}()
	t.Cleanup(func() {
		select {
		case <-exited:
			return
		default:
		}
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case <-exited:
		case <-time.After(20 * time.Second):
			_ = cmd.Process.Kill()
			<-exited
		}
	})
	return output, exited
}

func waitUntilReady(t *testing.T, output *threadSafeBuffer, exited <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case <-exited:
			t.Fatalf("jaeger exited before it was ready\n%s", output.String())
		default:
		}
		if strings.Contains(output.String(), "Everything is ready. Begin running and processing data.") &&
			strings.Contains(output.String(), "No '--config' flags detected, using default All-in-One configuration") {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatalf("jaeger did not become ready\n%s", output.String())
}

func postProbeSpan(t *testing.T, targets []string) {
	t.Helper()
	const payload = `{"resourceSpans":[{"scopeSpans":[{"spans":[{"traceId":"0123456789abcdef0123456789abcdef","spanId":"0123456789abcdef","name":"metrics-disclosure-probe","startTimeUnixNano":"1000000000","endTimeUnixNano":"2000000000"}]}]}]}`
	client := &http.Client{
		Timeout: 5 * time.Second,
		Transport: &http.Transport{
			Proxy:              nil,
			DisableCompression: true,
		},
	}
	defer client.CloseIdleConnections()
	for _, target := range targets {
		req, err := http.NewRequest(http.MethodPost, "http://"+net.JoinHostPort(target, otlpHTTPPort)+"/v1/traces", strings.NewReader(payload))
		if err != nil {
			t.Logf("probe request: %v", err)
			continue
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			t.Logf("probe span to %s: %v", target, err)
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		resp.Body.Close()
		t.Logf("probe span to %s: HTTP %d %s", target, resp.StatusCode, bytes.TrimSpace(body))
		if resp.StatusCode == http.StatusOK {
			// Let the exporter queue observe the span and the batch flush.
			time.Sleep(500 * time.Millisecond)
			return
		}
	}
}

func getMetrics(client *http.Client, metricsURL, authorization string) (int, []byte, error) {
	req, err := http.NewRequest(http.MethodGet, metricsURL, nil)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Accept", "text/plain")
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

func operationalMetricLines(body []byte) []string {
	// Names the default reader exports for queue state, request and error
	// counts, and the batch-size histogram that the collector keeps only at
	// the detailed telemetry level.
	needles := []string{
		"otelcol_exporter_queue_size",
		"otelcol_exporter_queue_capacity",
		"otelcol_exporter_queue_batch_send_size_sum",
		"otelcol_exporter_send_failed_spans",
		"otelcol_receiver_requests",
		"otelcol_receiver_accepted_spans",
		"otelcol_receiver_failed_spans",
		"otelcol_receiver_refused_spans",
		"otelcol_process_uptime",
	}
	found := map[string]string{}
	for _, line := range strings.Split(string(body), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		for _, needle := range needles {
			if _, ok := found[needle]; ok {
				continue
			}
			if strings.Contains(line, needle) {
				found[needle] = line
			}
		}
	}
	var lines []string
	for _, needle := range needles {
		if line, ok := found[needle]; ok {
			lines = append(lines, line)
		}
	}
	return lines
}

func nonLoopbackIPv4(t *testing.T) []string {
	t.Helper()
	ifaces, err := net.Interfaces()
	require.NoError(t, err)
	var ips []string
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		require.NoError(t, err)
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP.To4()
			if ip == nil || ip.IsLoopback() || ip.IsUnspecified() {
				continue
			}
			ips = append(ips, ip.String())
		}
	}
	require.NotEmpty(t, ips, "need a non-loopback IPv4 address to request metrics from")
	return ips
}

func replaceEnv(base []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(base)+1)
	for _, entry := range base {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, prefix+value)
}

// threadSafeBuffer is the child process output. The test reads it while the
// process writes it.
type threadSafeBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *threadSafeBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *threadSafeBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
