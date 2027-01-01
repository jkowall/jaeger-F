// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package opensearch_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jaegertracing/jaeger/internal/testutils"
)

func TestMain(m *testing.M) {
	testutils.VerifyGoLeaks(m)
}

// probeIndex is created only by these tests. It is not a Jaeger index name
// that a running collector would use, so a successful call is this test's own
// write rather than a pre-existing document.
const probeIndex = "jaeger-span-auth-probe"

// devStack is one documented way to start the OpenSearch node these tests call.
type devStack struct {
	name string
	file string
}

// TestDevStacksRejectUnauthenticatedIndexOperations starts each OpenSearch
// development stack that publishes the HTTP port and sends list, read, write,
// and delete calls with no credentials.
//
// The calls must be rejected. A 2xx response, or any other response that shows
// the index API ran the call, fails the test. A mutating call that is rejected
// with 401 or 403 must also leave no probe index behind. While the stacks
// disable the security plugin, this test fails.
func TestDevStacksRejectUnauthenticatedIndexOperations(t *testing.T) {
	if _, err := dockerExec(context.Background(), "info"); err != nil {
		t.Fatalf("docker is required to run the documented OpenSearch stacks: %v", err)
	}

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	repoRoot := filepath.Clean(filepath.Join(filepath.Dir(thisFile), "..", ".."))

	stacks := []devStack{
		{name: "v1", file: "docker-compose/opensearch/v1/docker-compose.yml"},
		{name: "v2", file: "docker-compose/opensearch/v2/docker-compose.yml"},
		{name: "v3", file: "docker-compose/opensearch/v3/docker-compose.yml"},
		{name: "monitor", file: "docker-compose/monitor/docker-compose-opensearch.yml"},
	}

	// A stack started outside this test can still hold host port 9200.
	for _, stack := range stacks {
		composeFile := filepath.Join(repoRoot, stack.file)
		_, _ = dockerExec(context.Background(), "compose", "-f", composeFile, "down", "-v", "--remove-orphans")
		_, _ = dockerExec(context.Background(), "compose", "-f", composeFile, "-p", "osauth-"+stack.name, "down", "-v", "--remove-orphans")
	}

	for _, stack := range stacks {
		t.Run(stack.name, func(t *testing.T) {
			exerciseDevStack(t, repoRoot, stack)
		})
	}
}

func exerciseDevStack(t *testing.T, repoRoot string, stack devStack) {
	t.Helper()

	composeFile := filepath.Join(repoRoot, stack.file)
	project := "osauth-" + stack.name
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()

	down := func() {
		downCtx, downCancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer downCancel()
		// Stop both the test project and a stack started from this compose file
		// without a project name, so a leftover container cannot keep port 9200.
		_, _ = dockerExec(downCtx, "compose", "-f", composeFile, "-p", project, "down", "-v", "--remove-orphans")
		_, _ = dockerExec(downCtx, "compose", "-f", composeFile, "down", "-v", "--remove-orphans")
	}
	down()
	t.Cleanup(down)

	upOut, err := dockerExec(ctx, "compose", "-f", composeFile, "-p", project, "up", "-d", "opensearch")
	if err != nil {
		t.Fatalf("start %s: %v\n%s", stack.file, err, upOut)
	}

	cid, err := containerID(ctx, composeFile, project)
	if err != nil {
		t.Fatalf("container id for %s: %v", stack.file, err)
	}

	bases := waitForHTTP(ctx, t, composeFile, project, cid)
	if len(bases) == 0 {
		t.Fatalf("%s did not accept HTTP on a host or container address before the deadline", stack.file)
	}

	client := &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			Proxy:             nil,
		},
	}

	ops := []indexOp{
		{name: "list", method: http.MethodGet, path: "/_cat/indices"},
		{name: "create", method: http.MethodPut, path: "/" + probeIndex, body: `{"settings":{"number_of_shards":1,"number_of_replicas":0}}`, mutating: true},
		{name: "write", method: http.MethodPut, path: "/" + probeIndex + "/_doc/span-1?refresh=true", body: `{"traceID":"probe","spanID":"probe"}`, mutating: true},
		{name: "read", method: http.MethodGet, path: "/" + probeIndex + "/_doc/span-1"},
		{name: "search", method: http.MethodPost, path: "/" + probeIndex + "/_search", body: `{"query":{"match_all":{}}}`},
		{name: "update", method: http.MethodPost, path: "/" + probeIndex + "/_update/span-1?refresh=true", body: `{"doc":{"spanID":"changed"}}`, mutating: true},
		{name: "delete-document", method: http.MethodDelete, path: "/" + probeIndex + "/_doc/span-1?refresh=true", mutating: true},
		{name: "delete-index", method: http.MethodDelete, path: "/" + probeIndex, mutating: true},
		{name: "delete-jaeger-pattern", method: http.MethodDelete, path: "/jaeger-*", mutating: true},
	}

	for _, base := range bases {
		t.Run(base.name, func(t *testing.T) {
			rejectedMutation := true
			for _, op := range ops {
				status, body, err := doUnauthenticated(client, base.url, op)
				if err != nil {
					t.Errorf("%s %s %s: request failed: %v", base.url, op.name, op.path, err)
					rejectedMutation = false
					continue
				}
				if status != http.StatusUnauthorized && status != http.StatusForbidden {
					t.Errorf("%s %s %s: unauthenticated call returned %d, want 401 or 403; body: %s",
						base.url, op.name, op.path, status, truncate(body, 240))
					rejectedMutation = false
				}
			}
			if rejectedMutation {
				persisted, err := probeIndexPersisted(ctx, cid)
				if err != nil {
					t.Errorf("check whether a rejected call persisted %s: %v", probeIndex, err)
				} else if persisted {
					t.Errorf("unauthenticated calls were rejected, but %s was still written on the node", probeIndex)
				}
			}
		})
	}
}

