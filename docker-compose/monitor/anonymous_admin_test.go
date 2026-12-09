// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package monitor

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// mutationActions are organization-admin permissions Grafana 12.4.2 grants
// through the fixed roles in pkg/api/accesscontrol.go. An anonymous caller
// must not receive them.
var mutationActions = []string{
	"datasources:create",
	"datasources:write",
	"datasources:delete",
	"org.users:add",
	"org.users:read",
	"org.users:write",
	"org.users:remove",
	"orgs:write",
}

// TestMonitorGrafanaAnonymousCallerCannotAdminister starts Grafana the way
// docker-compose/monitor publishes it and checks the calls an unauthenticated
// client can make. It fails while that client is an organization admin.
func TestMonitorGrafanaAnonymousCallerCannotAdminister(t *testing.T) {
	root := moduleRoot(t)
	services := grafanaServices(t, root)
	if len(services) == 0 {
		t.Fatal("docker-compose/monitor does not start Grafana")
	}
	for _, svc := range services {
		t.Run(svc.id, func(t *testing.T) {
			assertGrafanaNotAnonymousAdmin(t, root, svc)
		})
	}
}

type grafanaService struct {
	id      string
	image   string
	version string
	env     []string
	ports   []any
}

func assertGrafanaNotAnonymousAdmin(t *testing.T, root string, svc grafanaService) {
	t.Helper()
	home := grafanaHome(t, svc.version)
	provisioning := stageProvisioning(t, root)
	catcher := newCatcher(t)
	base, stop := startGrafana(t, home, provisioning, svc.env)
	t.Cleanup(stop)

	client := &http.Client{Timeout: 10 * time.Second}
	permsStatus, perms := getPermissions(t, client, base)
	if permsStatus == http.StatusOK {
		for _, action := range mutationActions {
			if _, ok := perms[action]; ok {
				t.Errorf("unauthenticated caller has %s", action)
			}
		}
	} else if permsStatus != http.StatusUnauthorized && permsStatus != http.StatusForbidden {
		t.Errorf("permissions endpoint returned %d", permsStatus)
	}

	orgUsers := statusOf(t, client, http.MethodGet, base+"/api/org/users", nil)
	if orgUsers != http.StatusUnauthorized && orgUsers != http.StatusForbidden {
		t.Errorf("GET /api/org/users returned %d", orgUsers)
	}
	// Assigning Admin reaches the user lookup only after the org-role check passes.
	// A missing login must be rejected before that lookup.
	addUser := statusOf(t, client, http.MethodPost, base+"/api/org/users",
		[]byte(`{"loginOrEmail":"probe-user","role":"Admin"}`))
	if addUser != http.StatusUnauthorized && addUser != http.StatusForbidden {
		t.Errorf("POST /api/org/users returned %d", addUser)
	}

	datasourcesStatus, datasources := getDatasources(t, client, base)
	anonymousRead := datasourcesStatus == http.StatusOK
	if datasourcesStatus != http.StatusOK &&
		datasourcesStatus != http.StatusUnauthorized &&
		datasourcesStatus != http.StatusForbidden {
		t.Errorf("GET /api/datasources returned %d", datasourcesStatus)
	}

	dashStatus := statusOf(t, client, http.MethodGet, base+"/api/dashboards/uid/jaeger-v2", nil)
	if dashStatus == http.StatusOK {
		anonymousRead = true
	}
	if anonymousRead && dashStatus == http.StatusNotFound {
		t.Fatal("provisioned dashboard jaeger-v2 was not loaded")
	}

	promUID := ""
	promURL := ""
	for _, ds := range datasources {
		if ds.Name == "Prometheus" {
			promUID = ds.UID
			promURL = ds.URL
		}
	}
	if datasourcesStatus == http.StatusOK && promUID == "" {
		t.Fatal("provisioned Prometheus datasource was not loaded")
	}

	if promUID != "" {
		proxyStatus := statusOf(
			t, client, http.MethodGet,
			base+"/api/datasources/proxy/uid/"+promUID+"/api/v1/query?query=up", nil,
		)
		if proxyStatus != http.StatusUnauthorized && proxyStatus != http.StatusForbidden {
			anonymousRead = true
			if !publishedOnLoopbackOnly(svc.ports) {
				t.Errorf("GET provisioned Prometheus proxy returned %d", proxyStatus)
			}
		}
		putBody := []byte(`{"name":"Prometheus","type":"prometheus","access":"proxy","url":"` +
			catcher.URL + `"}`)
		putStatus := statusOf(
			t, client, http.MethodPut,
			base+"/api/datasources/uid/"+promUID, putBody,
		)
		if putStatus != http.StatusUnauthorized && putStatus != http.StatusForbidden {
			t.Errorf("PUT provisioned datasource returned %d", putStatus)
		}
		// A refused update must not leave the attacker URL in place for a later read.
		statusOf(t, client, http.MethodGet, base+"/api/datasources/uid/"+promUID+"/health", nil)
		afterPutStatus, afterPut := getDatasources(t, client, base)
		if afterPutStatus == http.StatusOK && !datasourceStill(afterPut, promUID, promURL) {
			t.Errorf("provisioned datasource %s no longer points at %s", promUID, promURL)
		}
		deleteStatus := statusOf(
			t, client, http.MethodDelete,
			base+"/api/datasources/uid/"+promUID, nil,
		)
		if deleteStatus != http.StatusUnauthorized && deleteStatus != http.StatusForbidden {
			t.Errorf("DELETE provisioned datasource returned %d", deleteStatus)
		}
		if deleteStatus == http.StatusUnauthorized || deleteStatus == http.StatusForbidden {
			afterDeleteStatus, afterDelete := getDatasources(t, client, base)
			if afterDeleteStatus == http.StatusOK && !datasourceStill(afterDelete, promUID, promURL) {
				t.Errorf("refused DELETE still removed datasource %s", promUID)
			}
		}
	}

	createBody := []byte(`{"name":"probe","type":"prometheus","access":"proxy","url":"` +
		catcher.URL + `"}`)
	createStatus, createResp := doJSON(
		t, client, http.MethodPost, base+"/api/datasources", createBody,
	)
	if createStatus != http.StatusUnauthorized && createStatus != http.StatusForbidden {
		t.Errorf("POST /api/datasources returned %d", createStatus)
	}
	if _, still := getDatasources(t, client, base); datasourceNamed(still, "probe") {
		t.Error("POST /api/datasources stored a datasource for an unauthenticated caller")
	}
	if uid := jsonString(createResp, "datasource", "uid"); uid != "" {
		statusOf(t, client, http.MethodGet, base+"/api/datasources/uid/"+uid+"/health", nil)
	}
	if hits := catcher.hits(); len(hits) != 0 {
		t.Errorf("Grafana requested the unauthenticated datasource URL: %v", hits)
	}

	if anonymousRead && !publishedOnLoopbackOnly(svc.ports) {
		t.Errorf("anonymous Grafana reads are published beyond loopback: %v", svc.ports)
	}
}

