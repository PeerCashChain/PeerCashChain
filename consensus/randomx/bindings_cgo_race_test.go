//go:build randomx

// Copyright 2024 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

package randomx

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestDatasetHasherConcurrentRekey reproduces the use-after-free that a
// full-memory (fast-mode) miner hits when the epoch seed key changes: one
// mining thread rebuilds the process-wide dataset (freeing the old one) while
// other threads are still hashing against it. Before the RWMutex + generation
// fix in bindings_cgo.go, this segfaulted; now the rebuild blocks until no VM is
// reading. The failure mode is a crash, so merely completing is the assertion;
// running it under -race additionally proves the dataset pointer accesses are
// synchronized.
//
// It is slow and memory-hungry (it builds the ~2.3 GiB dataset several times),
// so it is skipped under -short. Run explicitly with:
//
//	go test -tags randomx -run ConcurrentRekey -v ./consensus/randomx/
func TestDatasetHasherConcurrentRekey(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping full-memory dataset rebuild stress test in -short mode")
	}

	const workers = 4
	keyA := []byte("peercash-epoch-seed-key-AAAAAAAA")
	keyB := []byte("peercash-epoch-seed-key-BBBBBBBB")

	hashers := make([]Hasher, workers)
	for i := range hashers {
		hashers[i] = newHasher(true) // full-memory hashers share one dataset
	}
	defer func() {
		for _, h := range hashers {
			h.Close()
		}
	}()

	var (
		wg     sync.WaitGroup
		stop   atomic.Bool
		curKey atomic.Pointer[[]byte]
	)
	curKey.Store(&keyA)

	input := make([]byte, 43) // matches sealInput's 43-byte layout
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func(h Hasher) {
			defer wg.Done()
			for !stop.Load() {
				k := *curKey.Load()
				_ = h.Hash(k, input) // must never read a freed dataset
			}
		}(hashers[i])
	}

	// Flip the seed key a couple of times to force dataset rebuilds while the
	// workers above are actively hashing across the change.
	for r, k := 0, []*[]byte{&keyB, &keyA}; r < len(k); r++ {
		time.Sleep(1500 * time.Millisecond)
		curKey.Store(k[r])
	}
	time.Sleep(1500 * time.Millisecond)

	stop.Store(true)
	wg.Wait()
}
