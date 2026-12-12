// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// Storage passwords are secrets. These tests use an obvious placeholder, never a real credential.
const (
	placeholderUser     = "placeholder-user"
	placeholderPassword = "placeholder-storage-password"
)

// TestRunningCleanerRejectsCommandLinePassword starts the index-cleaner binary
// the way an operator passes es.password and checks that this flag value is not
// the basic-auth secret. While that process is up, the command line is
// world-readable; other local users can read a secret placed there.
func TestRunningCleanerRejectsCommandLinePassword(t *testing.T) {
	proc := startCleaner(t, []string{
		"--es.username=" + placeholderUser,
		"--es.password=" + placeholderPassword,
		"7",
	}, false)
	select {
	case <-proc.first:
		own := proc.commandLine(t)
		other, otherErr := readAsOtherUser(t, proc.cmdlinePath())
		require.NotContains(t, nulToSpace(own), placeholderPassword,
			"mode=%o otherLocalUserReadSecret=%t authIsBasicSecret=%t",
			proc.cmdlineMode(t),
			otherErr == nil && bytes.Contains(other, []byte(placeholderPassword)),
			proc.auth() == basicHeader(placeholderUser, placeholderPassword),
		)
		require.NotEqual(t, basicHeader(placeholderUser, placeholderPassword), proc.auth())
	case <-proc.exited:
		return
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the cleaner to authenticate or exit")
	}
}

// TestRunningCleanerPasswordFileStaysOffCommandLine is the supported path:
// --es.password-file names a mode-limited file, the file contents authenticate
// index deletion, and another local user who can read the command line cannot
// learn the secret from it.
func TestRunningCleanerPasswordFileStaysOffCommandLine(t *testing.T) {
	passwordFile := writePasswordFile(t)
	proc := startCleaner(t, []string{
		"--es.username=" + placeholderUser,
		"--es.password-file=" + passwordFile,
		"7",
	}, false)
	select {
	case <-proc.first:
	case <-proc.exited:
		t.Fatal("cleaner exited before authenticating; --es.password-file is not the credential source")
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the cleaner to authenticate")
	}

	want := basicHeader(placeholderUser, placeholderPassword)
	require.Equal(t, want, proc.auth())
	assertSecretHiddenFromOtherUsers(t, proc, passwordFile)

	proc.release()
	select {
	case <-proc.deleted:
	case <-proc.exited:
		t.Fatal("cleaner exited before it deleted an index")
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for index deletion")
	}
	require.Equal(t, want, proc.deleteAuth(), "index deletion did not use the password file")
}

// TestRunningCleanerRejectsPasswordInServerURL starts the cleaner with the
// storage password in the server URL userinfo. That argument is on the process
// command line, and the client copies it into the basic-auth header.
func TestRunningCleanerRejectsPasswordInServerURL(t *testing.T) {
	proc := startCleaner(t, []string{"7"}, true)
	select {
	case <-proc.first:
		own := proc.commandLine(t)
		other, otherErr := readAsOtherUser(t, proc.cmdlinePath())
		require.NotContains(t, nulToSpace(own), placeholderPassword,
			"mode=%o otherLocalUserReadSecret=%t authIsBasicSecret=%t",
			proc.cmdlineMode(t),
			otherErr == nil && bytes.Contains(other, []byte(placeholderPassword)),
			proc.auth() == basicHeader(placeholderUser, placeholderPassword),
		)
		require.NotEqual(t, basicHeader(placeholderUser, placeholderPassword), proc.auth())
	case <-proc.exited:
		return
	case <-time.After(20 * time.Second):
		t.Fatal("timed out waiting for the cleaner to authenticate or exit")
	}
}

func assertSecretHiddenFromOtherUsers(t *testing.T, proc *cleanerProc, passwordFile string) {
	t.Helper()
	mode := proc.cmdlineMode(t)
	require.NotZero(t, mode&0o004, "process command line is not world-readable")

	own := nulToSpace(proc.commandLine(t))
	require.NotContains(t, own, placeholderPassword)
	require.Contains(t, own, "es.password-file")

	info, err := os.Stat(passwordFile)
	require.NoError(t, err)
	require.Zero(t, info.Mode().Perm()&0o077, "password file is readable by group or other")

	other, err := readAsOtherUser(t, proc.cmdlinePath())
	if errors.Is(err, errNoOtherUser) {
		return
	}
	require.NoError(t, err)
	require.NotContains(t, nulToSpace(other), placeholderPassword)
	require.Contains(t, nulToSpace(other), "es.password-file")

	_, err = readAsOtherUser(t, passwordFile)
	require.Error(t, err)
}

