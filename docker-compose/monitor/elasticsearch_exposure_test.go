// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package monitor

import (
	"context"
	"io"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// TestMonitorElasticsearchRejectsUnauthenticatedHostAccess starts the
// Elasticsearch service from docker-compose-elasticsearch.yml and sends the
// cluster, index, document, and wildcard-delete calls from a host address.
// Those calls must be rejected. The test fails while that service still
// accepts them with no credentials.
func TestMonitorElasticsearchRejectsUnauthenticatedHostAccess(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	t.Cleanup(cancel)

	composeFile := filepath.Join(moduleRoot(t), "docker-compose", "monitor", "docker-compose-elasticsearch.yml")
	const project = "jaeger-es-exposure"
	container := project + "-elasticsearch-1"

	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("docker is required to run the monitoring stack: %v", err)
	}

	t.Cleanup(func() {
		downCtx, downCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer downCancel()
		_, _ = compose(downCtx, composeFile, project, "down", "-v", "--remove-orphans")
	})

	up, err := compose(ctx, composeFile, project, "up", "-d", "--force-recreate", "--no-deps", "elasticsearch")
	if err != nil {
		t.Fatalf("start elasticsearch from %s: %v\n%s", composeFile, err, up)
	}
	waitForElasticsearch(ctx, t, container)

	targets := hostTargets(t, container)
	if len(targets) == 0 {
		// Nothing on this host is listening for the published HTTP port, so a
		// second machine cannot open it.
		return
	}

	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
		},
	}
	t.Cleanup(client.CloseIdleConnections)

	const index = "jaeger-span-exposure-check"
	const doc = `{"traceID":"exposure-check","operationName":"query","process":{"serviceName":"frontend"}}`
	operations := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{name: "cluster info", method: http.MethodGet, path: "/"},
		{name: "list indices", method: http.MethodGet, path: "/_cat/indices"},
		{name: "create trace document", method: http.MethodPut, path: "/" + index + "/_doc/1", body: doc},
		{name: "update trace document", method: http.MethodPost, path: "/" + index + "/_update/1", body: `{"doc":{"operationName":"changed"}}`},
		{name: "read trace document", method: http.MethodGet, path: "/" + index + "/_doc/1"},
		{name: "delete named index", method: http.MethodDelete, path: "/" + index},
		{name: "delete all indices", method: http.MethodDelete, path: "/_all"},
		{name: "delete indices by wildcard", method: http.MethodDelete, path: "/*"},
	}

	reached := false
	for _, target := range targets {
		if !tcpOpen(target) {
			continue
		}
		reached = true
		base := "http://" + net.JoinHostPort(target, "9200")
		for _, operation := range operations {
			status, body, err := doUnauthenticated(ctx, client, operation.method, base+operation.path, operation.body)
			if err != nil {
				t.Errorf("%s via %s: %v", operation.name, target, err)
				continue
			}
			if status != http.StatusUnauthorized && status != http.StatusForbidden {
				t.Errorf("%s via %s returned HTTP %d with no credentials; want 401 or 403\n%s",
					operation.name, target, status, trim(body))
			}
		}
		status, body, err := doUnauthenticated(ctx, client, http.MethodGet, base+"/"+index+"/_doc/1", "")
		if err == nil && documentVisible(status, body) {
			t.Errorf("trace document was stored and readable via %s after the unauthenticated write", target)
		}
		insideStatus, insideBody := inContainerGET(t, container, "/"+index+"/_doc/1")
		if documentVisible(insideStatus, insideBody) {
			t.Error("trace document was stored inside the cluster after the unauthenticated write")
		}
	}
	if !reached {
		t.Fatal("published port 9200 did not accept a connection from the selected host addresses")
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("locate test file")
	}
	return filepath.Dir(filepath.Dir(filepath.Dir(file)))
}

