// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build linux

package badger_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"golang.org/x/sys/unix"

	"github.com/jaegertracing/jaeger-idl/model/v1"
	"github.com/jaegertracing/jaeger/internal/metrics"
	"github.com/jaegertracing/jaeger/internal/storage/v1/badger"
)

const spanMarkerPrefix = "jaeger-badger-span-marker-"

// TestPlantedBadgerDirectoryIsNotReadableOrReplaceable is the attack in
// factory.go: a directory that already exists is left untouched by MkdirAll,
// then Badger writes the value log into it. A different local user who planted
// that directory must not be able to read span bytes or replace database files.
func TestPlantedBadgerDirectoryIsNotReadableOrReplaceable(t *testing.T) {
	keys := plantAsOtherUser(t)
	values := plantAsOtherUser(t)
	marker := spanMarker()

	f, err := openNonEphemeral(keys, values)
	if err != nil {
		assertNoFilesCreatedByUs(t, keys, values)
		return
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	writeMarkerSpan(t, f, marker)
	require.NoError(t, f.Close())
	closed = true

	assertOtherUserCannotReadOrReplace(t, []string{keys, values}, marker)
}

// TestPlantedBadgerSymlinkIsNotFollowed plants the keys and values paths as
// symlinks to a directory owned by another user. Opening storage must not
// create database files through that symlink.
func TestPlantedBadgerSymlinkIsNotFollowed(t *testing.T) {
	target := plantAsOtherUser(t)
	// The other user creates the link in a directory they own, the way a
	// pre-created path under /tmp is created.
	linkDir := plantAsOtherUser(t)
	store := filepath.Join(linkDir, "store")
	runAsOtherUser(t, "ln", "-s", target, store)

	marker := spanMarker()
	f, err := openNonEphemeral(store, store)
	if err != nil {
		assertNoFilesCreatedByUs(t, target)
		return
	}
	closed := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
	}()
	writeMarkerSpan(t, f, marker)
	require.NoError(t, f.Close())
	closed = true

	info, lerr := os.Lstat(store)
	require.NoError(t, lerr)
	require.Equal(t, os.FileMode(0), info.Mode()&os.ModeSymlink, "opened Badger path %s is still a symlink", store)
	assertNoFilesCreatedByUs(t, target)
	assertOtherUserCannotReadOrReplace(t, []string{store}, marker)
}

// TestBadgerOpenDoesNotFollowDirectoryReplacedAfterLookup stops the process
// between the lookup of the directory and the next filesystem call, and
// replaces the directory with a symlink. A check that passes and then opens
// the path by name again follows the symlink.
func TestBadgerOpenDoesNotFollowDirectoryReplacedAfterLookup(t *testing.T) {
	if os.Getenv("JAEGER_BADGER_PERM_CHILD") == "1" {
		if err := runTracedChild(); err != nil {
			t.Fatal(err)
		}
		return
	}
	keys := filepath.Join(t.TempDir(), "keys")
	require.NoError(t, os.Mkdir(keys, 0o700))
	attacker := plantAsOtherUser(t)
	marker := spanMarker()

	stderr := filepath.Join(t.TempDir(), "child-stderr")
	pid := startTracedChild(t, keys, marker, stderr)
	defer func() {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}()

	swapped := traceUntilDirectoryUse(t, pid, keys, attacker)
	require.True(t, swapped, "child never looked up the Badger directory")

	waitErr := waitForExit(pid)
	childOut, _ := os.ReadFile(stderr)
	if waitErr != nil {
		t.Fatalf("traced child failed: %v\n%s", waitErr, childOut)
	}

	entries, err := os.ReadDir(attacker)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
		body, rerr := os.ReadFile(filepath.Join(attacker, entry.Name()))
		if rerr == nil && bytes.Contains(body, []byte(marker)) {
			t.Fatalf("span bytes were written through the directory after it was replaced with a symlink (%s)", entry.Name())
		}
	}
	require.Empty(t, names, "Badger created files in the directory the path was swapped to: %v", names)
}

func openNonEphemeral(keys, values string) (*badger.Factory, error) {
	f := badger.NewFactory()
	f.Config.Ephemeral = false
	f.Config.SyncWrites = true
	f.Config.Directories.Keys = keys
	f.Config.Directories.Values = values
	err := f.Initialize(metrics.NullFactory, zap.NewNop())
	if err != nil {
		return nil, err
	}
	return f, nil
}

func writeMarkerSpan(t *testing.T, f *badger.Factory, marker string) {
	t.Helper()
	require.NoError(t, writeMarker(f, marker))
}

func writeMarker(f *badger.Factory, marker string) error {
	writer, err := f.CreateSpanWriter()
	if err != nil {
		return err
	}
	// Warnings are stored in the span value and are not copied into an index
	// key. ValueThreshold in the Badger version Jaeger ships is 1 MiB, so the
	// value is written to the value log.
	payload := marker + strings.Repeat("v", 1<<20)
	span := &model.Span{
		TraceID:       model.TraceID{High: 1, Low: uint64(os.Getpid())},
		SpanID:        model.SpanID(7),
		OperationName: "planted-dir",
		StartTime:     time.Now(),
		Duration:      time.Millisecond,
		Process: &model.Process{
			ServiceName: "badger-permissions",
		},
		Warnings: []string{payload},
	}
	return writer.WriteSpan(context.Background(), span)
}

