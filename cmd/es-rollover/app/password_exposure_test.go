// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package app_test

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// storageUser is the basic-auth user the commands send to storage.
// storagePassword is an obvious placeholder, not a real credential.
// It must not be a substring of storageUser, of any flag name, or of the
// password-file path, so a command-line scan can only match the secret itself.
const (
	storageUser     = "storage-user"
	storagePassword = "cmdline-secret-placeholder"
)

// These tests are the spec for keeping the storage password off the process
// command line. They fail while jaeger-es-rollover (init, rollover, lookback)
// and jaeger-es-index-cleaner accept --es.password and copy that value into
// the basic-auth client: the kernel publishes the flag on a world-readable
// command line, and the same value is the Authorization header.
//
// They pass once those commands stop accepting --es.password and instead read
// the password from a mode-0600 file named by --es.password-file, the same
// way --es.token-file and --es.api-key-file already work. Trailing newlines
// in that file are ignored, matching the token file loader.

type operation struct {
	name string
	bin  func(rolloverBin, cleanerBin string) string
	args func(endpoint string, authFlags ...string) []string
}

func operations() []operation {
	return []operation{
		{
			name: "init",
			bin:  func(rolloverBin, _ string) string { return rolloverBin },
			args: func(endpoint string, authFlags ...string) []string {
				return append([]string{"init", endpoint}, authFlags...)
			},
		},
		{
			name: "rollover",
			bin:  func(rolloverBin, _ string) string { return rolloverBin },
			args: func(endpoint string, authFlags ...string) []string {
				return append([]string{"rollover", endpoint}, authFlags...)
			},
		},
		{
			name: "lookback",
			bin:  func(rolloverBin, _ string) string { return rolloverBin },
			args: func(endpoint string, authFlags ...string) []string {
				return append([]string{"lookback", endpoint}, authFlags...)
			},
		},
		{
			name: "index-cleaner",
			bin:  func(_, cleanerBin string) string { return cleanerBin },
			args: func(endpoint string, authFlags ...string) []string {
				return append([]string{"0", endpoint}, authFlags...)
			},
		},
	}
}

func TestStoragePasswordCommandFlagIsNotProcessVisible(t *testing.T) {
	rolloverBin, cleanerBin := buildBins(t)
	for _, op := range operations() {
		t.Run(op.name, func(t *testing.T) {
			endpoint, got, release := newBlockingServer(t)
			defer release()

			args := op.args(endpoint,
				"--es.username="+storageUser,
				"--es.password="+storagePassword,
			)
			cmd, done := startCommand(t, op.bin(rolloverBin, cleanerBin), args)

			select {
			case header := <-got:
				exposed := commandLineExposesPassword(t, cmd.Process.Pid)
				matches := authorizationCarriesPassword(header)
				release()
				if matches && exposed {
					t.Fatalf("%s sent the command-line storage password as HTTP basic auth while another local user could read it from the process command line", op.name)
				}
				if matches {
					t.Fatalf("%s sent the command-line storage password as HTTP basic auth", op.name)
				}
				if exposed {
					t.Fatalf("%s left the storage password readable on the process command line", op.name)
				}
				t.Fatalf("%s made a storage request without rejecting --es.password", op.name)
			case result := <-done:
				if passwordFlagRejected(result.stderr) {
					return
				}
				t.Fatalf("%s exited without rejecting --es.password (status %v)", op.name, result.err)
			case <-time.After(20 * time.Second):
				t.Fatalf("%s did not reach storage or reject --es.password", op.name)
			}
		})
	}
}

func TestStoragePasswordFileIsUsedWithoutCommandLineExposure(t *testing.T) {
	rolloverBin, cleanerBin := buildBins(t)
	for _, op := range operations() {
		t.Run(op.name, func(t *testing.T) {
			passwordFile := writePasswordFile(t)
			endpoint, got, release := newBlockingServer(t)
			defer release()

			args := op.args(endpoint,
				"--es.username="+storageUser,
				"--es.password-file="+passwordFile,
			)
			cmd, done := startCommand(t, op.bin(rolloverBin, cleanerBin), args)

			select {
			case header := <-got:
				if commandLineExposesPassword(t, cmd.Process.Pid) {
					release()
					t.Fatalf("%s put the storage password on the process command line", op.name)
				}
				if !authorizationCarriesPassword(header) {
					release()
					t.Fatalf("%s did not send the password file contents as HTTP basic auth", op.name)
				}
				release()
			case <-done:
				t.Fatalf("%s exited before sending basic auth from --es.password-file", op.name)
			case <-time.After(20 * time.Second):
				t.Fatalf("%s did not send basic auth from --es.password-file", op.name)
			}
		})
	}
}

