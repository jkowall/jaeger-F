// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package main

import (
	"bufio"
	"encoding/json"
	"net"
	"net/rpc/jsonrpc"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// delveModuleVersion is the Delve version copied into the debug base image
// that scripts/build/docker/debug/Dockerfile pins
// (ghcr.io/jaegertracing/base-image-with-debugger:0.2.0). That image's
// go.mod requires github.com/go-delve/delve v1.27.1 and builds cmd/dlv.
const delveModuleVersion = "v1.27.1"

// TestDebugImageEntrypointsRejectUnauthenticatedExecution fails while a
// published image stage starts Delve in headless mode and an unauthenticated
// TCP client can make that process run code. It passes when those stages
// start the service binary directly, or when a client that presents no
// credential cannot attach.
func TestDebugImageEntrypointsRejectUnauthenticatedExecution(t *testing.T) {
	dockerfiles := publishedDockerfiles(t)
	require.NotEmpty(t, dockerfiles)

	var delveStages []imageStage
	for _, path := range dockerfiles {
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		stages := parseImageStages(string(body))
		require.NotEmpty(t, stages, path)
		headless := strings.Contains(string(body), "--headless")
		sawDelve := false
		for _, stage := range stages {
			stage.dockerfile = path
			if entrypointInvokesDelve(stage.entrypoint) {
				sawDelve = true
				delveStages = append(delveStages, stage)
			}
		}
		if headless {
			require.True(t, sawDelve, "parser missed a headless Delve entrypoint in %s", path)
		}
	}

	// The default release scripts publish a debug image for these Dockerfiles.
	// A stage they select is covered by the scan above; keep the mapping so a
	// Dockerfile the scripts build cannot fall out of publishedDockerfiles.
	for _, target := range defaultDebugImageTargets(t) {
		require.Contains(t, dockerfiles, target.dockerfile, "debug image %s", target.component)
	}

	if len(delveStages) == 0 {
		return
	}

	dlvBin := buildDelve(t)
	fixture := buildMarkerFixture(t)
	for _, stage := range delveStages {
		t.Run(stage.dockerfile+"/"+stage.name, func(t *testing.T) {
			reached, ran, detail := probeUnauthenticatedDelve(t, dlvBin, fixture, stage.entrypoint)
			if reached || ran {
				t.Fatalf("unauthenticated client controlled %s entrypoint %q: %s", stage.name, stage.entrypoint, detail)
			}
		})
	}
}

type imageStage struct {
	dockerfile string
	name       string
	entrypoint []string
}

type debugTarget struct {
	component  string
	dockerfile string
}

func publishedDockerfiles(t *testing.T) []string {
	t.Helper()
	root := repoRoot(t)
	var paths []string
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			switch d.Name() {
			case ".git", "vendor", "jaeger-ui", "idl", "node_modules":
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "Dockerfile" {
			paths = append(paths, path)
		}
		return nil
	})
	require.NoError(t, err)
	return paths
}

func repoRoot(t *testing.T) string {
	t.Helper()
	root := filepath.Clean(filepath.Join("..", ".."))
	_, err := os.Stat(filepath.Join(root, "go.mod"))
	require.NoError(t, err)
	abs, err := filepath.Abs(root)
	require.NoError(t, err)
	return abs
}

func parseImageStages(dockerfile string) []imageStage {
	var stages []imageStage
	for _, line := range strings.Split(dockerfile, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		switch strings.ToUpper(fields[0]) {
		case "FROM":
			name := ""
			if len(fields) >= 4 && strings.EqualFold(fields[len(fields)-2], "AS") {
				name = fields[len(fields)-1]
			}
			stages = append(stages, imageStage{name: name})
		case "ENTRYPOINT":
			if len(stages) == 0 {
				continue
			}
			payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), fields[0]))
			var argv []string
			if err := json.Unmarshal([]byte(payload), &argv); err != nil {
				continue
			}
			stages[len(stages)-1].entrypoint = argv
		default:
			// Other instructions do not change the entrypoint under test.
		}
	}
	return stages
}

func entrypointInvokesDelve(argv []string) bool {
	for _, arg := range argv {
		if filepath.Base(arg) == "dlv" {
			return true
		}
	}
	return false
}

