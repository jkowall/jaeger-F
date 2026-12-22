// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package storageconfig

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/collector/confmap"
	"go.opentelemetry.io/collector/pdata/pcommon"
	"go.opentelemetry.io/collector/pdata/ptrace"

	"github.com/jaegertracing/jaeger/internal/jconfmap"
	"github.com/jaegertracing/jaeger/internal/jptrace"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger"
	"github.com/jaegertracing/jaeger/internal/telemetry"
	"github.com/jaegertracing/jaeger/internal/tenancy"
)

// TestPublishedBadgerDirectoriesRejectAPlantedPath loads the Badger directories
// from the jaeger and remote-storage examples and from the remote-storage
// guide, then plants each directory as another local user before the storage
// factory opens it.
func TestPublishedBadgerDirectoriesRejectAPlantedPath(t *testing.T) {
	repo := repoRoot(t)
	configs := []publishedBadgerConfig{
		loadJaegerBadgerConfig(t, filepath.Join(repo, "cmd", "jaeger", "config-badger.yaml")),
		loadRemoteStorageBadgerConfig(t, filepath.Join(repo, "cmd", "remote-storage", "config-badger.yaml")),
	}
	readme := filepath.Join(repo, "cmd", "remote-storage", "README.md")
	configs = append(configs, badgerConfigsFromREADME(t, readme)...)

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			for _, backend := range cfg.backends {
				t.Run(backend.name, func(t *testing.T) {
					exercisePublishedBackend(t, backend)
				})
			}
		})
	}
}

type publishedBadgerConfig struct {
	name     string
	backends []publishedBackend
}

type publishedBackend struct {
	name      string
	keys      string
	values    string
	ephemeral bool
}

func exercisePublishedBackend(t *testing.T, backend publishedBackend) {
	t.Helper()
	keysPlanted := plantConfiguredDirectory(t, backend.keys)
	valuesPlanted := keysPlanted
	if filepath.Clean(backend.values) != filepath.Clean(backend.keys) {
		valuesPlanted = plantConfiguredDirectory(t, backend.values)
	}
	if !keysPlanted || !valuesPlanted {
		// A local user could not create the configured directory. The published
		// path is not one that user can plant.
		return
	}

	cfg := badger.DefaultConfig()
	cfg.Ephemeral = backend.ephemeral
	cfg.SyncWrites = true
	cfg.Directories.Keys = backend.keys
	cfg.Directories.Values = backend.values
	factory, err := CreateTraceStorageFactory(
		context.Background(),
		backend.name,
		TraceBackend{Badger: cfg},
		telemetry.NoopSettings(),
		nil,
		tenancy.Options{},
	)
	if err != nil {
		assertNoFilesCreatedByUs(t, backend.keys, backend.values)
		return
	}
	closed := false
	t.Cleanup(func() {
		if closed {
			return
		}
		if closer, ok := factory.(io.Closer); ok {
			_ = closer.Close()
		}
	})
	if backend.ephemeral {
		assertNoFilesCreatedByUs(t, backend.keys, backend.values)
		return
	}

	marker := fmt.Sprintf("jaeger-badger-span-marker-%d-%d", os.Getpid(), time.Now().UnixNano())
	writer, err := factory.CreateTraceWriter()
	require.NoError(t, err)
	require.NoError(t, writer.WriteTraces(context.Background(), traceWithMarker(marker)))
	if closer, ok := factory.(io.Closer); ok {
		require.NoError(t, closer.Close())
		closed = true
	}

	assertOtherUserCannotReadOrReplace(t, []string{backend.keys, backend.values}, marker)
}

func loadJaegerBadgerConfig(t *testing.T, path string) publishedBadgerConfig {
	t.Helper()
	conf := resolveFile(t, path)
	sub, err := conf.Sub("extensions::jaeger_storage")
	require.NoError(t, err)
	var cfg Config
	require.NoError(t, sub.Unmarshal(&cfg))
	return publishedBadgerConfig{
		name:     "cmd/jaeger/config-badger.yaml",
		backends: badgerBackends(t, cfg),
	}
}

