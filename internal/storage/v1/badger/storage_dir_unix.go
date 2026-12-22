// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package badger

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// procSelfFD is where Linux exposes the process's open descriptors as paths.
// A variable so that tests can exercise the fallback for systems without it.
var procSelfFD = "/proc/self/fd"

// storageDir is a Badger directory that was opened once, checked through the
// open descriptor, and is handed to Badger by a path bound to that descriptor.
type storageDir struct {
	file *os.File
	path string
	dev  uint64
	ino  uint64
}

// openStorageDir opens (creating it if missing) a directory that will hold
// Badger files. It refuses a symlink, a directory owned by another user, and
// a directory other users can write to, and it makes the directory mode 0700.
// Every check runs on the open descriptor, so replacing the path afterwards
// does not change which directory Badger writes to.
func openStorageDir(path string) (*storageDir, error) {
	if path == "" {
		return nil, errors.New("directory path is empty")
	}
	path = filepath.Clean(path)
	fd, err := openDirNoFollow(path)
	if errors.Is(err, unix.ENOENT) {
		if mkErr := os.MkdirAll(filepath.Dir(path), 0o700); mkErr != nil {
			return nil, mkErr
		}
		if mkErr := unix.Mkdir(path, 0o700); mkErr != nil && !errors.Is(mkErr, unix.EEXIST) {
			return nil, fmt.Errorf("cannot create %s: %w", path, mkErr)
		}
		fd, err = openDirNoFollow(path)
	}
	if err != nil {
		return nil, fmt.Errorf("cannot open %s as a directory without following symlinks: %w", path, err)
	}
	dir := &storageDir{file: os.NewFile(uintptr(fd), path)}
	if err = dir.secure(path); err != nil {
		_ = dir.close()
		return nil, err
	}
	if dir.path, err = dir.boundPath(path); err != nil {
		_ = dir.close()
		return nil, err
	}
	return dir, nil
}

func openDirNoFollow(path string) (int, error) {
	for {
		fd, err := unix.Open(path, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if !errors.Is(err, unix.EINTR) {
			return fd, err
		}
	}
}

func (d *storageDir) secure(path string) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(d.file.Fd()), &st); err != nil {
		return fmt.Errorf("cannot stat %s: %w", path, err)
	}
	if int(st.Uid) != os.Geteuid() {
		return fmt.Errorf("refusing to use %s: owned by uid %d, not by the Jaeger process user (uid %d)", path, st.Uid, os.Geteuid())
	}
	if st.Mode&0o022 != 0 {
		return fmt.Errorf("refusing to use %s: mode %#o lets other users write to it", path, st.Mode&0o7777)
	}
	if st.Mode&0o7777 != 0o700 {
		if err := unix.Fchmod(int(d.file.Fd()), 0o700); err != nil {
			return fmt.Errorf("cannot restrict %s to mode 0700: %w", path, err)
		}
	}
	d.dev = uint64(st.Dev) //nolint:unconvert // Dev is not uint64 on every unix
	d.ino = uint64(st.Ino) //nolint:unconvert // Ino is not uint64 on every unix
	return nil
}

// boundPath returns a path that resolves to the directory d holds. On Linux
// that is the descriptor's entry under /proc/self/fd, which keeps pointing at
// the same directory however the original path changes. Elsewhere it is the
// original path, accepted only when no other user can rename or replace any
// directory on the way to it.
func (d *storageDir) boundPath(path string) (string, error) {
	fdPath := fmt.Sprintf("%s/%d", procSelfFD, d.file.Fd())
	if d.sameAs(fdPath, unix.Stat) {
		return fdPath, nil
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return "", fmt.Errorf("cannot resolve the parent of %s: %w", path, err)
	}
	if err := checkAncestors(parent); err != nil {
		return "", fmt.Errorf("refusing to use %s: %w", path, err)
	}
	resolved := filepath.Join(parent, filepath.Base(abs))
	if !d.sameAs(resolved, unix.Lstat) {
		return "", fmt.Errorf("refusing to use %s: it changed while it was being opened", path)
	}
	return resolved, nil
}

func (d *storageDir) sameAs(path string, stat func(string, *unix.Stat_t) error) bool {
	var st unix.Stat_t
	if err := stat(path, &st); err != nil {
		return false
	}
	return uint64(st.Dev) == d.dev && uint64(st.Ino) == d.ino //nolint:unconvert // see secure
}

// checkAncestors requires every directory from dir up to the root to be owned
// by root or the process user, and not writable by other users unless the
// sticky bit stops them from renaming entries they do not own.
func checkAncestors(dir string) error {
	for {
		var st unix.Stat_t
		if err := unix.Lstat(dir, &st); err != nil {
			return fmt.Errorf("cannot stat %s: %w", dir, err)
		}
		if st.Uid != 0 && int(st.Uid) != os.Geteuid() {
			return fmt.Errorf("%s is owned by uid %d", dir, st.Uid)
		}
		if st.Mode&0o022 != 0 && st.Mode&unix.S_ISVTX == 0 {
			return fmt.Errorf("%s is writable by other users", dir)
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return nil
		}
		dir = parent
	}
}

func (d *storageDir) sameDirectory(other *storageDir) bool {
	return d.dev == other.dev && d.ino == other.ino
}

func (d *storageDir) close() error {
	return d.file.Close()
}
