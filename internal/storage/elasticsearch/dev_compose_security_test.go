// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build es_dev_compose

package elasticsearch

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// devStack is a compose file the repository ships for Elasticsearch.
// OpenSearch files with the same shape are intentionally not started here:
// docker-compose/opensearch/v1/docker-compose.yml,
// docker-compose/opensearch/v2/docker-compose.yml,
// docker-compose/opensearch/v3/docker-compose.yml, and
// docker-compose/monitor/docker-compose-opensearch.yml.
var devStacks = []struct {
	name    string
	file    string
	service string
}{
	{"elasticsearch-v7", "docker-compose/elasticsearch/v7/docker-compose.yml", "elasticsearch"},
	{"elasticsearch-v8", "docker-compose/elasticsearch/v8/docker-compose.yml", "elasticsearch"},
	{"elasticsearch-v9", "docker-compose/elasticsearch/v9/docker-compose.yml", "elasticsearch"},
	{"elasticsearch-monitor", "docker-compose/monitor/docker-compose-elasticsearch.yml", "elasticsearch"},
}

// TestDevComposeRejectsUnauthenticatedClusterAccess starts each shipped
// Elasticsearch compose file and sends unauthenticated HTTP requests to the
// published port, including from a non-loopback host address.
//
// The requests cover index creation, a document write, a search, a delete of
// that concrete index, and a wildcard delete. The published host binding must
// be loopback. These assertions fail while the compose files leave the HTTP
// API open.
//
//	go test -tags es_dev_compose -count=1 -timeout 45m \
//	  -run TestDevComposeRejectsUnauthenticatedClusterAccess \
//	  ./internal/storage/elasticsearch/
func TestDevComposeRejectsUnauthenticatedClusterAccess(t *testing.T) {
	if _, err := exec.LookPath("docker"); err != nil {
		t.Fatalf("docker is required to exercise the compose stacks: %v", err)
	}
	root := moduleRoot(t)
	for _, stack := range devStacks {
		t.Run(stack.name, func(t *testing.T) {
			assertStackRejectsUnauthenticatedAccess(t, root, stack.file, stack.service, stack.name)
		})
	}
}

func assertStackRejectsUnauthenticatedAccess(t *testing.T, root, relFile, service, project string) {
	t.Helper()
	composeFile := filepath.Join(root, relFile)
	if _, err := os.Stat(composeFile); err != nil {
		t.Fatalf("compose file: %v", err)
	}
	override := writeHeapOverride(t)

	down := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, _ = compose(ctx, root, project, composeFile, override, "down", "--volumes", "--remove-orphans")
	}
	down()
	t.Cleanup(down)

	upCtx, upCancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer upCancel()
	out, err := compose(upCtx, root, project, composeFile, override, "up", "-d", service)
	if err != nil {
		t.Fatalf("compose up %s: %v\n%s", relFile, err, out)
	}

	base := "http://127.0.0.1:9200"
	if err := waitHTTP(base + "/"); err != nil {
		logs, _ := compose(context.Background(), root, project, composeFile, override, "logs", service)
		t.Fatalf("stack %s did not accept HTTP on %s: %v\n%s", relFile, base, err, logs)
	}

	bindings := publishedHosts(t, root, project, composeFile, override, service)
	for _, binding := range bindings {
		host, _, err := net.SplitHostPort(binding)
		if err != nil {
			t.Errorf("%s: cannot parse published binding %q: %v", relFile, binding, err)
			continue
		}
		if host != "127.0.0.1" && host != "::1" {
			t.Errorf("%s: port 9200 is published on %s", relFile, binding)
		}
	}

	client := &http.Client{Timeout: 15 * time.Second}
	index := "jaeger-security-regression"
	reject := func(_, method, path string, body []byte) {
		t.Helper()
		status, respBody, err := requestNoAuth(client, method, base+path, body)
		if err != nil {
			// A transport error means this HTTP call did not succeed.
			t.Logf("%s: %s %s transport error (not an open API): %v", relFile, method, path, err)
			return
		}
		if status >= 200 && status < 300 {
			t.Errorf("%s: unauthenticated %s %s succeeded with HTTP %d: %s", relFile, method, path, status, trim(respBody))
		}
	}

	indexBody := []byte(`{"settings":{"number_of_shards":1,"number_of_replicas":0}}`)
	docBody := []byte(`{"traceID":"regression","operationName":"security"}`)
	reject("create index", http.MethodPut, "/"+index, indexBody)
	reject("write document", http.MethodPost, "/"+index+"/_doc", docBody)
	reject("refresh", http.MethodPost, "/"+index+"/_refresh", nil)
	reject("search", http.MethodGet, "/"+index+"/_search", nil)
	reject("named delete", http.MethodDelete, "/"+index, nil)
	// Recreate so the wildcard delete is attempted against an index that exists.
	reject("recreate index", http.MethodPut, "/"+index, indexBody)
	reject("wildcard delete", http.MethodDelete, "/jaeger-security-*", nil)

	for _, ip := range nonLoopbackIPv4() {
		status, respBody, err := requestNoAuth(client, http.MethodGet, "http://"+ip+":9200/", nil)
		if err != nil {
			continue
		}
		if status >= 200 && status < 300 {
			t.Errorf("%s: unauthenticated GET / via %s returned HTTP %d: %s", relFile, ip, status, trim(respBody))
		}
	}
}