type indexOp struct {
	name     string
	method   string
	path     string
	body     string
	mutating bool
}

type baseURL struct {
	name string
	url  string
}

func doUnauthenticated(client *http.Client, base string, op indexOp) (int, string, error) {
	var body io.Reader
	if op.body != "" {
		body = strings.NewReader(op.body)
	}
	req, err := http.NewRequest(op.method, base+op.path, body)
	if err != nil {
		return 0, "", err
	}
	if op.body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	// No Authorization header and no client certificate. The call is anonymous.
	resp, err := client.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return resp.StatusCode, "", err
	}
	return resp.StatusCode, string(payload), nil
}

func waitForHTTP(ctx context.Context, t *testing.T, composeFile, project, cid string) []baseURL {
	t.Helper()
	deadline := time.Now().Add(3 * time.Minute)
	client := &http.Client{
		Timeout: 2 * time.Second,
		Transport: &http.Transport{
			DisableKeepAlives: true,
			Proxy:             nil,
		},
	}
	var last string
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			break
		}
		state, _ := dockerExec(ctx, "inspect", "-f", "{{.State.Status}} {{.State.ExitCode}}", cid)
		state = strings.TrimSpace(state)
		if strings.HasPrefix(state, "exited") || strings.HasPrefix(state, "dead") {
			logs, _ := dockerExec(ctx, "logs", "--tail", "40", cid)
			t.Fatalf("opensearch container %s is %s\n%s", cid, state, redact(logs))
		}
		var reachable []baseURL
		for _, base := range candidateBases(ctx, composeFile, project, cid) {
			req, err := http.NewRequest(http.MethodGet, base.url+"/", nil)
			if err != nil {
				continue
			}
			resp, err := client.Do(req)
			if err != nil {
				last = err.Error()
				continue
			}
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1024))
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
				t.Logf("reachable at %s (%s) with status %d", base.url, base.name, resp.StatusCode)
				reachable = append(reachable, base)
				continue
			}
			last = fmt.Sprintf("%s returned %d", base.url, resp.StatusCode)
		}
		if len(reachable) > 0 {
			return reachable
		}
		time.Sleep(2 * time.Second)
	}
	t.Logf("last HTTP probe: %s", redact(last))
	return nil
}