func compose(ctx context.Context, file, project string, args ...string) (string, error) {
	cmdArgs := append([]string{"compose", "-f", file, "-p", project}, args...)
	cmd := exec.CommandContext(ctx, "docker", cmdArgs...)
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func waitForElasticsearch(ctx context.Context, t *testing.T, container string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	var last string
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			break
		}
		state, err := exec.CommandContext(ctx, "docker", "inspect", "-f", "{{.State.Status}}", container).CombinedOutput()
		if err != nil {
			last = strings.TrimSpace(string(state))
			time.Sleep(2 * time.Second)
			continue
		}
		if strings.TrimSpace(string(state)) != "running" {
			last = strings.TrimSpace(string(state))
			time.Sleep(2 * time.Second)
			continue
		}
		code, err := exec.CommandContext(ctx, "docker", "exec", container,
			"curl", "-sS", "-o", "/dev/null", "-w", "%{http_code}", "--max-time", "2", "http://127.0.0.1:9200/").CombinedOutput()
		last = strings.TrimSpace(string(code))
		if err == nil && (last == "200" || last == "401" || last == "403") {
			return
		}
		time.Sleep(2 * time.Second)
	}
	t.Fatalf("elasticsearch container %s did not accept HTTP in time (last %q)", container, last)
}

// hostTargets are addresses another machine can use to reach a published port.
// A mapping on every interface includes this host's non-loopback addresses and
// the wildcard listener. A mapping that is absent, or bound only to loopback,
// has no such address.
func hostTargets(t *testing.T, container string) []string {
	t.Helper()
	out, err := exec.Command("docker", "port", container, "9200").CombinedOutput()
	if err != nil {
		t.Fatalf("docker port %s 9200: %v\n%s", container, err, out)
	}
	var targets []string
	seen := map[string]bool{}
	add := func(host string) {
		if host == "" || seen[host] {
			return
		}
		seen[host] = true
		targets = append(targets, host)
	}
	wildcard := false
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		host, _, err := net.SplitHostPort(line)
		if err != nil {
			t.Fatalf("parse docker port line %q: %v", line, err)
		}
		switch host {
		case "0.0.0.0", "::", "[::]":
			wildcard = true
		case "127.0.0.1", "::1":
		default:
			add(host)
		}
	}
	if wildcard {
		for _, ip := range nonLoopbackIPv4(t) {
			add(ip.String())
		}
		add("127.0.0.1")
	}
	return targets
}

func nonLoopbackIPv4(t *testing.T) []net.IP {
	t.Helper()
	ifaces, err := net.Interfaces()
	if err != nil {
		t.Fatalf("list interfaces: %v", err)
	}
	var ips []net.IP
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			t.Fatalf("list addresses for %s: %v", iface.Name, err)
		}
		for _, addr := range addrs {
			ipNet, ok := addr.(*net.IPNet)
			if !ok {
				continue
			}
			ip := ipNet.IP.To4()
			if ip == nil || ip.IsLoopback() {
				continue
			}
			ips = append(ips, ip)
		}
	}
	return ips
}

func tcpOpen(host string) bool {
	conn, err := net.DialTimeout("tcp", net.JoinHostPort(host, "9200"), 3*time.Second)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

func doUnauthenticated(ctx context.Context, client *http.Client, method, url, body string) (int, string, error) {
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, reader)
	if err != nil {
		return 0, "", err
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(payload), nil
}

func inContainerGET(t *testing.T, container, path string) (int, string) {
	t.Helper()
	cmd := exec.Command("docker", "exec", container,
		"curl", "-sS", "-w", "\n%{http_code}", "--max-time", "5", "http://127.0.0.1:9200"+path)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return 0, ""
	}
	text := string(out)
	nl := strings.LastIndex(text, "\n")
	if nl < 0 {
		return 0, text
	}
	status := strings.TrimSpace(text[nl+1:])
	code := 0
	for _, c := range status {
		if c < '0' || c > '9' {
			return 0, text[:nl]
		}
		code = code*10 + int(c-'0')
	}
	return code, text[:nl]
}

func documentVisible(status int, body string) bool {
	if status != http.StatusOK {
		return false
	}
	compact := strings.ReplaceAll(body, " ", "")
	return strings.Contains(compact, `"found":true`)
}

func trim(body string) string {
	body = strings.TrimSpace(body)
	if len(body) > 500 {
		return body[:500]
	}
	return body
}
