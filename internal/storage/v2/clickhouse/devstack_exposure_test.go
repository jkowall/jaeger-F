// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package clickhouse

import (
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"
)

// These stacks are the ones that start ClickHouse for local development and the
// monitoring demo. The HTTP and native ports are the ones the server listens on.
const (
	clickHouseHTTPPort   = 8123
	clickHouseNativePort = 9000
)

// An uncommitted reference is a Compose/YAML interpolation of a single
// environment variable with no default. A literal, or a default baked into
// the interpolation, is a credential committed with the stack.
var uncommittedReference = regexp.MustCompile(`^\$\{[A-Za-z_][A-Za-z0-9_]*\}$`)

func TestClickHouseDevelopmentStacksDoNotShipCommittedCredentials(t *testing.T) {
	t.Parallel()
	root := repoRoot(t)

	composeFiles := []string{
		"docker-compose/clickhouse/docker-compose-lts-august.yml",
		"docker-compose/clickhouse/docker-compose-lts-march.yml",
		"docker-compose/monitor/docker-compose-clickhouse.yml",
	}
	for _, rel := range composeFiles {
		t.Run(rel, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(root, rel)
			doc := readYAML(t, path)
			assertNoCommittedClickHousePassword(t, rel, doc)
			assertClickHousePortsAreNotPublished(t, rel, doc)
			assertMountedFilesDoNotCommitAPassword(t, root, rel, doc)
		})
	}

	// Client configuration used with those stacks. A literal here is the same
	// committed credential the server is configured with.
	clientFiles := []string{
		"cmd/jaeger/config-clickhouse.yaml",
		"cmd/jaeger/config-spm-clickhouse.yaml",
	}
	for _, rel := range clientFiles {
		t.Run(rel, func(t *testing.T) {
			t.Parallel()
			doc := readYAML(t, filepath.Join(root, rel))
			assertNoLiteralPasswordScalars(t, rel, doc)
		})
	}
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	require.True(t, ok)
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", "..", ".."))
}

func readYAML(t *testing.T, path string) *yaml.Node {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	var doc yaml.Node
	require.NoError(t, yaml.Unmarshal(raw, &doc))
	return &doc
}

func assertNoCommittedClickHousePassword(t *testing.T, rel string, doc *yaml.Node) {
	t.Helper()
	walkMappings(doc, func(key string, value *yaml.Node) {
		if key != "CLICKHOUSE_PASSWORD" {
			return
		}
		if value.Kind != yaml.ScalarNode {
			t.Errorf("%s: CLICKHOUSE_PASSWORD must be a scalar reference to an uncommitted secret", rel)
			return
		}
		if !isUncommittedSecret(value.Value) {
			t.Errorf("%s: CLICKHOUSE_PASSWORD is a committed literal; take it from an uncommitted secret", rel)
		}
	})
	// A mapping-form environment entry is a key of its own, handled above.
	// A list-form entry is a single "KEY=value" scalar and does not appear as a mapping key.
	walkScalars(doc, func(value string) {
		const prefix = "CLICKHOUSE_PASSWORD="
		if !strings.HasPrefix(value, prefix) {
			return
		}
		if !isUncommittedSecret(strings.TrimPrefix(value, prefix)) {
			t.Errorf("%s: CLICKHOUSE_PASSWORD is a committed literal; take it from an uncommitted secret", rel)
		}
	})
}

func assertNoLiteralPasswordScalars(t *testing.T, rel string, doc *yaml.Node) {
	t.Helper()
	walkMappings(doc, func(key string, value *yaml.Node) {
		if key != "password" || value.Kind != yaml.ScalarNode {
			return
		}
		if !isUncommittedSecret(value.Value) {
			t.Errorf("%s: password is a committed literal; take it from an uncommitted secret", rel)
		}
	})
}

func assertClickHousePortsAreNotPublished(t *testing.T, rel string, doc *yaml.Node) {
	t.Helper()
	service := mappingValue(t, clickHouseService(t, doc), "ports")
	if service == nil {
		return
	}
	if service.Kind != yaml.SequenceNode {
		t.Errorf("%s: ports must be a sequence", rel)
		return
	}
	for _, item := range service.Content {
		for _, port := range publishedContainerPorts(item) {
			if port == clickHouseHTTPPort || port == clickHouseNativePort {
				t.Errorf("%s: publishes ClickHouse port %d on the host", rel, port)
			}
		}
	}
}