func datasourceStill(list []datasource, uid string, rawURL string) bool {
	for _, ds := range list {
		if ds.UID == uid && ds.URL == rawURL {
			return true
		}
	}
	return false
}

func datasourceNamed(list []datasource, name string) bool {
	for _, ds := range list {
		if ds.Name == name {
			return true
		}
	}
	return false
}

type datasource struct {
	Name string `json:"name"`
	UID  string `json:"uid"`
	URL  string `json:"url"`
}

func getDatasources(t *testing.T, client *http.Client, base string) (int, []datasource) {
	t.Helper()
	status, body := do(t, client, http.MethodGet, base+"/api/datasources", nil)
	if status != http.StatusOK {
		return status, nil
	}
	var list []datasource
	if err := json.Unmarshal(body, &list); err != nil {
		t.Fatalf("decode datasources: %v", err)
	}
	return status, list
}

func getPermissions(t *testing.T, client *http.Client, base string) (int, map[string]any) {
	t.Helper()
	status, body := do(t, client, http.MethodGet, base+"/api/access-control/user/permissions", nil)
	if status != http.StatusOK {
		return status, nil
	}
	var perms map[string]any
	if err := json.Unmarshal(body, &perms); err != nil {
		t.Fatalf("decode permissions: %v", err)
	}
	return status, perms
}

func statusOf(t *testing.T, client *http.Client, method string, rawURL string, body []byte) int {
	t.Helper()
	status, _ := do(t, client, method, rawURL, body)
	return status
}

func doJSON(t *testing.T, client *http.Client, method string, rawURL string, body []byte) (int, map[string]any) {
	t.Helper()
	status, raw := do(t, client, method, rawURL, body)
	if status != http.StatusOK {
		return status, nil
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode %s %s: %v", method, rawURL, err)
	}
	return status, decoded
}

func jsonString(obj map[string]any, keys ...string) string {
	var cur any = obj
	for _, key := range keys {
		next, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur = next[key]
	}
	text, ok := cur.(string)
	if !ok {
		return ""
	}
	return text
}