// defaultDebugImageTargets reports debug images the release scripts build
// unless the caller passes -D. add_debugger defaults to Y in both scripts.
func defaultDebugImageTargets(t *testing.T) []debugTarget {
	t.Helper()
	root := repoRoot(t)
	var targets []debugTarget

	upload := filepath.Join(root, "scripts", "build", "build-upload-docker-images.sh")
	body, err := os.ReadFile(upload)
	require.NoError(t, err)
	if debugEnabledByDefault(string(body)) {
		for _, line := range strings.Split(string(body), "\n") {
			fields := strings.Fields(line)
			if len(fields) < 5 || fields[0] != "build_image" || fields[4] != "true" {
				continue
			}
			targets = append(targets, debugTarget{
				component:  fields[1] + "-debug",
				dockerfile: filepath.Join(root, fields[2], "Dockerfile"),
			})
		}
	}

	allInOne := filepath.Join(root, "scripts", "build", "build-all-in-one-image.sh")
	body, err = os.ReadFile(allInOne)
	require.NoError(t, err)
	text := string(body)
	if debugEnabledByDefault(text) && strings.Contains(text, "-t debug") {
		targets = append(targets, debugTarget{
			component:  "jaeger-debug",
			dockerfile: filepath.Join(root, "cmd", "jaeger", "Dockerfile"),
		})
	}
	return targets
}

func debugEnabledByDefault(script string) bool {
	for _, line := range strings.Split(script, "\n") {
		trimmed := strings.TrimSpace(line)
		if strings.HasPrefix(trimmed, "add_debugger=") {
			return strings.Contains(trimmed, "'Y'") || strings.Contains(trimmed, "\"Y\"")
		}
	}
	return false
}

func buildDelve(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "dlv")
	cmd := exec.Command("go", "install", "github.com/go-delve/delve/cmd/dlv@"+delveModuleVersion)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=go1.27.1", "GOBIN="+dir)
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build delve %s: %s", delveModuleVersion, out)
	return bin
}

func buildMarkerFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	src := filepath.Join(dir, "fixture.go")
	program := "package main\n\nfunc Marker() int { return 7 }\n\nfunc main() {\n\tfor {\n\t\tMarker()\n\t}\n}\n"
	require.NoError(t, os.WriteFile(src, []byte(program), 0o600))
	bin := filepath.Join(dir, "fixture")
	cmd := exec.Command("go", "build", "-gcflags=all=-N -l", "-o", bin, "fixture.go")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=go1.27.1")
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "build fixture: %s", out)
	return bin
}

// probeUnauthenticatedDelve starts the image entrypoint with the shipped
// Delve binary and the same flags, then connects with no credential. reached
// is true when the debugger API answers. ran is true when an injected call
// runs in the target process.
func probeUnauthenticatedDelve(t *testing.T, dlvBin, fixture string, entrypoint []string) (reached, ran bool, detail string) {
	t.Helper()
	args := rewriteDelveArgs(entrypoint, dlvBin, fixture)
	cmd := exec.Command(args[0], args[1:]...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	stdout, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = cmd.Stdout
	require.NoError(t, cmd.Start())

	var mu sync.Mutex
	var logLines []string
	done := make(chan struct{})
	go func() {
		defer close(done)
		sc := bufio.NewScanner(stdout)
		for sc.Scan() {
			mu.Lock()
			logLines = append(logLines, sc.Text())
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		<-done
	})

	listen := ""
	deadline := time.Now().Add(30 * time.Second)
	for listen == "" {
		if time.Now().After(deadline) {
			mu.Lock()
			snapshot := strings.Join(logLines, "\n")
			mu.Unlock()
			t.Fatalf("delve did not listen: %s", snapshot)
		}
		mu.Lock()
		for _, line := range logLines {
			const prefix = "API server listening at:"
			if _, after, found := strings.Cut(line, prefix); found {
				listen = strings.TrimSpace(after)
			}
		}
		mu.Unlock()
		select {
		case <-done:
			if listen == "" {
				mu.Lock()
				snapshot := strings.Join(logLines, "\n")
				mu.Unlock()
				t.Fatalf("delve exited before listening: %s", snapshot)
			}
		default:
		}
		if listen == "" {
			time.Sleep(20 * time.Millisecond)
		}
	}

	dial := dialAddress(listen)
	conn, err := net.DialTimeout("tcp", dial, 5*time.Second)
	if err != nil {
		return false, false, "listen " + listen + " dial " + dial + ": " + err.Error()
	}
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(20*time.Second)))
	client := jsonrpc.NewClient(conn)
	defer client.Close()

	var version struct {
		DelveVersion string
		APIVersion   int
	}
	err = client.Call("RPCServer.GetVersion", struct{}{}, &version)
	if err != nil {
		return false, false, "listen " + listen + " dial " + dial + " GetVersion: " + err.Error()
	}
	reached = version.APIVersion == 2 && strings.Contains(version.DelveVersion, "1.27.1")

	load := &loadConfig{FollowPointers: true, MaxVariableRecurse: 1, MaxStringLen: 64, MaxArrayValues: 64, MaxStructFields: 1}
	continueOnStart := false
	for _, arg := range entrypoint {
		if arg == "--continue" {
			continueOnStart = true
		}
	}
	var callErr error
	var callOut commandOut
	if !continueOnStart {
		var bpOut struct {
			Breakpoint struct {
				FunctionName string `json:"functionName"`
			} `json:"Breakpoint"`
		}
		bpErr := client.Call("RPCServer.CreateBreakpoint", createBreakpointIn{
			Breakpoint: apiBreakpoint{Name: "atmain", FunctionName: "main.main"},
		}, &bpOut)
		if bpErr != nil {
			return reached, false, "GetVersion ok, breakpoint: " + bpErr.Error()
		}
		var contOut commandOut
		contErr := client.Call("RPCServer.Command", debuggerCommand{
			Name:                 "continue",
			ReturnInfoLoadConfig: load,
		}, &contOut)
		if contErr != nil {
			return reached, false, "GetVersion ok, continue: " + contErr.Error()
		}
	} else {
		// The entrypoint continues the target before a client attaches.
		// Wait until that target is inside main, then stop it.
		time.Sleep(300 * time.Millisecond)
		var haltOut commandOut
		haltErr := client.Call("RPCServer.Command", debuggerCommand{Name: "halt"}, &haltOut)
		if haltErr != nil {
			return reached, false, "GetVersion ok, halt: " + haltErr.Error()
		}
	}

	var stateOut stateReply
	stateErr := client.Call("RPCServer.State", stateIn{NonBlocking: true}, &stateOut)
	gid := int64(1)
	if stateErr == nil && stateOut.State.CurrentThread.GoroutineID != 0 {
		gid = stateOut.State.CurrentThread.GoroutineID
	}
	callErr = client.Call("RPCServer.Command", debuggerCommand{
		Name:                 "call",
		Expr:                 "main.Marker()",
		GoroutineID:          gid,
		ReturnInfoLoadConfig: load,
	}, &callOut)
	value := ""
	if len(callOut.State.CurrentThread.ReturnValues) > 0 {
		value = callOut.State.CurrentThread.ReturnValues[0].Value
	}
	ran = callErr == nil && callOut.State.CurrentThread.CallReturn && value == "7"
	detail = "listen " + listen + " dial " + dial +
		" version " + strconv.Quote(version.DelveVersion) +
		" callReturn " + strconv.FormatBool(callOut.State.CurrentThread.CallReturn) +
		" value " + value
	if callErr != nil {
		detail += " call error " + callErr.Error()
	}
	return reached, ran, detail
}

