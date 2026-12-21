// Copyright (c) 2021 The Jaeger Authors.
// Copyright 2021 The Prometheus Authors.
// SPDX-License-Identifier: Apache-2.0

package gzipfs

import (
	"compress/gzip"
	"io"
	"io/fs"
	"sync"
	"time"
)

const suffix = ".gz"

type file struct {
	file    fs.File
	content []byte
	offset  int
}

type fileInfo struct {
	info fs.FileInfo
	size int64
}

func (f file) Stat() (fs.FileInfo, error) {
	stat, err := f.file.Stat()
	if err != nil {
		return nil, err
	}
	return fileInfo{
		info: stat,
		size: int64(len(f.content)),
	}, nil
}

func (f *file) Read(buf []byte) (int, error) {
	if len(buf) > len(f.content)-f.offset {
		buf = buf[0:len(f.content[f.offset:])]
	}

	n := copy(buf, f.content[f.offset:])
	if n == len(f.content)-f.offset {
		return n, io.EOF
	}
	f.offset += n
	return n, nil
}

func (f file) Close() error {
	return f.file.Close()
}

func (fi fileInfo) Name() string {
	name := fi.info.Name()
	return name[:len(name)-len(suffix)]
}

func (fi fileInfo) Size() int64 { return fi.size }

func (fi fileInfo) Mode() fs.FileMode { return fi.info.Mode() }

func (fi fileInfo) ModTime() time.Time { return fi.info.ModTime() }

func (fi fileInfo) IsDir() bool { return fi.info.IsDir() }

func (fileInfo) Sys() any { return nil }

// New wraps underlying fs that is expected to contain gzipped files
// and presents an unzipped view of it.
//
// The underlying fs must be immutable (e.g. embed.FS): each gzipped file is
// decompressed once on first open and the result is shared by all later opens.
func New(fileSys fs.FS) fs.FS {
	return fileSystem{fs: fileSys, cache: &sync.Map{}}
}

type fileSystem struct {
	fs    fs.FS
	cache *sync.Map // name of gzipped file -> *decompressed
}

type decompressed struct {
	mu      sync.Mutex
	loaded  bool
	content []byte
}

func (d *decompressed) load(r io.Reader) ([]byte, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.loaded {
		return d.content, nil
	}

	gr, err := gzip.NewReader(r)
	if err != nil {
		return nil, err
	}
	defer gr.Close()

	c, err := io.ReadAll(gr)
	if err != nil {
		return nil, err
	}
	d.content = c
	d.loaded = true
	return c, nil
}

func (cfs fileSystem) Open(path string) (fs.File, error) {
	var f fs.File
	f, err := cfs.fs.Open(path)
	if err == nil {
		return f, nil
	}

	gzPath := path + suffix
	f, err = cfs.fs.Open(gzPath)
	if err != nil {
		return f, err
	}

	// Cache entries are only created for files that exist, so the cache is
	// bounded by the contents of the underlying fs.
	entry, _ := cfs.cache.LoadOrStore(gzPath, &decompressed{})
	c, err := entry.(*decompressed).load(f)
	if err != nil {
		return f, err
	}

	return &file{
		file:    f,
		content: c,
	}, nil
}
