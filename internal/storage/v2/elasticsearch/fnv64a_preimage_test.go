// Copyright (c) 2026 The Jaeger Authors.
// SPDX-License-Identifier: Apache-2.0

package elasticsearch

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// FNV-1a 64-bit, matching hash/fnv sum64a.Write (Go 1.27 fnv.go).
// The span document id hashes the marshaled JSON with this function, and the
// bytes below are the ones a JSON string can contain without encoding/json
// rewriting them (htmlSafeSet in encoding/json/tables.go).
const (
	fnvOffset64 = 14695981039346656037
	fnvPrime64  = 1099511628211
	fnvEmpty    = ^uint64(0)
	fnvRecSize  = 13
)

var (
	fnvAlphabet []byte
	fnvInvPrime uint64
)

func init() {
	for b := 0; b < 128; b++ {
		if b < 32 || b == '"' || b == '\\' || b == '<' || b == '>' || b == '&' {
			continue
		}
		fnvAlphabet = append(fnvAlphabet, byte(b))
	}
	fnvInvPrime = fnvPrime64
	for i := 0; i < 6; i++ {
		fnvInvPrime *= 2 - fnvPrime64*fnvInvPrime
	}
	if fnvInvPrime*fnvPrime64 != 1 {
		panic("fnv prime has no inverse mod 2^64")
	}
}

func fnv64a(data []byte) uint64 {
	h := uint64(fnvOffset64)
	for _, c := range data {
		h ^= uint64(c)
		h *= fnvPrime64
	}
	return h
}

func fnvStep(h uint64, c byte) uint64 {
	h ^= uint64(c)
	h *= fnvPrime64
	return h
}

func fnvRewindByte(h uint64, c byte) uint64 {
	return (h * fnvInvPrime) ^ uint64(c)
}

func fnvRewind(h uint64, suffix []byte) uint64 {
	for i := len(suffix) - 1; i >= 0; i-- {
		h = fnvRewindByte(h, suffix[i])
	}
	return h
}

func TestFNV64aMatchesHashPackage(t *testing.T) {
	msg := []byte(`{"operationName":"submitPayment","note":"paid"}`)
	sum := fnv.New64a()
	_, _ = sum.Write(msg)
	if got, want := fnv64a(msg), sum.Sum64(); got != want {
		t.Fatalf("fnv64a = %x, hash/fnv = %x", got, want)
	}
	h := fnv64a(msg[:10])
	for _, c := range msg[10:] {
		h = fnvStep(h, c)
	}
	if h != fnv64a(msg) {
		t.Fatal("fnvStep does not continue hash/fnv")
	}
	if back := fnvRewind(h, msg[10:]); back != fnv64a(msg[:10]) {
		t.Fatal("fnvRewind does not invert fnvStep")
	}
}

