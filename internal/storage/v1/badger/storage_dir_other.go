// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

//go:build !unix

package badger

import (
	"errors"
	"os"
	"path/filepath"
)

type storageDir struct {
	path string
}

func openStorageDir(path string) (*storageDir, error) {
	if path == "" {
		return nil, errors.New("directory path is empty")
	}
	path = filepath.Clean(path)
	if err := os.MkdirAll(path, 0o700); err != nil {
		return nil, err
	}
	return &storageDir{path: path}, nil
}

func (d *storageDir) sameDirectory(other *storageDir) bool {
	return d.path == other.path
}

func (*storageDir) close() error {
	return nil
}