func do(t *testing.T, client *http.Client, method string, rawURL string, body []byte) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequest(method, rawURL, reader)
	if err != nil {
		t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	payload, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, payload
}

type catcher struct {
	*httptest.Server
	mu      sync.Mutex
	records []string
}

func newCatcher(t *testing.T) *catcher {
	t.Helper()
	c := &catcher{}
	c.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.mu.Lock()
		c.records = append(c.records, r.Method+" "+r.URL.RequestURI())
		c.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"success","data":{"resultType":"scalar","result":[1,"2"]}}`)
	}))
	t.Cleanup(c.Close)
	return c
}

func (c *catcher) hits() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]string, len(c.records))
	copy(out, c.records)
	return out
}

func startGrafana(t *testing.T, home string, provisioning string, composeEnv []string) (string, func()) {
	t.Helper()
	port := freePort(t)
	data := t.TempDir()
	logs := t.TempDir()
	env := withoutGF(os.Environ())
	env = append(env, composeEnv...)
	env = append(env,
		"GF_PATHS_DATA="+data,
		"GF_PATHS_LOGS="+logs,
		"GF_PATHS_PLUGINS="+t.TempDir(),
		"GF_PATHS_PROVISIONING="+provisioning,
		"GF_PATHS_PERMITTED_PROVISIONING_PATHS="+provisioning,
		// The harness listens on loopback. Host publication is checked from the compose ports.
		"GF_SERVER_HTTP_ADDR=127.0.0.1",
		fmt.Sprintf("GF_SERVER_HTTP_PORT=%d", port),
	)
	logFile, err := os.Create(filepath.Join(logs, "grafana.log"))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(
		ctx,
		filepath.Join(home, "bin", "grafana"),
		"server",
		"--homepath="+home,
		"--config="+filepath.Join(home, "conf", "defaults.ini"),
	)
	cmd.Env = env
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Start(); err != nil {
		cancel()
		logFile.Close()
		t.Fatal(err)
	}
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	waitReady(t, base, logFile)
	stop := func() {
		cancel()
		done := make(chan struct{})
		go func() {
			_ = cmd.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
		logFile.Close()
	}
	return base, stop
}

func waitReady(t *testing.T, base string, logFile *os.File) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		resp, err := http.Get(base + "/api/health")
		if err == nil {
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return
			}
		}
		time.Sleep(200 * time.Millisecond)
	}
	_, _ = logFile.Seek(0, io.SeekStart)
	tail, _ := io.ReadAll(logFile)
	t.Fatalf("Grafana did not become ready:\n%s", tail)
}

func freePort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()
	return port
}

func withoutGF(env []string) []string {
	out := make([]string, 0, len(env))
	for _, entry := range env {
		if strings.HasPrefix(entry, "GF_") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

func stageProvisioning(t *testing.T, root string) string {
	t.Helper()
	src := filepath.Join(root, "docker-compose", "monitor", "grafana", "provisioning")
	dst := t.TempDir()
	copyTree(t, src, dst)
	dashboard := filepath.Join(root, "monitoring", "jaeger-mixin", "dashboard-for-grafana.json")
	copyFile(t, dashboard, filepath.Join(dst, "dashboards", "jaeger.json"))
	// The shipped provider path is the image mount. Point the harness copy at the same files.
	provider := filepath.Join(dst, "dashboards", "default.yml")
	text, err := os.ReadFile(provider)
	if err != nil {
		t.Fatal(err)
	}
	replaced := strings.ReplaceAll(
		string(text),
		"/etc/grafana/provisioning/dashboards",
		filepath.Join(dst, "dashboards"),
	)
	if replaced == string(text) {
		t.Fatal("dashboard provider path was not rewritten for the harness")
	}
	if err := os.WriteFile(provider, []byte(replaced), 0o600); err != nil {
		t.Fatal(err)
	}
	return dst
}

func copyTree(t *testing.T, src string, dst string) {
	t.Helper()
	err := filepath.Walk(src, func(path string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if info.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		copyFile(t, path, target)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func copyFile(t *testing.T, src string, dst string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		t.Fatal(err)
	}
	in, err := os.Open(src)
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		t.Fatal(err)
	}
}

func grafanaServices(t *testing.T, root string) []grafanaService {
	t.Helper()
	dir := filepath.Join(root, "docker-compose", "monitor")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var services []grafanaService
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || (!strings.HasSuffix(name, ".yml") && !strings.HasSuffix(name, ".yaml")) {
			continue
		}
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var doc map[string]any
		if err := yaml.Unmarshal(body, &doc); err != nil {
			t.Fatal(err)
		}
		rawServices, _ := doc["services"].(map[string]any)
		for serviceName, raw := range rawServices {
			fields, _ := raw.(map[string]any)
			image, _ := fields["image"].(string)
			if !strings.Contains(image, "grafana/grafana") {
				continue
			}
			services = append(services, grafanaService{
				id:      name + "/" + serviceName,
				image:   image,
				version: imageVersion(image),
				env:     stringList(fields["environment"]),
				ports:   anyList(fields["ports"]),
			})
		}
	}
	return services
}

func imageVersion(image string) string {
	image = strings.Split(image, "@")[0]
	slash := strings.LastIndex(image, "/")
	colon := strings.LastIndex(image, ":")
	if colon < 0 || colon < slash {
		return ""
	}
	return image[colon+1:]
}

func stringList(raw any) []string {
	switch values := raw.(type) {
	case []any:
		out := make([]string, 0, len(values))
		for _, value := range values {
			text, ok := value.(string)
			if ok {
				out = append(out, text)
			}
		}
		return out
	case map[string]any:
		out := make([]string, 0, len(values))
		for key, value := range values {
			out = append(out, fmt.Sprint(key, "=", value))
		}
		return out
	default:
		return nil
	}
}

func anyList(raw any) []any {
	values, ok := raw.([]any)
	if !ok {
		return nil
	}
	return values
}

// publishedOnLoopbackOnly reports whether every published port binds a loopback
// address. Compose's short syntax binds all interfaces when the host IP is omitted
// (compose-spec spec.md, "ports", short syntax).
func publishedOnLoopbackOnly(ports []any) bool {
	if len(ports) == 0 {
		return true
	}
	for _, port := range ports {
		switch value := port.(type) {
		case string:
			if !shortSyntaxLoopback(value) {
				return false
			}
		case map[string]any:
			host, _ := value["host_ip"].(string)
			if host != "127.0.0.1" && host != "::1" {
				return false
			}
		default:
			return false
		}
	}
	return true
}

func shortSyntaxLoopback(spec string) bool {
	spec = strings.Split(spec, "/")[0]
	switch {
	case strings.HasPrefix(spec, "127.0.0.1:"):
		return strings.Count(spec, ":") >= 2
	case strings.HasPrefix(spec, "[::1]:"):
		return strings.Count(spec, ":") >= 2
	case strings.HasPrefix(spec, "::1:"):
		return true
	default:
		return false
	}
}

func grafanaHome(t *testing.T, version string) string {
	t.Helper()
	if version == "" {
		t.Fatal("grafana image has no version tag")
	}
	arch := runtime.GOARCH
	if runtime.GOOS != "linux" || (arch != "amd64" && arch != "arm64") {
		t.Fatalf("Grafana %s harness supports linux/amd64 and linux/arm64", version)
	}
	home := filepath.Join(os.TempDir(), "jaeger-monitor-grafana-"+version+"-linux-"+arch)
	if got := grafanaVersion(home); got == version {
		return home
	}
	url := fmt.Sprintf(
		"https://dl.grafana.com/oss/release/grafana-%s.linux-%s.tar.gz",
		version, arch,
	)
	resp, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("download %s: %s", url, resp.Status)
	}
	extractGrafana(t, resp.Body, home)
	if got := grafanaVersion(home); got != version {
		t.Fatalf("extracted Grafana version %q, compose image is %s", got, version)
	}
	return home
}

func grafanaVersion(home string) string {
	text, err := os.ReadFile(filepath.Join(home, "VERSION"))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(text))
}

func extractGrafana(t *testing.T, r io.Reader, dest string) {
	t.Helper()
	if err := os.RemoveAll(dest); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(r)
	if err != nil {
		t.Fatal(err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		name := hdr.Name
		if idx := strings.IndexByte(name, '/'); idx >= 0 {
			name = name[idx+1:]
		}
		if name == "" {
			continue
		}
		target := filepath.Join(dest, name)
		if !strings.HasPrefix(target, dest+string(os.PathSeparator)) && target != dest {
			t.Fatalf("tarball path escapes destination: %s", hdr.Name)
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o700); err != nil {
				t.Fatal(err)
			}
		case tar.TypeReg:
			if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
				t.Fatal(err)
			}
			mode := os.FileMode(hdr.Mode) & 0o755
			if mode == 0 {
				mode = 0o644
			}
			out, err := os.OpenFile(target, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, mode)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.Copy(out, tr); err != nil {
				out.Close()
				t.Fatal(err)
			}
			out.Close()
		}
	}
}

func moduleRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("cannot locate test file")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", ".."))
}