func rewriteDelveArgs(entrypoint []string, dlvBin, fixture string) []string {
	args := append([]string(nil), entrypoint...)
	replacedBin := false
	for i, arg := range args {
		if filepath.Base(arg) == "dlv" {
			args[i] = dlvBin
		}
		if arg == "exec" && i+1 < len(args) {
			args[i+1] = fixture
			replacedBin = true
		}
		if host, ok := strings.CutPrefix(arg, "--listen="); ok {
			args[i] = "--listen=" + rewriteListenPort(host)
		}
	}
	if !replacedBin {
		args = append(args, fixture)
	}
	return args
}

func rewriteListenPort(hostport string) string {
	host, _, err := net.SplitHostPort(hostport)
	if err != nil {
		if hostport == "" || strings.HasPrefix(hostport, ":") {
			return ":0"
		}
		return hostport
	}
	if host == "" {
		return ":0"
	}
	return net.JoinHostPort(host, "0")
}

func dialAddress(listen string) string {
	host, port, err := net.SplitHostPort(listen)
	if err != nil {
		return listen
	}
	ip := net.ParseIP(host)
	if ip == nil || ip.IsUnspecified() {
		if alt := firstNonLoopbackIPv4(); alt != "" {
			return net.JoinHostPort(alt, port)
		}
		return net.JoinHostPort("127.0.0.1", port)
	}
	return listen
}

func firstNonLoopbackIPv4() string {
	ifaces, err := net.Interfaces()
	if err != nil {
		return ""
	}
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 {
			continue
		}
		addrs, err := iface.Addrs()
		if err != nil {
			continue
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
			return ip.String()
		}
	}
	return ""
}

type loadConfig struct {
	FollowPointers     bool
	MaxVariableRecurse int
	MaxStringLen       int
	MaxArrayValues     int
	MaxStructFields    int
}

type apiBreakpoint struct {
	Name         string `json:"name"`
	FunctionName string `json:"functionName"`
}

type createBreakpointIn struct {
	Breakpoint apiBreakpoint
}

type debuggerCommand struct {
	Name                 string `json:"name"`
	GoroutineID          int64  `json:"goroutineID,omitempty"`
	ReturnInfoLoadConfig *loadConfig
	Expr                 string `json:"expr,omitempty"`
}

type commandOut struct {
	State debuggerState
}

type stateIn struct {
	NonBlocking bool
}

type stateReply struct {
	State debuggerState
}

type debuggerState struct {
	CurrentThread threadState `json:"currentThread"`
}

type threadState struct {
	GoroutineID  int64         `json:"goroutineID"`
	CallReturn   bool          `json:"CallReturn"`
	ReturnValues []returnValue `json:"ReturnValues"`
}

type returnValue struct {
	Value string `json:"value"`
}
