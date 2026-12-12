// Copyright (c) 2024 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package integration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v3"

	"github.com/jaegertracing/jaeger/internal/storage/integration"
)

func TestConfigsAreValid(t *testing.T) {
	// Ensure that we can parse the existing configs correctly.
	// This is faster to run than the full integration test.
	validateConfig(t, "../../config-elasticsearch.yaml", "elasticsearch")
	validateConfig(t, "../../config-elasticsearch-manual-rollover.yaml", "elasticsearch")
	validateConfig(t, "../../config-elasticsearch-auto-rollover.yaml", "elasticsearch")
	validateConfig(t, "../../config-opensearch.yaml", "opensearch")
	validateConfig(t, "../../config-opensearch-manual-rollover.yaml", "opensearch")
	validateConfig(t, "../../config-opensearch-auto-rollover.yaml", "opensearch")
	validateConfig(t, "../../config-remote-storage-backend.yaml", "memory")
}

func validateConfig(t *testing.T, configFile string, storage string) {
	createStorageCleanerConfig(t, configFile, storage)
}

func fakeEnv(m map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := m[key]
		return v, ok
	}
}

func TestBinaryEnv(t *testing.T) {
	t.Run("cover dir is mapped onto GOCOVERDIR for the child", func(t *testing.T) {
		s := &E2EStorageIntegration{}
		env := s.binaryEnv(fakeEnv(map[string]string{binaryCoverDirEnvVar: "/tmp/coverdir"}))
		assert.Contains(t, env, "GOCOVERDIR=/tmp/coverdir")
	})

	t.Run("GOCOVERDIR is absent when the cover dir is unset", func(t *testing.T) {
		// A binary built without -cover ignores GOCOVERDIR, but passing an empty
		// value would make it write counters into the working directory.
		s := &E2EStorageIntegration{}
		for _, v := range s.binaryEnv(fakeEnv(nil)) {
			assert.NotContains(t, v, "GOCOVERDIR")
		}
	})

	t.Run("declared PropagateEnvVars still work", func(t *testing.T) {
		s := &E2EStorageIntegration{PropagateEnvVars: []string{"SOME_E2E_VAR", "NOT_SET_VAR"}}
		env := s.binaryEnv(fakeEnv(map[string]string{"SOME_E2E_VAR": "value"}))
		assert.Contains(t, env, "SOME_E2E_VAR=value")
		for _, v := range env {
			assert.NotContains(t, v, "NOT_SET_VAR")
		}
	})

	t.Run("an empty cover dir is not propagated", func(t *testing.T) {
		// An empty GOCOVERDIR would make the binary write counters into its working
		// directory rather than nowhere.
		s := &E2EStorageIntegration{}
		for _, v := range s.binaryEnv(fakeEnv(map[string]string{binaryCoverDirEnvVar: ""})) {
			assert.NotContains(t, v, "GOCOVERDIR")
		}
	})

	t.Run("overrides are included", func(t *testing.T) {
		s := &E2EStorageIntegration{EnvVarOverrides: map[string]string{"FOO": "bar"}}
		env := s.binaryEnv(fakeEnv(nil))
		assert.Contains(t, env, "FOO=bar")
		assert.Contains(t, env, "OTEL_TRACES_SAMPLER=always_off")
	})

	t.Run("Elasticsearch credentials are propagated", func(t *testing.T) {
		s := &E2EStorageIntegration{}
		env := s.binaryEnv(fakeEnv(map[string]string{
			integration.ESUsernameEnvVar: "test-user",
			integration.ESPasswordEnvVar: "placeholder-password",
		}))
		assert.Contains(t, env, integration.ESUsernameEnvVar+"=test-user")
		assert.Contains(t, env, integration.ESPasswordEnvVar+"=placeholder-password")
	})
}

func TestAddElasticsearchCredentials(t *testing.T) {
	credentials := fakeEnv(map[string]string{
		integration.ESUsernameEnvVar: "test-user",
		integration.ESPasswordEnvVar: "placeholder-password",
	})
	wantAuth := map[string]any{
		"basic": map[string]any{
			"username": "${env:" + integration.ESUsernameEnvVar + "}",
			"password": "${env:" + integration.ESPasswordEnvVar + "}",
		},
	}
	readConfig := func(t *testing.T, path string) (string, map[string]any) {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		var config map[string]any
		require.NoError(t, yaml.Unmarshal(data, &config))
		return string(data), config
	}
	esBackend := func(config map[string]any, group, name string) map[string]any {
		backends := config["extensions"].(map[string]any)["jaeger_storage"].(map[string]any)[group].(map[string]any)
		return backends[name].(map[string]any)["elasticsearch"].(map[string]any)
	}

	t.Run("every Elasticsearch backend reads the credentials from the environment", func(t *testing.T) {
		out := addElasticsearchCredentials(t, "../../config-elasticsearch.yaml", credentials)
		require.NotEqual(t, "../../config-elasticsearch.yaml", out)
		raw, config := readConfig(t, out)
		assert.Equal(t, wantAuth, esBackend(config, "backends", "some_storage")["auth"])
		assert.Equal(t, wantAuth, esBackend(config, "backends", "another_storage")["auth"])
		assert.Equal(t, wantAuth, esBackend(config, "metric_backends", "some_storage")["auth"])
		assert.NotContains(t, raw, "placeholder-password")
		assert.NotContains(t, raw, "test-user")
	})

	t.Run("a backend that configures its own authentication is left alone", func(t *testing.T) {
		in := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(in, []byte(`
extensions:
  jaeger_storage:
    backends:
      some_storage:
        elasticsearch:
          auth:
            api_key:
              file_path: /path/to/key
`), 0o600))
		assert.Equal(t, in, addElasticsearchCredentials(t, in, credentials))
	})

	t.Run("a configuration without Elasticsearch is left alone", func(t *testing.T) {
		in := "../../config-opensearch.yaml"
		assert.Equal(t, in, addElasticsearchCredentials(t, in, credentials))
	})

	t.Run("nothing is added without a password", func(t *testing.T) {
		in := "../../config-elasticsearch.yaml"
		assert.Equal(t, in, addElasticsearchCredentials(t, in, fakeEnv(nil)))
		assert.Equal(t, in, addElasticsearchCredentials(t, in, fakeEnv(map[string]string{integration.ESPasswordEnvVar: ""})))
	})
}
