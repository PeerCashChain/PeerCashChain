// Copyright 2026 The PeerCash authors
// This file is part of peercash, a fork of go-ethereum.
//
// peercash is free software: you can redistribute it and/or modify it under
// the terms of the GNU Lesser General Public License as published by the
// Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.

package randomx

import (
	"errors"
	"testing"
)

// TestEmbeddedMainnetBlock1Literal checks that the transcribed block-1 header
// hashes to the canonical hash. It is build-independent (no hasher needed), so
// it catches a typo in the literal even in a stub (non-randomx) CI run.
func TestEmbeddedMainnetBlock1Literal(t *testing.T) {
	if got := mainnetBlock1.Hash(); got != mainnetBlock1Hash {
		t.Fatalf("embedded mainnet block-1 header hash mismatch:\n have %s\n want %s", got.Hex(), mainnetBlock1Hash.Hex())
	}
}

// TestAssertProductionReadyDevChain verifies the guard is a no-op on dev chains
// regardless of build tag (the stub is allowed off the real networks).
func TestAssertProductionReadyDevChain(t *testing.T) {
	r := New(Config{PowMode: ModeNormal})
	defer r.Close()
	if err := r.AssertProductionReady(12345); err != nil {
		t.Fatalf("dev chain should be allowed, got: %v", err)
	}
}

// TestAssertProductionReadyRealNetwork exercises the mainnet/testnet gate. Its
// expectation depends on the build: a stub build must be refused, a real
// RandomX build must pass the block-1 seal self-check.
func TestAssertProductionReadyRealNetwork(t *testing.T) {
	r := New(Config{PowMode: ModeNormal})
	defer r.Close()

	for _, chainID := range []uint64{peerCashMainnetChainID, peerCashTestnetChainID} {
		err := r.AssertProductionReady(chainID)
		if usingStub {
			if !errors.Is(err, errStubOnRealNetwork) {
				t.Fatalf("chain %d: stub build must be refused, got: %v", chainID, err)
			}
		} else if err != nil {
			t.Fatalf("chain %d: real RandomX build must pass, got: %v", chainID, err)
		}
	}
}

// TestVerifyMainnetBlock1 runs the real-RandomX seal self-check. Skipped on the
// stub build, where it cannot reproduce the canonical digest by design.
func TestVerifyMainnetBlock1(t *testing.T) {
	if usingStub {
		t.Skip("stub build: cannot reproduce real RandomX seal")
	}
	r := New(Config{PowMode: ModeNormal})
	defer r.Close()
	if err := r.VerifyMainnetBlock1(); err != nil {
		t.Fatalf("mainnet block-1 seal self-check failed under randomx build: %v", err)
	}
}