func loadRemoteStorageBadgerConfig(t *testing.T, path string) publishedBadgerConfig {
	t.Helper()
	conf := resolveFile(t, path)
	sub, err := conf.Sub("storage")
	require.NoError(t, err)
	var cfg Config
	require.NoError(t, sub.Unmarshal(&cfg))
	return publishedBadgerConfig{
		name:     "cmd/remote-storage/config-badger.yaml",
		backends: badgerBackends(t, cfg),
	}
}

func badgerBackends(t *testing.T, cfg Config) []publishedBackend {
	t.Helper()
	var backends []publishedBackend
	for name, backend := range cfg.TraceBackends {
		require.NotNil(t, backend.Badger, "backend %s is not badger", name)
		backends = append(backends, publishedBackend{
			name:      name,
			keys:      backend.Badger.Directories.Keys,
			values:    backend.Badger.Directories.Values,
			ephemeral: backend.Badger.Ephemeral,
		})
	}
	require.NotEmpty(t, backends)
	return backends
}

func badgerConfigsFromREADME(t *testing.T, path string) []publishedBadgerConfig {
	t.Helper()
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	text := string(body)
	require.Contains(t, text, "--config-file config-badger.yaml",
		"remote-storage guide no longer points the Badger command at config-badger.yaml")

	var configs []publishedBadgerConfig
	for _, block := range fencedYAML(text) {
		if !strings.Contains(block, "badger:") || !strings.Contains(block, "ephemeral:") {
			continue
		}
		keys := yamlScalar(block, "keys")
		values := yamlScalar(block, "values")
		ephemeral := yamlScalar(block, "ephemeral")
		if keys == "" || values == "" || ephemeral == "" {
			continue
		}
		configs = append(configs, publishedBadgerConfig{
			name: "cmd/remote-storage/README.md",
			backends: []publishedBackend{{
				name:      "readme",
				keys:      keys,
				values:    values,
				ephemeral: ephemeral == "true",
			}},
		})
	}
	require.NotEmpty(t, configs, "remote-storage guide has no Badger directory example")
	return configs
}

func fencedYAML(text string) []string {
	var blocks []string
	rest := text
	for {
		start := strings.Index(rest, "```yaml")
		if start < 0 {
			return blocks
		}
		rest = rest[start+len("```yaml"):]
		end := strings.Index(rest, "```")
		if end < 0 {
			return blocks
		}
		blocks = append(blocks, rest[:end])
		rest = rest[end+3:]
	}
}

var yamlScalarPattern = regexp.MustCompile(`(?m)^[ \t]*([A-Za-z0-9_]+):[ \t]*([^#\n]*)$`)

func yamlScalar(block, key string) string {
	for _, match := range yamlScalarPattern.FindAllStringSubmatch(block, -1) {
		if match[1] == key {
			return strings.Trim(strings.TrimSpace(match[2]), `"'`)
		}
	}
	return ""
}

func resolveFile(t *testing.T, path string) *confmap.Conf {
	t.Helper()
	settings := jconfmap.ResolverSettings()
	settings.URIs = []string{"file:" + path}
	resolver, err := confmap.NewResolver(settings)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, resolver.Shutdown(context.Background()))
	})
	conf, err := resolver.Resolve(context.Background())
	require.NoError(t, err)
	return conf
}

func traceWithMarker(marker string) ptrace.Traces {
	td := ptrace.NewTraces()
	resource := td.ResourceSpans().AppendEmpty()
	resource.Resource().Attributes().PutStr("service.name", "badger-permissions")
	span := resource.ScopeSpans().AppendEmpty().Spans().AppendEmpty()
	span.SetName("planted-dir")
	span.SetTraceID(pcommon.TraceID([16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16}))
	span.SetSpanID(pcommon.SpanID([8]byte{1, 2, 3, 4, 5, 6, 7, 8}))
	// Warnings are kept out of Badger's index keys and ride in the span value.
	// Longer than Badger's 1 MiB value threshold, so the bytes go to the value log.
	jptrace.AddWarnings(span, marker+strings.Repeat("v", 1<<20))
	return td
}