func writePasswordFile(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "pw")
	if strings.Contains(path, storagePassword) {
		t.Fatal("password file path contains the placeholder")
	}
	// Mode 0600 matches the file the service user is expected to provide.
	// A trailing newline is trimmed the same way token files are.
	if err := os.WriteFile(path, []byte(storagePassword+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func authorizationCarriesPassword(header string) bool {
	encoded, ok := strings.CutPrefix(header, "Basic ")
	if !ok || encoded == "" {
		return false
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return false
	}
	user, password, ok := strings.Cut(string(raw), ":")
	return ok && user == storageUser && password == storagePassword
}

// commandLineExposesPassword reports whether a different local user can read
// the storage password from this process's command line. The kernel publishes
// argv at /proc/<pid>/cmdline. The check prefers reading that file as nobody;
// if that account cannot be used, a world-readable mode plus the contents is
// the same fact.
func commandLineExposesPassword(t *testing.T, pid int) bool {
	t.Helper()
	if pid <= 0 {
		t.Fatal("process has no pid")
	}
	path := fmt.Sprintf("/proc/%d/cmdline", pid)
	if out, err := exec.Command("sudo", "-n", "-u", "nobody", "cat", path).Output(); err == nil {
		return bytes.Contains(out, []byte(storagePassword))
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o004 == 0 {
		return false
	}
	body, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.Contains(body, []byte(storagePassword))
}

func passwordFlagRejected(stderr string) bool {
	for line := range strings.SplitSeq(strings.TrimSpace(stderr), "\n") {
		if strings.TrimSpace(line) == "Error: unknown flag: --es.password" {
			return true
		}
	}
	return false
}

type commandResult struct {
	err    error
	stderr string
}

func startCommand(t *testing.T, bin string, args []string) (*exec.Cmd, <-chan commandResult) {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = childEnv()
	var stderr bytes.Buffer
	cmd.Stdout = io.Discard
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan commandResult, 1)
	exited := make(chan struct{})
	go func() {
		err := cmd.Wait()
		done <- commandResult{err: err, stderr: stderr.String()}
		close(exited)
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
		}
	})
	return cmd, done
}

func childEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		switch {
		case strings.HasPrefix(entry, "ES_PASSWORD="),
			strings.HasPrefix(entry, "ES_PASSWORD_FILE="),
			strings.HasPrefix(entry, "ES_USERNAME="):
			continue
		default:
			env = append(env, entry)
		}
	}
	return env
}

// newBlockingServer accepts the client's first storage call and holds it open
// so the process is still alive while the test reads its command line.
func newBlockingServer(t *testing.T) (string, <-chan string, func()) {
	t.Helper()
	got := make(chan string, 1)
	releaseCh := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { close(releaseCh) }) }

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case got <- r.Header.Get("Authorization"):
		default:
		}
		select {
		case <-releaseCh:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"version":{"number":"7.17.0"},"tagline":"You Know, for Search"}`))
	}))
	t.Cleanup(func() {
		release()
		srv.Close()
	})
	return srv.URL, got, release
}

func buildBins(t *testing.T) (rolloverPath, cleanerPath string) {
	t.Helper()
	dir := t.TempDir()
	rolloverPath = filepath.Join(dir, "jaeger-es-rollover")
	cleanerPath = filepath.Join(dir, "jaeger-es-index-cleaner")
	root, err := moduleRoot()
	if err != nil {
		t.Fatal(err)
	}
	if err := goBuild(root, "./cmd/es-rollover", rolloverPath); err != nil {
		t.Fatal(err)
	}
	if err := goBuild(root, "./cmd/es-index-cleaner", cleanerPath); err != nil {
		t.Fatal(err)
	}
	return rolloverPath, cleanerPath
}

func moduleRoot() (string, error) {
	wd, err := os.Getwd()
	if err != nil {
		return "", err
	}
	root := filepath.Clean(filepath.Join(wd, "..", "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		return "", fmt.Errorf("module root %s: %w", root, err)
	}
	return root, nil
}

func goBuild(root, pkg, out string) error {
	cmd := exec.Command("go", "build", "-o", out, pkg)
	cmd.Dir = root
	outBytes, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("go build %s: %w\n%s", pkg, err, outBytes)
	}
	return nil
}