func runTracedChild() error {
	runtime.LockOSThread()
	keys := os.Getenv("JAEGER_BADGER_PERM_KEYS")
	marker := os.Getenv("JAEGER_BADGER_PERM_MARKER")
	f, err := openNonEphemeral(keys, keys)
	if err != nil {
		// The parent decides whether the refusal left files behind.
		fmt.Fprintf(os.Stderr, "initialize: %v\n", err)
		return nil
	}
	if err = writeMarker(f, marker); err != nil {
		_ = f.Close()
		return fmt.Errorf("write span: %w", err)
	}
	if err = f.Close(); err != nil {
		return fmt.Errorf("close storage: %w", err)
	}
	return nil
}

func spanMarker() string {
	return fmt.Sprintf("%s%d-%d", spanMarkerPrefix, os.Getpid(), time.Now().UnixNano())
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
		require.NoError(t, statErr, "database file %s is gone after the other user tried to delete it", path)
	}

	for dir := range seen {
		planted := filepath.Join(dir, "attacker-replace")
		code, out := runAsOtherUserStatus("touch", planted)
		require.NotZero(t, code, "another local user created %s in the Badger directory: %s", planted, out)
		_, statErr := os.Lstat(planted)
		require.Error(t, statErr, "replacement file %s was created in the Badger directory", planted)
	}
}

func assertNoFilesCreatedByUs(t *testing.T, dirs ...string) {
	t.Helper()
	for _, dir := range dirs {
		err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, walkErr error) error {
			if walkErr != nil || path == dir {
				return nil
			}
			info, err := entry.Info()
			require.NoError(t, err)
			stat, ok := info.Sys().(*syscall.Stat_t)
			require.True(t, ok)
			require.NotEqual(t, uint32(os.Getuid()), stat.Uid, "storage created %s before refusing the directory", path)
			return nil
		})
		require.NoError(t, err)
	}
}

func plantAsOtherUser(t *testing.T) string {
	t.Helper()
	path := filepath.Join("/tmp", fmt.Sprintf("jaeger-badger-plant-%d-%d", os.Getpid(), time.Now().UnixNano()))
	runAsOtherUser(t, "mkdir", "-m", "0777", path)
	t.Cleanup(func() {
		removeAsRoot(path)
	})
	info, err := os.Lstat(path)
	require.NoError(t, err)
	stat, ok := info.Sys().(*syscall.Stat_t)
	require.True(t, ok)
	require.NotEqual(t, uint32(os.Getuid()), stat.Uid, "planted directory %s is owned by the Jaeger user", path)
	require.NotEqual(t, os.FileMode(0), info.Mode()&0o002, "planted directory is not writable by its owner")
	return path
}

func runAsOtherUser(t *testing.T, args ...string) {
	t.Helper()
	code, out := runAsOtherUserStatus(args...)
	require.Zero(t, code, "command as other user failed: %s\n%s", strings.Join(args, " "), out)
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
	if os.Getuid() == 0 {
		_ = os.RemoveAll(path)
		return
	}
	_ = exec.Command("sudo", "-n", "rm", "-rf", "--", path).Run()
}

func startTracedChild(t *testing.T, keys, marker, stderrPath string) int {
	t.Helper()
	stderr, err := os.Create(stderrPath)
	require.NoError(t, err)
	t.Cleanup(func() { stderr.Close() })
	devnull, err := os.Open(os.DevNull)
	require.NoError(t, err)
	t.Cleanup(func() { devnull.Close() })

	env := append(os.Environ(),
		"JAEGER_BADGER_PERM_CHILD=1",
		"JAEGER_BADGER_PERM_KEYS="+keys,
		"JAEGER_BADGER_PERM_MARKER="+marker,
	)
	pid, err := syscall.ForkExec(os.Args[0], []string{
		os.Args[0],
		"-test.run=^TestBadgerOpenDoesNotFollowDirectoryReplacedAfterLookup$",
		"-test.v",
	}, &syscall.ProcAttr{
		Env:   env,
		Files: []uintptr{devnull.Fd(), stderr.Fd(), stderr.Fd()},
		Sys:   &syscall.SysProcAttr{Ptrace: true},
	})
	require.NoError(t, err)
	return pid
}