// fnvSecondPreimage returns a string of JSON-safe bytes such that
// fnv64a(prefix + string + suffix) == target. prefixHash is fnv64a(prefix)
// and the target is the FNV-64a of some other document.
func fnvSecondPreimage(prefixHash, target uint64, suffix []byte) (string, error) {
	want := fnvRewind(target, suffix)
	dir, err := os.MkdirTemp("", "fnv64a-preimage-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)

	bwd := filepath.Join(dir, "bwd")
	fmt.Fprintf(os.Stderr, "fnv second preimage: writing backward half into %s\n", bwd)
	started := time.Now()
	if err := fnvWriteHalf(bwd, want, true); err != nil {
		return "", err
	}
	fmt.Fprintf(os.Stderr, "fnv second preimage: backward half in %s\n", time.Since(started).Round(time.Second))

	// An extra leading byte changes only the forward start, so a miss retries
	// against the same backward half.
	for attempt := 0; attempt < 4; attempt++ {
		start := prefixHash
		lead := ""
		if attempt > 0 {
			b := fnvAlphabet[attempt]
			start = fnvStep(start, b)
			lead = string([]byte{b})
		}
		fwd := filepath.Join(dir, "fwd")
		if err := os.RemoveAll(fwd); err != nil {
			return "", err
		}
		fmt.Fprintf(os.Stderr, "fnv second preimage: attempt %d forward half\n", attempt+1)
		if err := fnvWriteHalf(fwd, start, false); err != nil {
			return "", err
		}
		fwdIdx, bwdIdx, ok, err := fnvIntersect(fwd, bwd)
		if err != nil {
			return "", err
		}
		if !ok {
			continue
		}
		got := lead + fnvDecode(fwdIdx) + fnvDecode(bwdIdx)
		check := start
		if attempt > 0 {
			check = prefixHash
		}
		h := check
		for i := 0; i < len(got); i++ {
			h = fnvStep(h, got[i])
		}
		if h != want {
			return "", fmt.Errorf("meet produced %q but the hash state was %x, want %x", got, h, want)
		}
		fmt.Fprintf(os.Stderr, "fnv second preimage: found %d-byte witness in %s\n", len(got), time.Since(started).Round(time.Second))
		return got, nil
	}
	return "", fmt.Errorf("no FNV-64a second preimage in %d attempts", 4)
}

func fnvDecode(idx uint64) string {
	n := uint64(len(fnvAlphabet))
	var b [5]byte
	for i := 4; i >= 0; i-- {
		b[i] = fnvAlphabet[idx%n]
		idx /= n
	}
	return string(b[:])
}

func fnvPack(d0, d1, d2, d3, d4 int) uint64 {
	n := uint64(len(fnvAlphabet))
	v := uint64(d0)
	v = v*n + uint64(d1)
	v = v*n + uint64(d2)
	v = v*n + uint64(d3)
	v = v*n + uint64(d4)
	return v
}

func fnvWriteHalf(root string, state uint64, backward bool) error {
	// Buffered so a worker that stops on an I/O error cannot stall the sender.
	jobs := make(chan int, len(fnvAlphabet))
	errCh := make(chan error, 1)
	var wg sync.WaitGroup
	var written atomic.Uint64
	workers := runtime.GOMAXPROCS(0)
	if workers > len(fnvAlphabet) {
		workers = len(fnvAlphabet)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			sw := &fnvShard{worker: worker, root: root}
			defer sw.close()
			var rec [fnvRecSize]byte
			for d0 := range jobs {
				select {
				case err := <-errCh:
					errCh <- err
					return
				default:
				}
				var n uint64
				var err error
				if backward {
					n, err = fnvBackward(sw, state, d0, rec[:])
				} else {
					n, err = fnvForward(sw, state, d0, rec[:])
				}
				if err != nil {
					select {
					case errCh <- err:
					default:
					}
					return
				}
				written.Add(n)
			}
		}(w)
	}
	for d := 0; d < len(fnvAlphabet); d++ {
		jobs <- d
	}
	close(jobs)
	wg.Wait()
	select {
	case err := <-errCh:
		return err
	default:
	}
	want := uint64(1)
	for i := 0; i < 5; i++ {
		want *= uint64(len(fnvAlphabet))
	}
	if got := written.Load(); got != want {
		return fmt.Errorf("%s wrote %d states, want %d", root, got, want)
	}
	return nil
}

func fnvPutRec(rec []byte, hash, index uint64) {
	binary.LittleEndian.PutUint64(rec[:8], hash)
	rec[8] = byte(index)
	rec[9] = byte(index >> 8)
	rec[10] = byte(index >> 16)
	rec[11] = byte(index >> 24)
	rec[12] = byte(index >> 32)
}

func fnvForward(sw *fnvShard, start uint64, d0 int, rec []byte) (uint64, error) {
	alpha := fnvAlphabet
	n := len(alpha)
	s0 := fnvStep(start, alpha[d0])
	var count uint64
	for d1 := 0; d1 < n; d1++ {
		s1 := fnvStep(s0, alpha[d1])
		for d2 := 0; d2 < n; d2++ {
			s2 := fnvStep(s1, alpha[d2])
			for d3 := 0; d3 < n; d3++ {
				s3 := fnvStep(s2, alpha[d3])
				for d4 := 0; d4 < n; d4++ {
					mid := fnvStep(s3, alpha[d4])
					fnvPutRec(rec, mid, fnvPack(d0, d1, d2, d3, d4))
					if err := sw.add(int(mid>>56), rec); err != nil {
						return count, err
					}
					count++
				}
			}
		}
	}
	return count, nil
}

func fnvBackward(sw *fnvShard, want uint64, d4 int, rec []byte) (uint64, error) {
	alpha := fnvAlphabet
	n := len(alpha)
	// d4 is the last byte of the half. Inverting it is the first rewind.
	s4 := fnvRewindByte(want, alpha[d4])
	var count uint64
	for d3 := 0; d3 < n; d3++ {
		s3 := fnvRewindByte(s4, alpha[d3])
		for d2 := 0; d2 < n; d2++ {
			s2 := fnvRewindByte(s3, alpha[d2])
			for d1 := 0; d1 < n; d1++ {
				s1 := fnvRewindByte(s2, alpha[d1])
				for d0 := 0; d0 < n; d0++ {
					mid := fnvRewindByte(s1, alpha[d0])
					fnvPutRec(rec, mid, fnvPack(d0, d1, d2, d3, d4))
					if err := sw.add(int(mid>>56), rec); err != nil {
						return count, err
					}
					count++
				}
			}
		}
	}
	return count, nil
}

type fnvShard struct {
	worker int
	root   string
	bufs   [256][]byte
	files  [256]*os.File
	bw     [256]*bufio.Writer
}

