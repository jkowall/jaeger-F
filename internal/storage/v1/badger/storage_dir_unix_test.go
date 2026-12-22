// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package badger

import (
	"os"
	"path/filepath"
	"runtime"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/jaegertracing/jaeger/internal/metrics"
)

func openTestStorageDir(t *testing.T, path string) *storageDir {
	t.Helper()
	dir, err := openStorageDir(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dir.close() })
	return dir
}

func requireMode(t *testing.T, path string, want os.FileMode) {
	t.Helper()
	info, err := os.Lstat(path)
	require.NoError(t, err)
	require.True(t, info.IsDir())
	require.Equal(t, want, info.Mode().Perm())
}

func TestOpenStorageDirCreatesPrivateDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys")
	old := syscall.Umask(0o277)
	defer syscall.Umask(old)

	dir := openTestStorageDir(t, path+string(os.PathSeparator))
	requireMode(t, path, 0o700)
	require.NoError(t, os.WriteFile(filepath.Join(dir.path, "probe"), nil, 0o600))
	assert.FileExists(t, filepath.Join(path, "probe"))
}

func TestOpenStorageDirRestrictsOwnedDirectory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "keys")
	require.NoError(t, os.Mkdir(path, 0o700))
	require.NoError(t, os.Chmod(path, 0o755))

	openTestStorageDir(t, path)
	requireMode(t, path, 0o700)
}

func TestOpenStorageDirRefusesUnsafeDirectories(t *testing.T) {
	base := t.TempDir()

	writable := filepath.Join(base, "writable")
	require.NoError(t, os.Mkdir(writable, 0o700))
	require.NoError(t, os.Chmod(writable, 0o777))

	target := filepath.Join(base, "target")
	require.NoError(t, os.Mkdir(target, 0o700))
	link := filepath.Join(base, "link")
	require.NoError(t, os.Symlink(target, link))

	file := filepath.Join(base, "file")
	require.NoError(t, os.WriteFile(file, nil, 0o600))

	readOnlyParent := filepath.Join(base, "readonly")
	require.NoError(t, os.Mkdir(readOnlyParent, 0o500))

	tests := []struct {
		name   string
		path   string
		errMsg string
	}{
		{name: "empty", path: "", errMsg: "directory path is empty"},
		{name: "writable by others", path: writable, errMsg: "lets other users write to it"},
		{name: "symlink", path: link, errMsg: "without following symlinks"},
		{name: "symlink with trailing slash", path: link + "/", errMsg: "without following symlinks"},
		{name: "regular file", path: file, errMsg: "without following symlinks"},
		{name: "parent is a file", path: filepath.Join(file, "keys"), errMsg: "not a directory"},
		{name: "cannot create", path: filepath.Join(readOnlyParent, "keys"), errMsg: "cannot create"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.name == "cannot create" && os.Geteuid() == 0 {
				t.Skip("root can create a directory in a read-only parent")
			}
			dir, err := openStorageDir(tt.path)
			require.ErrorContains(t, err, tt.errMsg)
			require.Nil(t, dir)
		})
	}

	entries, err := os.ReadDir(target)
	require.NoError(t, err)
	require.Empty(t, entries)
	requireMode(t, writable, 0o777)
}

func TestOpenStorageDirStaysBoundAfterPathIsReplaced(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the descriptor-bound path is only available on Linux")
	}
	base := t.TempDir()
	path := filepath.Join(base, "keys")
	dir := openTestStorageDir(t, path)

	other := filepath.Join(base, "other")
	require.NoError(t, os.Mkdir(other, 0o700))
	require.NoError(t, os.Rename(path, path+".held"))
	require.NoError(t, os.Symlink(other, path))

	require.NoError(t, os.WriteFile(filepath.Join(dir.path, "probe"), nil, 0o600))
	assert.FileExists(t, filepath.Join(path+".held", "probe"))
	assert.NoFileExists(t, filepath.Join(other, "probe"))
}

func TestOpenStorageDirWithoutProcFallsBackToCheckedPath(t *testing.T) {
	old := procSelfFD
	procSelfFD = filepath.Join(t.TempDir(), "missing")
	defer func() { procSelfFD = old }()

	base, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	path := filepath.Join(base, "keys")
	dir := openTestStorageDir(t, path)
	require.Equal(t, path, dir.path)

	shared := filepath.Join(base, "shared")
	require.NoError(t, os.Mkdir(shared, 0o700))
	require.NoError(t, os.Chmod(shared, 0o777))
	_, err = openStorageDir(filepath.Join(shared, "keys"))
	require.ErrorContains(t, err, "is writable by other users")

	sticky := filepath.Join(base, "sticky")
	require.NoError(t, os.Mkdir(sticky, 0o700))
	require.NoError(t, os.Chmod(sticky, 0o777|os.ModeSticky))
	openTestStorageDir(t, filepath.Join(sticky, "keys"))
}

func TestOpenStorageDirRefusesDirectoryOwnedByAnotherUser(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root owns the directory used here")
	}
	dir, err := openStorageDir("/")
	require.ErrorContains(t, err, "not by the Jaeger process user")
	require.Nil(t, dir)
}

func TestCheckAncestors(t *testing.T) {
	require.NoError(t, checkAncestors("/"))
	require.ErrorContains(t, checkAncestors(filepath.Join(t.TempDir(), "missing")), "cannot stat")
}

func TestInitializeSharesOneDirectoryForKeysAndValues(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "badger")
	f := NewFactory()
	f.Config.Ephemeral = false
	f.Config.Directories.Keys = dir
	f.Config.Directories.Values = dir + "/"
	require.NoError(t, f.Initialize(metrics.NullFactory, zap.NewNop()))
	require.Len(t, f.dirs, 2)
	require.NoError(t, f.Close())
	require.Nil(t, f.dirs)
	requireMode(t, dir, 0o700)
}

func TestInitializeClosesDirectoriesWhenBadgerFailsToOpen(t *testing.T) {
	dir := t.TempDir()
	f := NewFactory()
	f.Config.Ephemeral = false
	f.Config.ReadOnly = true
	f.Config.Directories.Keys = dir
	f.Config.Directories.Values = dir
	require.Error(t, f.Initialize(metrics.NullFactory, zap.NewNop()))
	require.Nil(t, f.dirs)
}

func TestInitializeRefusesDirectoryWritableByOthers(t *testing.T) {
	keys := filepath.Join(t.TempDir(), "keys")
	values := filepath.Join(t.TempDir(), "values")
	require.NoError(t, os.Mkdir(values, 0o700))
	require.NoError(t, os.Chmod(values, 0o777))

	f := NewFactory()
	f.Config.Ephemeral = false
	f.Config.Directories.Keys = keys
	f.Config.Directories.Values = values
	err := f.Initialize(metrics.NullFactory, zap.NewNop())
	require.ErrorContains(t, err, "cannot create values directory")
	require.Nil(t, f.dirs)

	entries, err := os.ReadDir(values)
	require.NoError(t, err)
	require.Empty(t, entries)
}
