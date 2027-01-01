// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/config"
	"github.com/jaegertracing/jaeger/internal/storage/elasticsearch/esclient"
)

// Storage passwords are secrets. These tests use an obvious placeholder, never a real credential.
const (
	placeholderUser     = "placeholder-user"
	placeholderPassword = "placeholder-storage-password"
)

// TestCommandLinePasswordIsNotTheBasicAuthSecret covers the index-deletion
// client built by NewESClient, which main uses for both the index list and
// DeleteIndices. The es.password flag value must not become that basic-auth
// secret: the flag value is part of the process command line.
func TestCommandLinePasswordIsNotTheBasicAuthSecret(t *testing.T) {
	header := deleteAuthorization(t, []string{
		"--es.username=" + placeholderUser,
		"--es.password=" + placeholderPassword,
	}, nil)
	require.NotEqual(t, basicHeader(placeholderUser, placeholderPassword), header)
}

// TestPasswordFileIsTheBasicAuthSecretForIndexDeletion requires the secret to
// be read from a file named by --es.password-file, matching --es.token-file
// and --es.api-key-file. A trailing newline is not part of the secret.
func TestPasswordFileIsTheBasicAuthSecretForIndexDeletion(t *testing.T) {
	header := deleteAuthorization(t, []string{
		"--es.username=" + placeholderUser,
		"--es.password-file=" + writePasswordFile(t),
	}, nil)
	require.Equal(t, basicHeader(placeholderUser, placeholderPassword), header)
}

// TestPasswordFileRejectsASecondAuthMethod keeps the one-method rule when the
// password is supplied from a file.
func TestPasswordFileRejectsASecondAuthMethod(t *testing.T) {
	clearAuthEnv(t)
	v := viper.New()
	cfg := &Config{}
	command := &cobra.Command{}
	config.AddFlags(v, command, cfg.AddFlags)
	require.NoError(t, command.ParseFlags([]string{
		"--es.username=" + placeholderUser,
		"--es.password-file=" + writePasswordFile(t),
		"--es.token-file=" + writePasswordFile(t),
	}))
	err := cfg.InitFromViper(v)
	require.ErrorContains(t, err, "only one of")
}

// TestServerURLUserinfoIsNotTheBasicAuthSecret covers a storage password
// embedded in the server URL positional argument. The transport copies URL
// userinfo into the Authorization header, and that argument is on the process
// command line.
func TestServerURLUserinfoIsNotTheBasicAuthSecret(t *testing.T) {
	header := deleteAuthorization(t, nil, userinfoEndpoint)
	require.NotEqual(t, basicHeader(placeholderUser, placeholderPassword), header)
}

func userinfoEndpoint(t *testing.T, serverURL string) string {
	t.Helper()
	u, err := url.Parse(serverURL)
	require.NoError(t, err)
	u.User = url.UserPassword(placeholderUser, placeholderPassword)
	return u.String()
}

func deleteAuthorization(t *testing.T, args []string, endpoint func(*testing.T, string) string) string {
	t.Helper()
	clearAuthEnv(t)

	var mu sync.Mutex
	var got string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete {
			mu.Lock()
			got = r.Header.Get("Authorization")
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if r.URL.Path == "/" {
			w.Write([]byte(`{"version":{"number":"8.0.0"},"tagline":"You Know, for Search"}`))
			return
		}
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(server.Close)

	v := viper.New()
	cfg := &Config{}
	command := &cobra.Command{}
	config.AddFlags(v, command, cfg.AddFlags)
	if err := command.ParseFlags(args); err != nil {
		return ""
	}
	if err := cfg.InitFromViper(v); err != nil {
		return ""
	}
	rawURL := server.URL
	if endpoint != nil {
		rawURL = endpoint(t, server.URL)
	}
	client, err := NewESClient(t.Context(), rawURL, cfg, zap.NewNop())
	if err != nil {
		return ""
	}
	t.Cleanup(func() { _ = client.Close() })

	idx := esclient.IndicesClient{Client: client, IgnoreUnavailableIndex: true}
	_ = idx.DeleteIndices(t.Context(), []esclient.Index{{Index: "jaeger-span-2000-01-01"}})
	mu.Lock()
	defer mu.Unlock()
	return got
}

func writePasswordFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "storage-password")
	require.NoError(t, os.WriteFile(path, []byte(placeholderPassword+"\n"), 0o600))
	return path
}

func basicHeader(user, password string) string {
	return "Basic " + base64.StdEncoding.EncodeToString([]byte(user+":"+password))
}

func clearAuthEnv(t *testing.T) {
	t.Helper()
	for _, key := range []string{
		"ES_PASSWORD",
		"ES_USERNAME",
		"ES_PASSWORD_FILE",
		"ES_TOKEN_FILE",
		"ES_API_KEY_FILE",
	} {
		t.Setenv(key, "")
	}
}