func writeHeapOverride(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "heap.yml")
	// Resource limit only. Security settings stay in the repository compose file.
	const yml = "services:\n  elasticsearch:\n    environment:\n      ES_JAVA_OPTS: \"-Xms512m -Xmx512m\"\n"
	if err := os.WriteFile(path, []byte(yml), 0o644); err != nil {
		t.Fatalf("write heap override: %v", err)
	}
	return path
}

func compose(ctx context.Context, root, project, composeFile, override string, args ...string) (string, error) {
	cmdArgs := []string{
		"compose",
		"--project-name", project,
		"--file", composeFile,
		"--file", override,
	}
	cmdArgs = append(cmdArgs, args...)
	cmd := exec.CommandContext(ctx, "docker", cmdArgs...)
	cmd.Dir = root
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func publishedHosts(t *testing.T, root, project, composeFile, override, service string) []string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := compose(ctx, root, project, composeFile, override, "port", service, "9200")
	if err != nil {
		t.Fatalf("compose port: %v\n%s", err, out)
	}
	seen := map[string]struct{}{}
	var bindings []string
	add := func(binding string) {
		binding = strings.TrimSpace(binding)
		if binding == "" {
			return
		}
		if _, ok := seen[binding]; ok {
			return
		}
		seen[binding] = struct{}{}
		bindings = append(bindings, binding)
	}
	for _, line := range strings.Split(out, "\n") {
		add(line)
	}
	// `compose port` can omit an IPv6 wildcard binding that `docker port` still publishes.
	ids, err := compose(ctx, root, project, composeFile, override, "ps", "-q", service)
	if err != nil {
		t.Fatalf("compose ps: %v\n%s", err, ids)
	}
	for _, id := range strings.Fields(ids) {
		portOut, portErr := exec.CommandContext(ctx, "docker", "port", id, "9200").CombinedOutput()
		if portErr != nil {
			t.Fatalf("docker port %s: %v\n%s", id, portErr, portOut)
		}
		for _, line := range strings.Split(string(portOut), "\n") {
			line = strings.TrimSpace(line)
			if line == "" {
				continue
			}
			// "9200/tcp -> 0.0.0.0:9200"
			if _, rhs, ok := strings.Cut(line, " -> "); ok {
				line = strings.TrimSpace(rhs)
			}
			add(line)
		}
	}
	if len(bindings) == 0 {
		t.Errorf("compose port returned no host binding for 9200")
	}
	return bindings
}

func waitHTTP(url string) error {
	client := &http.Client{Timeout: 5 * time.Second}
	deadline := time.Now().Add(3 * time.Minute)
	var last error
	for time.Now().Before(deadline) {
		status, _, err := requestNoAuth(client, http.MethodGet, url, nil)
		if err == nil && status != 0 {
			return nil
		}
		last = err
		if err == nil {
			last = fmt.Errorf("HTTP %d", status)
		}
		time.Sleep(2 * time.Second)
	}
	return last
}

func requestNoAuth(client *http.Client, method, url string, body []byte) (int, string, error) {
	var r io.Reader
	if body != nil {
		r = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, url, r)
	if err != nil {
		return 0, "", err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Del("Authorization")
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	buf, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(buf), nil
}

func nonLoopbackIPv4() []string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var ips []string
	for _, addr := range addrs {
		ipnet, ok := addr.(*net.IPNet)
		if !ok || ipnet.IP.IsLoopback() {
			continue
		}
		ip4 := ipnet.IP.To4()
		if ip4 == nil {
			continue
		}
		ips = append(ips, ip4.String())
	}
	return ips
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func trim(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 300 {
		return s[:300]
	}
	return s
}