func candidateBases(ctx context.Context, composeFile, project, cid string) []baseURL {
	seen := map[string]bool{}
	var bases []baseURL
	add := func(name, raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || seen[raw] {
			return
		}
		seen[raw] = true
		bases = append(bases, baseURL{name: name, url: raw})
	}

	portOut, _ := dockerExec(ctx, "compose", "-f", composeFile, "-p", project, "port", "opensearch", "9200")
	for _, line := range strings.Split(portOut, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		host, port, err := net.SplitHostPort(line)
		if err != nil {
			continue
		}
		if host == "0.0.0.0" || host == "::" || host == "" {
			add("published-loopback", "http://127.0.0.1:"+port)
			if ip := primaryIPv4(); ip != "" {
				add("published-nonloopback", "http://"+ip+":"+port)
			}
			continue
		}
		add("published-"+host, "http://"+net.JoinHostPort(host, port))
	}

	ipOut, _ := dockerExec(ctx, "inspect", "-f", "{{range $k,$v := .NetworkSettings.Networks}}{{$v.IPAddress}} {{end}}", cid)
	for _, ip := range strings.Fields(ipOut) {
		if ip == "" {
			continue
		}
		add("container-"+ip, "http://"+ip+":9200")
	}
	return bases
}

func primaryIPv4() string {
	conn, err := net.Dial("udp", "192.0.2.1:9")
	if err != nil {
		return ""
	}
	defer conn.Close()
	addr, ok := conn.LocalAddr().(*net.UDPAddr)
	if !ok || addr.IP == nil {
		return ""
	}
	ip := addr.IP.To4()
	if ip == nil || ip.IsLoopback() {
		return ""
	}
	return ip.String()
}

func containerID(ctx context.Context, composeFile, project string) (string, error) {
	out, err := dockerExec(ctx, "compose", "-f", composeFile, "-p", project, "ps", "-q", "opensearch")
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(out)
	if id == "" {
		return "", fmt.Errorf("no opensearch container")
	}
	return id, nil
}

func probeIndexPersisted(ctx context.Context, cid string) (bool, error) {
	// Search the node data directory for the probe name. A rejection that still
	// creates the index leaves the name in index metadata.
	out, err := dockerExec(ctx, "exec", cid, "grep", "-a", "-R", "-l", "--", probeIndex, "/usr/share/opensearch/data")
	if err != nil {
		text := strings.TrimSpace(out)
		// grep exits 1 when it finds nothing. The docker CLI reports that as an error.
		if text == "" || strings.Contains(err.Error(), "exit status 1") {
			return false, nil
		}
		return false, err
	}
	return strings.TrimSpace(out) != "", nil
}

func dockerExec(ctx context.Context, args ...string) (string, error) {
	cmd, err := dockerCmd(ctx, args...)
	if err != nil {
		return "", err
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err = cmd.Run()
	combined := redact(stdout.String() + stderr.String())
	if err != nil {
		return combined, fmt.Errorf("%w", err)
	}
	return combined, nil
}

var (
	dockerPrefixOnce sync.Once
	dockerPrefix     []string
	dockerPrefixErr  error
)

func dockerCmd(ctx context.Context, args ...string) (*exec.Cmd, error) {
	dockerPrefixOnce.Do(func() {
		if exec.CommandContext(context.Background(), "docker", "info").Run() == nil {
			dockerPrefix = []string{"docker"}
			return
		}
		if exec.CommandContext(context.Background(), "sudo", "-n", "docker", "info").Run() == nil {
			dockerPrefix = []string{"sudo", "-n", "docker"}
			return
		}
		dockerPrefixErr = fmt.Errorf("docker info failed for the current user and for sudo")
	})
	if dockerPrefixErr != nil {
		return nil, dockerPrefixErr
	}
	argv := append(append([]string{}, dockerPrefix[1:]...), args...)
	return exec.CommandContext(ctx, dockerPrefix[0], argv...), nil
}

func redact(s string) string {
	var b strings.Builder
	for _, line := range strings.Split(s, "\n") {
		if strings.Contains(strings.ToLower(line), "password") {
			b.WriteString("[redacted line mentioning a password]\n")
			continue
		}
		b.WriteString(line)
		b.WriteByte('\n')
	}
	return b.String()
}

func truncate(s string, n int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
