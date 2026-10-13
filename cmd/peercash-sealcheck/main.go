// Copyright 2026 The PeerCash authors
// This file is part of peercash, a fork of go-ethereum.
//
// peercash is free software: you can redistribute it and/or modify it under
// the terms of the GNU Lesser General Public License as published by the
// Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.

// Command peercash-sealcheck is a read-only release-verification tool. It
// fetches block headers from a PeerCash RPC endpoint and re-verifies their
// RandomX proof-of-work seals locally, using the same engine the node uses.
//
// Its purpose is to catch a stub / miscompiled / wrong-library build BEFORE it
// is handed to users: build it with the exact same `-tags randomx` toolchain as
// a release binary and run it against rpc.peercash.io. If it reports PASS for
// the canonical blocks, that toolchain computes real RandomX. A build missing
// `-tags randomx` (the keccak stub) will instead report FAIL on every block.
//
// It never writes anything, never touches a datadir, and only makes read-only
// eth_getBlockByNumber calls. Build:
//
//	go build -tags randomx ./cmd/peercash-sealcheck
//
// Run (defaults shown):
//
//	peercash-sealcheck -rpc https://rpc.peercash.io -blocks 1,2048,68047
package main

import (
	"context"
	"flag"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/ethereum/go-ethereum/consensus/randomx"
	"github.com/ethereum/go-ethereum/ethclient"
)

func main() {
	rpcURL := flag.String("rpc", "https://rpc.peercash.io", "PeerCash JSON-RPC endpoint to verify against")
	blocksCSV := flag.String("blocks", "1,2048,68047", "comma-separated block numbers to seal-check")
	timeout := flag.Duration("timeout", 30*time.Second, "per-request timeout")
	flag.Parse()

	blocks, err := parseBlocks(*blocksCSV)
	if err != nil {
		fmt.Fprintf(os.Stderr, "invalid -blocks: %v\n", err)
		os.Exit(2)
	}

	cl, err := ethclient.Dial(*rpcURL)
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to connect to %s: %v\n", *rpcURL, err)
		os.Exit(2)
	}
	defer cl.Close()

	// ModeNormal builds the real verification hasher. On a stub build this is
	// keccak and every seal check below will FAIL, which is exactly the signal
	// we want. Dev/faker modes are not used here.
	engine := randomx.New(randomx.Config{PowMode: randomx.ModeNormal})
	defer engine.Close()

	ctx := context.Background()
	failures := 0
	for _, n := range blocks {
		if err := checkBlock(ctx, cl, engine, n, *timeout); err != nil {
			fmt.Printf("FAIL  block %-10d %v\n", n, err)
			failures++
			continue
		}
		fmt.Printf("PASS  block %-10d seal verified\n", n)
	}

	if failures > 0 {
		fmt.Printf("\n%d/%d seal checks FAILED - do NOT ship this build\n", failures, len(blocks))
		os.Exit(1)
	}
	fmt.Printf("\nall %d seal checks passed\n", len(blocks))
}

// checkBlock fetches block n and its RandomX seed block from the RPC and
// verifies n's seal locally.
func checkBlock(ctx context.Context, cl *ethclient.Client, engine *randomx.RandomX, n uint64, timeout time.Duration) error {
	hctx, cancel := context.WithTimeout(ctx, timeout)
	header, err := cl.HeaderByNumber(hctx, new(big.Int).SetUint64(n))
	cancel()
	if err != nil {
		return fmt.Errorf("fetch header: %w", err)
	}
	// The RandomX epoch seed for block n is the hash of its seed block.
	seedNum := randomx.SeedBlockNumber(n)
	sctx, cancel := context.WithTimeout(ctx, timeout)
	seedHeader, err := cl.HeaderByNumber(sctx, new(big.Int).SetUint64(seedNum))
	cancel()
	if err != nil {
		return fmt.Errorf("fetch seed block %d: %w", seedNum, err)
	}
	seed := seedHeader.Hash()
	return engine.VerifySealWithSeed(header, seed.Bytes())
}

// parseBlocks parses a comma-separated list of block numbers.
func parseBlocks(csv string) ([]uint64, error) {
	parts := strings.Split(csv, ",")
	out := make([]uint64, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		n, err := strconv.ParseUint(p, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", p, err)
		}
		out = append(out, n)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no block numbers given")
	}
	return out, nil
}