func assertMountedFilesDoNotCommitAPassword(t *testing.T, root, rel string, doc *yaml.Node) {
	t.Helper()
	volumes := mappingValue(t, clickHouseService(t, doc), "volumes")
	if volumes == nil || volumes.Kind != yaml.SequenceNode {
		return
	}
	for _, item := range volumes.Content {
		source := volumeSource(item)
		if source == "" || filepath.IsAbs(source) {
			continue
		}
		// Compose resolves a relative source against the compose file's directory.
		mounted := filepath.Join(root, filepath.Dir(rel), source)
		raw, err := os.ReadFile(mounted)
		if err != nil {
			continue
		}
		if committedPasswordElement(string(raw)) {
			t.Errorf("%s: mounted file %s commits a ClickHouse password element", rel, source)
		}
	}
}

func clickHouseService(t *testing.T, doc *yaml.Node) *yaml.Node {
	t.Helper()
	services := mappingValue(t, documentRoot(doc), "services")
	if services == nil {
		t.Fatal("compose file has no services")
	}
	service := mappingValue(t, services, "clickhouse")
	if service == nil {
		t.Fatal("compose file has no clickhouse service")
	}
	return service
}

func publishedContainerPorts(item *yaml.Node) []int {
	switch item.Kind {
	case yaml.ScalarNode:
		return []int{containerPort(item.Value)}
	case yaml.MappingNode:
		target := mappingValue(nil, item, "target")
		if target == nil || target.Kind != yaml.ScalarNode {
			return nil
		}
		port, err := strconv.Atoi(target.Value)
		if err != nil {
			return nil
		}
		return []int{port}
	default:
		return nil
	}
}

// containerPort returns the container port from a Compose short port string.
// The last colon-separated field is the container port, with an optional protocol.
// A value that is not a port mapping returns 0.
func containerPort(spec string) int {
	spec = strings.TrimSpace(spec)
	if spec == "" {
		return 0
	}
	field := spec
	if idx := strings.LastIndex(spec, ":"); idx >= 0 {
		field = spec[idx+1:]
	}
	field = strings.SplitN(field, "/", 2)[0]
	port, err := strconv.Atoi(field)
	if err != nil {
		return 0
	}
	return port
}

func volumeSource(item *yaml.Node) string {
	switch item.Kind {
	case yaml.ScalarNode:
		parts := strings.Split(item.Value, ":")
		if len(parts) < 2 {
			return ""
		}
		return parts[0]
	case yaml.MappingNode:
		source := mappingValue(nil, item, "source")
		if source == nil || source.Kind != yaml.ScalarNode {
			return ""
		}
		return source.Value
	default:
		return ""
	}
}

func committedPasswordElement(content string) bool {
	const open = "<password>"
	const closeTag = "</password>"
	for {
		start := strings.Index(content, open)
		if start < 0 {
			return false
		}
		rest := content[start+len(open):]
		end := strings.Index(rest, closeTag)
		if end < 0 {
			return false
		}
		if !isUncommittedSecret(strings.TrimSpace(rest[:end])) {
			return true
		}
		content = rest[end+len(closeTag):]
	}
}

func isUncommittedSecret(value string) bool {
	value = strings.TrimSpace(value)
	return value == "" || uncommittedReference.MatchString(value)
}

func documentRoot(doc *yaml.Node) *yaml.Node {
	if doc != nil && doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
		return doc.Content[0]
	}
	return doc
}

func mappingValue(t *testing.T, node *yaml.Node, key string) *yaml.Node {
	if t != nil {
		t.Helper()
	}
	node = documentRoot(node)
	if node == nil || node.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(node.Content); i += 2 {
		if node.Content[i].Value == key {
			return node.Content[i+1]
		}
	}
	return nil
}

func walkMappings(node *yaml.Node, visit func(key string, value *yaml.Node)) {
	if node == nil {
		return
	}
	if node.Kind == yaml.DocumentNode {
		for _, child := range node.Content {
			walkMappings(child, visit)
		}
		return
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			visit(node.Content[i].Value, node.Content[i+1])
			walkMappings(node.Content[i+1], visit)
		}
		return
	}
	for _, child := range node.Content {
		walkMappings(child, visit)
	}
}

func walkScalars(node *yaml.Node, visit func(value string)) {
	if node == nil {
		return
	}
	if node.Kind == yaml.ScalarNode {
		visit(node.Value)
		return
	}
	for _, child := range node.Content {
		walkScalars(child, visit)
	}
}