func traceUntilDirectoryUse(t *testing.T, root int, keys, attacker string) bool {
	t.Helper()
	var status syscall.WaitStatus
	wpid, err := syscall.Wait4(root, &status, syscall.WALL, nil)
	require.NoError(t, err)
	require.True(t, status.Stopped(), "child did not stop for ptrace: %s", waitStatusText(status))
	require.NoError(t, syscall.PtraceSetOptions(wpid, unix.PTRACE_O_TRACESYSGOOD|
		unix.PTRACE_O_TRACECLONE|unix.PTRACE_O_TRACEVFORK|unix.PTRACE_O_TRACEEXEC|
		unix.PTRACE_O_EXITKILL))

	entering := map[int]bool{}
	swapped := false
	pending := map[int]bool{}
	keys = filepath.Clean(keys)
	inject := 0
	resume := true

	for {
		if resume {
			if err = syscall.PtraceSyscall(wpid, inject); err != nil {
				if errors.Is(err, syscall.ESRCH) {
					resume = false
					continue
				}
				require.NoError(t, err)
			}
		}
		resume = true
		inject = 0
		wpid, err = syscall.Wait4(-1, &status, syscall.WALL, nil)
		if errors.Is(err, syscall.ECHILD) {
			break
		}
		require.NoError(t, err)
		if status.Exited() || status.Signaled() {
			if wpid == root {
				break
			}
			resume = false
			continue
		}
		if !status.Stopped() {
			continue
		}
		cause := status.TrapCause()
		if cause == unix.PTRACE_EVENT_CLONE || cause == unix.PTRACE_EVENT_VFORK ||
			cause == unix.PTRACE_EVENT_FORK || cause == unix.PTRACE_EVENT_EXEC {
			continue
		}
		sig := status.StopSignal()
		if sig != syscall.SIGTRAP|0x80 {
			// A new thread stops with SIGSTOP. Continuing it with that signal
			// parks the thread. Suppress attach stops; deliver anything else.
			if sig != syscall.SIGSTOP && sig != syscall.SIGTRAP {
				inject = int(sig)
			}
			continue
		}
		if !entering[wpid] {
			entering[wpid] = true
			if !swapped && syscallPathMatches(wpid, keys) {
				pending[wpid] = true
			}
			continue
		}
		entering[wpid] = false
		if pending[wpid] && !swapped {
			replaceDirectoryWithSymlink(t, keys, attacker)
			swapped = true
			pending[wpid] = false
		}
	}
	return swapped
}

func waitForExit(pid int) error {
	var status syscall.WaitStatus
	for {
		wpid, err := syscall.Wait4(pid, &status, syscall.WALL, nil)
		if errors.Is(err, syscall.ECHILD) {
			return nil
		}
		if err != nil {
			return err
		}
		if wpid == pid && (status.Exited() || status.Signaled()) {
			if status.Signaled() {
				return fmt.Errorf("signal %s", status.Signal())
			}
			if status.ExitStatus() != 0 {
				return fmt.Errorf("exit %d", status.ExitStatus())
			}
			return nil
		}
	}
}

func waitStatusText(status syscall.WaitStatus) string {
	switch {
	case status.Exited():
		return fmt.Sprintf("exited %d", status.ExitStatus())
	case status.Signaled():
		return fmt.Sprintf("signal %s", status.Signal())
	case status.Stopped():
		return fmt.Sprintf("stopped signal=%d trap=%d", status.StopSignal(), status.TrapCause())
	default:
		return fmt.Sprintf("status %#x", uint32(status))
	}
}

func syscallPathMatches(pid int, keys string) bool {
	var regs syscall.PtraceRegs
	if err := syscall.PtraceGetRegs(pid, &regs); err != nil {
		return false
	}
	switch regs.Orig_rax {
	case unix.SYS_OPENAT, unix.SYS_NEWFSTATAT, unix.SYS_MKDIRAT, unix.SYS_UNLINKAT,
		unix.SYS_FACCESSAT, unix.SYS_FACCESSAT2, unix.SYS_READLINKAT, unix.SYS_STATX:
	default:
		return false
	}
	path, err := peekCString(pid, uintptr(regs.Rsi))
	if err != nil || path == "" {
		return false
	}
	path = filepath.Clean(path)
	return path == keys || strings.HasPrefix(path, keys+string(os.PathSeparator))
}

func peekCString(pid int, addr uintptr) (string, error) {
	var out []byte
	buf := make([]byte, 256)
	for len(out) < 4096 {
		n, err := syscall.PtracePeekData(pid, addr, buf)
		if n == 0 && err != nil {
			if len(out) > 0 {
				break
			}
			return "", err
		}
		if i := bytes.IndexByte(buf[:n], 0); i >= 0 {
			out = append(out, buf[:i]...)
			return string(out), nil
		}
		out = append(out, buf[:n]...)
		addr += uintptr(n)
		if err != nil {
			break
		}
	}
	if len(out) == 0 {
		return "", io.ErrUnexpectedEOF
	}
	return string(out), nil
}

func replaceDirectoryWithSymlink(t *testing.T, path, attacker string) {
	t.Helper()
	held := path + ".held"
	require.NoError(t, os.Rename(path, held))
	if err := os.Symlink(attacker, path); err != nil {
		_ = os.Rename(held, path)
		require.NoError(t, err)
	}
}