type cleanerProc struct {
	cmd        *exec.Cmd
	first      chan struct{}
	deleted    chan struct{}
	exited     chan struct{}
	release    func()
	mu         sync.Mutex
	probeAuth  string
	deletedHit string
}

func startCleaner(t *testing.T, args []string, userinfo bool) *cleanerProc {
	t.Helper()
	proc := &cleanerProc{
		first:   make(chan struct{}),
		deleted: make(chan struct{}),
		exited:  make(chan struct{}),
	}
	releaseCh := make(chan struct{})
	var releaseOnce sync.Once
	proc.release = func() { releaseOnce.Do(func() { close(releaseCh) }) }
	var firstOnce sync.Once
	var deleteOnce sync.Once

	indexList := []byte(`{"jaeger-span-2000-01-01":{"aliases":{},"settings":{"index.creation_date":"946684800000"}}}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		if r.Method == http.MethodDelete {
			proc.mu.Lock()
			proc.deletedHit = auth
			proc.mu.Unlock()
			deleteOnce.Do(func() { close(proc.deleted) })
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{}`))
			return
		}
		if r.URL.Path == "/" {
			proc.mu.Lock()
			proc.probeAuth = auth
			proc.mu.Unlock()
			firstOnce.Do(func() { close(proc.first) })
			<-releaseCh
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			w.Write([]byte(`{"version":{"number":"8.0.0"},"tagline":"You Know, for Search"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		if strings.Contains(r.URL.Path, "jaeger") {
			w.Write(indexList)
			return
		}
		w.Write([]byte(`{}`))
	}))

	endpoint := server.URL
	if userinfo {
		endpoint = userinfoEndpoint(t, server.URL)
	}
	bin := builtBinary(t)
	proc.cmd = exec.CommandContext(t.Context(), bin, append(args, endpoint)...)
	proc.cmd.Env = envWithoutStorageSecrets()
	var output bytes.Buffer
	proc.cmd.Stdout = &output
	proc.cmd.Stderr = &output
	require.NoError(t, proc.cmd.Start())

	exited := proc.exited
	var waitOnce sync.Once
	wait := func() { waitOnce.Do(func() { _ = proc.cmd.Wait() }) }
	go func() {
		wait()
		close(exited)
	}()
	t.Cleanup(func() {
		proc.release()
		if proc.cmd.Process != nil {
			_ = proc.cmd.Process.Kill()
		}
		wait()
		server.Close()
	})
	return proc
}

func (p *cleanerProc) auth() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.probeAuth
}

func (p *cleanerProc) deleteAuth() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deletedHit
}

func (p *cleanerProc) cmdlinePath() string {
	return fmt.Sprintf("/proc/%d/cmdline", p.cmd.Process.Pid)
}

func (p *cleanerProc) commandLine(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile(p.cmdlinePath())
	require.NoError(t, err)
	return data
}

func (p *cleanerProc) cmdlineMode(t *testing.T) os.FileMode {
	t.Helper()
	info, err := os.Stat(p.cmdlinePath())
	require.NoError(t, err)
	return info.Mode().Perm()
}

func builtBinary(t *testing.T) string {
	t.Helper()
	binPath := filepath.Join(t.TempDir(), "es-index-cleaner")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", binPath, ".")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build index cleaner: %s", out)
	return binPath
}

func userinfoEndpoint(t *testing.T, serverURL string) string {
	t.Helper()
	u, err := url.Parse(serverURL)
	require.NoError(t, err)
	u.User = url.UserPassword(placeholderUser, placeholderPassword)
	return u.String()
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

var errNoOtherUser = errors.New("cannot drop privileges to another local user")

func readAsOtherUser(t *testing.T, path string) ([]byte, error) {
	t.Helper()
	if exec.CommandContext(t.Context(), "sudo", "-n", "true").Run() != nil {
		return nil, errNoOtherUser
	}
	out, err := exec.CommandContext(t.Context(), "sudo", "-n", "-u", "nobody", "cat", path).Output()
	if err != nil {
		return nil, err
	}
	return out, nil
}

func envWithoutStorageSecrets() []string {
	deny := map[string]bool{
		"ES_PASSWORD":      true,
		"ES_USERNAME":      true,
		"ES_PASSWORD_FILE": true,
		"ES_TOKEN_FILE":    true,
		"ES_API_KEY_FILE":  true,
	}
	var env []string
	for _, entry := range os.Environ() {
		key, _, _ := strings.Cut(entry, "=")
		if deny[key] {
			continue
		}
		env = append(env, entry)
	}
	return env
}

func nulToSpace(b []byte) string {
	return string(bytes.ReplaceAll(b, []byte{0}, []byte{' '}))
}