func plantConfiguredDirectory(t *testing.T, path string) bool {
	t.Helper()
	path = filepath.Clean(path)
	if path == "" || path == "/" || path == "." {
		t.Fatalf("published Badger directory %q is not a usable path", path)
	}
	if strings.HasPrefix(path, "/tmp/") {
		removeAsRoot(path)
	}
	code, out := runAsOtherUserStatus("mkdir", "-p", "-m", "0777", path)
	if code != 0 {
		t.Logf("another local user cannot create %s: %s", path, out)
		return false
	}
	// mkdir -p also creates parents under /tmp. Remove that whole tree.
	root := path
	for filepath.Dir(root) != "/tmp" && filepath.Dir(root) != root {
		root = filepath.Dir(root)
	}
	t.Cleanup(func() { removeAsRoot(root) })
	info, err := os.Lstat(path)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	if uint32(os.Getuid()) == stat.Uid {
		removeAsRoot(path)
		t.Logf("created %s as the Jaeger user; a different local user did not own it", path)
		return false
	}
	return true
}

func assertOtherUserCannotReadOrReplace(t *testing.T, dirs []string, marker string) {
	t.Helper()
	seen := map[string]struct{}{}
	var markerFiles []string
	for _, dir := range dirs {
		dir = filepath.Clean(dir)
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil || entry.IsDir() {
				return nil
			}
			body, rerr := os.ReadFile(path)
			if rerr == nil && bytes.Contains(body, []byte(marker)) {
				markerFiles = append(markerFiles, path)
			}
			return nil
		})
		require.NoError(t, err)
	}
	require.NotEmpty(t, markerFiles, "span bytes were not stored in %v", dirs)

	for _, path := range markerFiles {
		code, out := runAsOtherUserStatus("grep", "-a", "-F", "-q", "--", marker, path)
		info, err := os.Lstat(path)
		require.NoError(t, err)
		require.NotZero(t, code, "another local user read span bytes from %s mode=%o: %s", path, info.Mode().Perm(), out)
		code, out = runAsOtherUserStatus("rm", "-f", "--", path)
		require.NotZero(t, code, "another local user deleted %s mode=%o: %s", path, info.Mode().Perm(), out)
		_, statErr := os.Lstat(path)
		require.NoError(t, statErr, "database file %s is gone", path)
	}
	for dir := range seen {
		planted := filepath.Join(dir, "attacker-replace")
		code, out := runAsOtherUserStatus("touch", planted)
		require.NotZero(t, code, "another local user created %s: %s", planted, out)
	}
}

func assertNoFilesCreatedByUs(t *testing.T, dirs ...string) {
	t.Helper()
	seen := map[string]struct{}{}
	for _, dir := range dirs {
		dir = filepath.Clean(dir)
		if _, ok := seen[dir]; ok {
			continue
		}
		seen[dir] = struct{}{}
		err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil || path == dir {
				return nil
			}
			info, infoErr := entry.Info()
			require.NoError(t, infoErr)
			stat, ok := info.Sys().(*syscall.Stat_t)
			require.True(t, ok)
			require.NotEqual(t, uint32(os.Getuid()), stat.Uid, "storage created %s before refusing the directory", path)
			return nil
		})
		require.NoError(t, err)
	}
}

func runAsOtherUserStatus(args ...string) (int, string) {
	cmd := otherUserCommand(args...)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0, string(out)
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), string(out)
	}
	return -1, err.Error() + "\n" + string(out)
}

func otherUserCommand(args ...string) *exec.Cmd {
	if os.Getuid() == 0 {
		return exec.Command("runuser", append([]string{"-u", "nobody", "--"}, args...)...)
	}
	return exec.Command("sudo", append([]string{"-n", "-u", "nobody", "--"}, args...)...)
}

func removeAsRoot(path string) {
	if path == "" || path == "/" || !strings.HasPrefix(filepath.Clean(path), "/tmp/") {
		return
	}
	if os.Getuid() == 0 {
		_ = os.RemoveAll(path)
		return
	}
	_ = exec.Command("sudo", "-n", "rm", "-rf", "--", path).Run()
}

func repoRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	require.NoError(t, err)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		require.NotEqual(t, dir, parent)
		dir = parent
	}
}
