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
	"fmt"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// PeerCash network chain IDs. Duplicated here (rather than imported from
// params) deliberately: the build self-check must stand on its own and never
// create an import cycle, and these two values are frozen for the life of the
// chains. Keep in sync with params/config.go and CLAUDE.md.
const (
	peerCashMainnetChainID = 620156
	peerCashTestnetChainID = 563321
)

// errStubOnRealNetwork is returned by AssertProductionReady when a keccak-stub
// build (no `randomx` tag) is pointed at a real PeerCash network. Such a build
// computes keccak instead of RandomX, so it disagrees with the canonical chain
// on every seal and can never sync - exactly the 2026-10-09 "invalid mix
// digest" failure. The caller turns this into a fatal log.Crit.
var errStubOnRealNetwork = errors.New("randomx: this binary was built WITHOUT the 'randomx' tag (keccak stub hasher) and must not run a real PeerCash network - rebuild with `-tags randomx` and confirm `go version -m` shows build -tags=randomx")

// mainnetBlock1 is the canonical PeerCash mainnet block #1 header, frozen from
// rpc.peercash.io. It is embedded so any real-RandomX build can prove at
// startup that it computes genuine RandomX seals (VerifyMainnetBlock1): a stub
// or miscompiled hasher produces a different mix digest and the node refuses to
// start, instead of silently rejecting every block once on the network.
//
// Its RandomX epoch seed is the genesis hash (block 1 is in epoch 0, whose seed
// block is block 0), which is also its ParentHash.
var (
	mainnetBlock1Hash = common.HexToHash("0x22acdc2f874f5a19b0eab7a6929228bc6a1e661725f5a0b1b5b0b91fa3467600")

	mainnetBlock1 = &types.Header{
		ParentHash:  common.HexToHash("0x40574acbb80c928e5484f9d22672e85f2cb168235a0864c10e8f35bd57a55ff1"),
		UncleHash:   common.HexToHash("0x1dcc4de8dec75d7aab85b567b6ccd41ad312451b948a7413f0a142fd40d49347"),
		Coinbase:    common.HexToAddress("0x209e4ab359230de2197c9cef4674ada9558756ff"),
		Root:        common.HexToHash("0xf200b26d37651372ef0044a4fcf13243a009a0f1bd78945b52126abf3257aa8d"),
		TxHash:      common.HexToHash("0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421"),
		ReceiptHash: common.HexToHash("0x56e81f171bcc55a6ff8345e692c0f86e5b48e01b996cadc001622fb5e363b421"),
		Difficulty:  big.NewInt(0x400),
		Number:      big.NewInt(1),
		GasLimit:    0x1ca35ef,
		GasUsed:     0,
		Time:        0x6ac10c59,
		Extra:       common.FromHex("0xd883011105846765746888676f312e32342e30856c696e7578"),
		MixDigest:   common.HexToHash("0xd7ba7ebc717fd8e643fd9433cc9747ddc601eeb2015210b80205076c5d6f1e00"),
		Nonce:       types.EncodeNonce(0x556fa712c7e4923e),
		BaseFee:     big.NewInt(0x342770c0),
	}
)

// VerifySealWithSeed checks a header's RandomX proof-of-work using an explicitly
// supplied epoch seed (the hash bytes of the seed block), so a seal can be
// verified without a full local chain - e.g. by the standalone seal-check tool
// (cmd/peercash-sealcheck) against a remote RPC, or by the block-1 self-check.
// Use SeedBlockNumber to find which block's hash to pass as seed. Requires the
// verification hasher (ModeNormal).
func (r *RandomX) VerifySealWithSeed(header *types.Header, seed []byte) error {
	if r.config.PowMode != ModeNormal || r.hasher == nil {
		return errors.New("randomx: VerifySealWithSeed requires a ModeNormal engine with a verification hasher")
	}
	if header.Difficulty == nil || header.Difficulty.Sign() <= 0 {
		return errInvalidDifficulty
	}
	input := sealInput(r.SealHash(header), header.Nonce.Uint64())

	r.lock.Lock()
	digest := r.hasher.Hash(seed, input)
	r.lock.Unlock()

	if header.MixDigest != digest {
		return fmt.Errorf("%w: computed %s != header %s", errInvalidMixDigest, digest.Hex(), header.MixDigest.Hex())
	}
	if !meetsTarget(digest, header.Difficulty) {
		return errInvalidPoW
	}
	return nil
}

// VerifyMainnetBlock1 recomputes the RandomX seal of the embedded mainnet
// block-1 header and checks it against the header's recorded mix digest and
// difficulty target. It returns an error if the engine's hasher does not
// reproduce the canonical seal, which happens when the keccak stub is compiled
// in or the RandomX library is the wrong version / miscompiled.
//
// It also asserts the embedded header hashes to the known block-1 hash, so a
// typo in the literal above fails loudly here rather than silently weakening
// the check. Requires the verification hasher, i.e. ModeNormal.
func (r *RandomX) VerifyMainnetBlock1() error {
	// Sanity-check the embedded literal itself: if any field was transcribed
	// wrong, the header hash won't match and the seal check below would be
	// meaningless.
	if got := mainnetBlock1.Hash(); got != mainnetBlock1Hash {
		return fmt.Errorf("randomx: embedded mainnet block-1 header hash mismatch: have %s, want %s (bad literal)", got.Hex(), mainnetBlock1Hash.Hex())
	}
	// block 1 is in epoch 0, so its RandomX key is the genesis (block 0) hash,
	// which equals its ParentHash.
	if err := r.VerifySealWithSeed(mainnetBlock1, mainnetBlock1.ParentHash.Bytes()); err != nil {
		return fmt.Errorf("randomx: mainnet block-1 seal self-check FAILED (not real RandomX?): %w", err)
	}
	return nil
}

// AssertProductionReady is the release safety gate invoked when a RandomX
// engine is wired to a chain. It enforces two guarantees before the node is
// allowed to run a real PeerCash network (mainnet or testnet):
//
//	(a) the binary was built with real RandomX, not the keccak stub; and
//	(b) that RandomX implementation reproduces the canonical mainnet block-1
//	    seal (so a wrong/broken library is caught too).
//
// On any other chain ID (private dev nets) it is a no-op: the stub is allowed
// there, which is its whole purpose. The caller treats a returned error as
// fatal (log.Crit), so the node refuses to start rather than failing silently
// on the network.
func (r *RandomX) AssertProductionReady(chainID uint64) error {
	isRealNetwork := chainID == peerCashMainnetChainID || chainID == peerCashTestnetChainID
	if !isRealNetwork {
		return nil
	}
	if usingStub {
		return errStubOnRealNetwork
	}
	// Faker engines (tests/dev) have no verification hasher and never run a
	// real network through this path in practice; skip the seal self-check.
	if r.config.PowMode != ModeNormal {
		return nil
	}
	return r.VerifyMainnetBlock1()
}