func (s *fnvShard) add(bucket int, rec []byte) error {
	s.bufs[bucket] = append(s.bufs[bucket], rec...)
	if len(s.bufs[bucket]) >= 1<<20 {
		return s.flush(bucket)
	}
	return nil
}

func (s *fnvShard) flush(bucket int) error {
	if len(s.bufs[bucket]) == 0 {
		return nil
	}
	if s.bw[bucket] == nil {
		dir := filepath.Join(s.root, fmt.Sprintf("%02x", bucket))
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		f, err := os.Create(filepath.Join(dir, fmt.Sprintf("w%d", s.worker)))
		if err != nil {
			return err
		}
		s.files[bucket] = f
		s.bw[bucket] = bufio.NewWriterSize(f, 1<<20)
	}
	if _, err := s.bw[bucket].Write(s.bufs[bucket]); err != nil {
		return err
	}
	s.bufs[bucket] = s.bufs[bucket][:0]
	return nil
}

func (s *fnvShard) close() {
	for i := 0; i < 256; i++ {
		_ = s.flush(i)
		if s.bw[i] != nil {
			_ = s.bw[i].Flush()
			_ = s.files[i].Close()
		}
	}
}

func fnvIntersect(fwdRoot, bwdRoot string) (fwdIdx, bwdIdx uint64, ok bool, err error) {
	for bucket := 0; bucket < 256; bucket++ {
		name := fmt.Sprintf("%02x", bucket)
		table, n, err := fnvLoadBucket(filepath.Join(fwdRoot, name))
		if err != nil {
			return 0, 0, false, err
		}
		if n == 0 {
			continue
		}
		var foundF, foundB uint64
		hit := false
		err = fnvReadBucket(filepath.Join(bwdRoot, name), func(hash, index uint64) bool {
			if v, exists := table.get(hash); exists {
				foundF = v
				foundB = index
				hit = true
				return false
			}
			return true
		})
		if err != nil {
			return 0, 0, false, err
		}
		if hit {
			return foundF, foundB, true, nil
		}
		if bucket%32 == 0 {
			fmt.Fprintf(os.Stderr, "fnv second preimage: intersected %d/256 buckets\n", bucket)
		}
	}
	return 0, 0, false, nil
}

type fnvTable struct {
	mask uint64
	keys []uint64
	vals []uint64
}

func fnvLoadBucket(dir string) (*fnvTable, int, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, 0, nil
		}
		return nil, 0, err
	}
	var n int
	for _, e := range entries {
		info, err := e.Info()
		if err != nil {
			return nil, 0, err
		}
		if info.Size()%fnvRecSize != 0 {
			return nil, 0, fmt.Errorf("%s size %d is not a multiple of %d", e.Name(), info.Size(), fnvRecSize)
		}
		n += int(info.Size() / fnvRecSize)
	}
	if n == 0 {
		return nil, 0, nil
	}
	size := 1
	for size < n*2 {
		size *= 2
	}
	table := &fnvTable{
		mask: uint64(size - 1),
		keys: make([]uint64, size),
		vals: make([]uint64, size),
	}
	for i := range table.vals {
		table.vals[i] = fnvEmpty
	}
	err = fnvReadBucket(dir, func(hash, index uint64) bool {
		table.put(hash, index)
		return true
	})
	if err != nil {
		return nil, 0, err
	}
	return table, n, nil
}

func (t *fnvTable) put(k, v uint64) {
	i := k & t.mask
	for t.vals[i] != fnvEmpty {
		if t.keys[i] == k {
			return
		}
		i = (i + 1) & t.mask
	}
	t.keys[i] = k
	t.vals[i] = v
}

func (t *fnvTable) get(k uint64) (uint64, bool) {
	i := k & t.mask
	for {
		if t.vals[i] == fnvEmpty {
			return 0, false
		}
		if t.keys[i] == k {
			return t.vals[i], true
		}
		i = (i + 1) & t.mask
	}
}

func fnvReadBucket(dir string, fn func(hash, index uint64) bool) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	buf := make([]byte, fnvRecSize)
	for _, e := range entries {
		f, err := os.Open(filepath.Join(dir, e.Name()))
		if err != nil {
			return err
		}
		r := bufio.NewReaderSize(f, 1<<20)
		for {
			_, err := io.ReadFull(r, buf)
			if err == io.EOF {
				break
			}
			if err != nil {
				f.Close()
				return err
			}
			hash := binary.LittleEndian.Uint64(buf[:8])
			index := uint64(buf[8]) | uint64(buf[9])<<8 | uint64(buf[10])<<16 | uint64(buf[11])<<24 | uint64(buf[12])<<32
			if !fn(hash, index) {
				f.Close()
				return nil
			}
		}
		if err := f.Close(); err != nil {
			return err
		}
	}
	return nil
}
