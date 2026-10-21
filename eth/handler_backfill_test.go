// Copyright 2026 The Ducros authors
// This file is part of duchain, a fork of go-ethereum.
//
// duchain is free software: you can redistribute it and/or modify it under
// the terms of the GNU Lesser General Public License as published by the
// Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.

package eth

import (
	"context"
	"errors"
	"log/slog"
	"math/big"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/ethash"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/rawdb"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/ethconfig"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/ethdb"
	"github.com/ethereum/go-ethereum/ethdb/pebble"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
)

// These tests cover the incident fixes A-D (deep/stale gossip admission, common
// ancestor error handling + depth guard, already-canonical skip, and the
// backfill watchdog). They are pure in-process Go tests: an in-memory chain and
// an ethash faker engine stand in for the RandomX engine (the admission and
// sync policy under test is engine-independent), and header sources are
// injected so no p2p is needed. No node process, datadir, or network is touched.

// randomXChainConfig is a copy of the test chain config with an (empty) RandomX
// section so the RandomX code paths engage (the gossip gate in handleNewBlock
// and the TD fork choice in writeBlockAndSetHead). The empty treasury config
// makes the fee-split logic a no-op, which is fine for the empty blocks here.
func randomXChainConfig() *params.ChainConfig {
	cfg := *params.TestChainConfig
	cfg.RandomX = &params.RandomXConfig{}
	return &cfg
}

// randomXGenesis is the shared genesis for the main chain and for generated
// side forks, so their ancestors (and genesis hash) match exactly. testAddr is
// funded so a side fork can carry a state-changing transaction.
func randomXGenesis() *core.Genesis {
	return &core.Genesis{
		Config:  randomXChainConfig(),
		BaseFee: big.NewInt(params.InitialBaseFee),
		Alloc:   types.GenesisAlloc{testAddr: {Balance: new(big.Int).Lsh(big.NewInt(1), 96)}},
	}
}

// randomXTestChain builds an empty-block chain whose config advertises RandomX
// under the given state scheme. It returns the chain, the canonical blocks
// [1..n], and the backing database (needed to construct a handler).
func randomXTestChain(t *testing.T, n int, scheme string) (*core.BlockChain, []*types.Block, ethdb.Database) {
	t.Helper()
	gspec := randomXGenesis()
	engine := ethash.NewFullFaker()
	db := rawdb.NewMemoryDatabase()
	chain, err := core.NewBlockChain(db, gspec, engine, core.DefaultConfig().WithStateScheme(scheme).WithNoAsyncFlush(true))
	if err != nil {
		t.Fatalf("failed to create chain: %v", err)
	}
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, engine, n, func(i int, b *core.BlockGen) {})
	if _, err := chain.InsertChain(blocks); err != nil {
		t.Fatalf("failed to insert %d blocks: %v", n, err)
	}
	return chain, blocks, db
}

// randomXFreezerChain is like randomXTestChain but backed by a persistent
// pebble + ancient-freezer database in a temp dir. The freezer is what makes
// pathdb state history (and therefore triedb.Recover) available, which is
// required to reproduce the exact "Truncating from head" rewind seen in the
// incident - a pure in-memory db has no state freezer, so deep states are
// neither live nor recoverable. The datadir is a throwaway t.TempDir(); no node
// process, port, or real datadir is involved.
func randomXFreezerChain(t *testing.T, n int, scheme string) (*core.BlockChain, []*types.Block, ethdb.Database) {
	t.Helper()
	datadir := t.TempDir()
	pdb, err := pebble.New(datadir, 0, 0, "", false)
	if err != nil {
		t.Fatalf("failed to create pebble db: %v", err)
	}
	db, err := rawdb.Open(pdb, rawdb.OpenOptions{Ancient: filepath.Join(datadir, "ancient")})
	if err != nil {
		t.Fatalf("failed to open freezer db: %v", err)
	}
	gspec := randomXGenesis()
	engine := ethash.NewFullFaker()
	chain, err := core.NewBlockChain(db, gspec, engine, core.DefaultConfig().WithStateScheme(scheme).WithNoAsyncFlush(true))
	if err != nil {
		db.Close()
		t.Fatalf("failed to create chain: %v", err)
	}
	t.Cleanup(func() { chain.Stop(); db.Close() })
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, engine, n, func(i int, b *core.BlockGen) {})
	if _, err := chain.InsertChain(blocks); err != nil {
		t.Fatalf("failed to insert %d blocks: %v", n, err)
	}
	return chain, blocks, db
}

// makeHandler builds a handler around an existing chain + db for tests, without
// starting any background loops (newHandler starts none; Start does).
func makeHandler(t *testing.T, chain *core.BlockChain, db ethdb.Database) *handler {
	t.Helper()
	txpool := newTestTxPool()
	h, err := newHandler(&handlerConfig{
		Database:   db,
		Chain:      chain,
		TxPool:     txpool,
		BlobPool:   txpool,
		Network:    1,
		Sync:       ethconfig.FullSync,
		BloomCache: 1,
	})
	if err != nil {
		t.Fatalf("failed to create handler: %v", err)
	}
	return h
}

// testPeer builds a throwaway eth.Peer with a deterministic id. The pipe only
// gives the peer a working message writer; these tests never rely on real
// request/response traffic (header sources are injected).
func testPeer(t *testing.T, id byte) (*eth.Peer, func()) {
	t.Helper()
	p1, p2 := p2p.MsgPipe()
	peer := eth.NewPeer(eth.ETH69, p2p.NewPeer(enode.ID{id}, "test", nil), p1, nil, nil, nil)
	return peer, func() {
		peer.Close()
		p1.Close()
		p2.Close()
	}
}

// sideBlock deterministically generates a single valid block that forks the
// canonical chain so it sits `depth` blocks below a head at height `chainLen`.
// Because it is generated from the same genesis/engine with empty ancestors, its
// parent hash equals the main chain's canonical block at the same height, so the
// main chain sees a known parent (with pruned state) - the exact incident input.
func sideBlock(t *testing.T, chainLen, depth int) *types.Block {
	t.Helper()
	sideHeight := chainLen - depth
	if sideHeight < 1 {
		t.Fatalf("fork depth %d too deep for chain height %d", depth, chainLen)
	}
	gspec := randomXGenesis()
	engine := ethash.NewFullFaker()
	_, blocks, _ := core.GenerateChainWithGenesis(gspec, engine, sideHeight, func(i int, b *core.BlockGen) {
		if i == sideHeight-1 {
			// Last block diverges from canonical: a real value transfer changes
			// its state root, so it is a genuine fork (not a same-root "ghost
			// state" that core rejects before the Recover path we want to hit).
			tx, err := types.SignTx(types.NewTx(&types.DynamicFeeTx{
				ChainID:   gspec.Config.ChainID,
				Nonce:     b.TxNonce(testAddr),
				GasTipCap: big.NewInt(0),
				GasFeeCap: b.BaseFee(),
				Gas:       params.TxGas,
				To:        &common.Address{0xaa},
				Value:     big.NewInt(1),
			}), types.LatestSigner(gspec.Config), testKey)
			if err != nil {
				t.Fatalf("failed to sign side-fork tx: %v", err)
			}
			b.AddTx(tx)
		}
	})
	return blocks[sideHeight-1]
}

// logCapture is a slog.Handler that counts how many log records carry a message
// containing each of the given needles.
type logCapture struct {
	mu      sync.Mutex
	needles []string
	hits    map[string]int
}

// captureLogs installs a temporary default logger that records matching
// messages. The returned restore func reinstalls a discarding logger so other
// tests are unaffected.
func captureLogs(needles ...string) (*logCapture, func()) {
	lc := &logCapture{needles: needles, hits: make(map[string]int)}
	log.SetDefault(log.NewLogger(lc))
	return lc, func() { log.SetDefault(log.NewLogger(log.DiscardHandler())) }
}

func (lc *logCapture) saw(needle string) int {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	return lc.hits[needle]
}

func (lc *logCapture) Enabled(context.Context, slog.Level) bool { return true }
func (lc *logCapture) Handle(_ context.Context, r slog.Record) error {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	for _, n := range lc.needles {
		if strings.Contains(r.Message, n) {
			lc.hits[n]++
		}
	}
	return nil
}
func (lc *logCapture) WithAttrs([]slog.Attr) slog.Handler { return lc }
func (lc *logCapture) WithGroup(string) slog.Handler      { return lc }

// deepReimportNeedles are the three log signatures that mark the path-scheme
// pathology: a persistent state rewind (Recover) or a deep re-execution.
var deepReimportNeedles = []string{"Truncating from head", "Importing sidechain segment", "Importing heavy sidechain segment"}

func totalDeepReimport(lc *logCapture) int {
	total := 0
	for _, n := range deepReimportNeedles {
		total += lc.saw(n)
	}
	return total
}

// -----------------------------------------------------------------------------
// Test 1: reproduce the incident and show the fix (Fix A).
// -----------------------------------------------------------------------------

// TestDeepSideBlockReproAndFix is the incident reproduction. On a path-scheme
// chain, inserting a valid side block that forks ~200 blocks below head forces a
// deep re-import (the path-scheme pathology: the trie must rewind to the fork
// point and re-execute everything since). The fix drops the block in
// handleNewBlock before InsertChain is ever reached, leaving head and state
// untouched.
func TestDeepSideBlockReproAndFix(t *testing.T) {
	const (
		chainLen = 300
		forkDeep = 200
	)

	// --- BEFORE THE FIX: direct InsertChain triggers the deep re-import. This is
	// exactly what the old handleNewBlock did for a block with number <= head+1. ---
	chainBefore, _, _ := randomXFreezerChain(t, chainLen, rawdb.PathScheme)
	side := sideBlock(t, chainLen, forkDeep)

	lc, restore := captureLogs(deepReimportNeedles...)
	_, err := chainBefore.InsertChain(types.Blocks{side})
	restore()
	if err != nil {
		t.Fatalf("unexpected error inserting side block directly: %v", err)
	}
	if totalDeepReimport(lc) == 0 {
		t.Fatalf("reproduction precondition failed: inserting a block forking %d below head did not trigger "+
			"Recover/deep re-import (hits: Truncating=%d, sidechain=%d, heavy=%d)",
			forkDeep, lc.saw("Truncating from head"), lc.saw("Importing sidechain segment"), lc.saw("Importing heavy sidechain segment"))
	}
	t.Logf("BEFORE fix: side block %d below head triggered the path-scheme pathology (Truncating=%d, sidechain=%d, heavy=%d)",
		forkDeep, lc.saw("Truncating from head"), lc.saw("Importing sidechain segment"), lc.saw("Importing heavy sidechain segment"))

	// --- AFTER THE FIX: handleNewBlock drops the block before InsertChain. ---
	chainAfter, _, dbAfter := randomXFreezerChain(t, chainLen, rawdb.PathScheme)
	eh := (*ethHandler)(makeHandler(t, chainAfter, dbAfter))
	peer, closePeer := testPeer(t, 1)
	defer closePeer()

	sideAfter := sideBlock(t, chainLen, forkDeep)
	headBefore := chainAfter.CurrentBlock()

	lc2, restore2 := captureLogs(deepReimportNeedles...)
	err = eh.handleNewBlock(peer, sideAfter)
	restore2()
	if err != nil {
		t.Fatalf("handleNewBlock returned error for a droppable block: %v", err)
	}
	if got := totalDeepReimport(lc2); got != 0 {
		t.Errorf("AFTER fix: saw %d deep-reimport/Recover logs - block was not dropped", got)
	}
	headAfter := chainAfter.CurrentBlock()
	if headAfter.Hash() != headBefore.Hash() || headAfter.Number.Uint64() != headBefore.Number.Uint64() {
		t.Errorf("AFTER fix: head moved from %d to %d; expected unchanged",
			headBefore.Number.Uint64(), headAfter.Number.Uint64())
	}
	if chainAfter.HasBlock(sideAfter.Hash(), sideAfter.NumberU64()) {
		t.Errorf("AFTER fix: dropped side block was written to the database")
	}
	t.Logf("AFTER fix: deep side block dropped; head stayed at %d, no re-import", headAfter.Number.Uint64())
}

// TestHandleNewBlockDropsAlreadyKnown verifies the HasBlock short-circuit in
// Fix A: re-announcing a block we already hold is ignored without a strike.
func TestHandleNewBlockDropsAlreadyKnown(t *testing.T) {
	chain, canon, db := randomXTestChain(t, 10, rawdb.HashScheme)
	defer chain.Stop()
	eh := (*ethHandler)(makeHandler(t, chain, db))
	peer, closePeer := testPeer(t, 2)
	defer closePeer()

	known := canon[4] // height 5, well within maxGossipReorgDepth of head 10
	if err := eh.handleNewBlock(peer, known); err != nil {
		t.Fatalf("handleNewBlock errored on an already-known block: %v", err)
	}
	if eh.guard.isBanned(peer.ID()) {
		t.Errorf("peer was banned for relaying an already-known block")
	}
}

// -----------------------------------------------------------------------------
// Test 2: findCommonAncestor error handling (Fix B).
// -----------------------------------------------------------------------------

// TestFindCommonAncestorAbortsOnTimeout verifies that a probe which keeps timing
// out aborts the search with an error instead of collapsing toward genesis.
func TestFindCommonAncestorAbortsOnTimeout(t *testing.T) {
	chain, _, db := randomXTestChain(t, 100, rawdb.HashScheme)
	defer chain.Stop()
	eh := (*ethHandler)(makeHandler(t, chain, db))

	var calls int32
	fetch := func(from uint64, amount int) ([]*types.Header, error) {
		atomic.AddInt32(&calls, 1)
		return nil, errors.New("header request timed out")
	}
	ancestor, err := eh.findCommonAncestor(fetch, 100)
	if err == nil {
		t.Fatalf("expected abort on persistent timeout, got ancestor=%d, nil error", ancestor)
	}
	if got := atomic.LoadInt32(&calls); got != int32(backfillFetchAttempts) {
		t.Errorf("expected %d attempts for the first probe before aborting, got %d", backfillFetchAttempts, got)
	}
}

// TestFindCommonAncestorRetriesTransient verifies the retry recovers from a
// transient failure: one timeout followed by success must not abort.
func TestFindCommonAncestorRetriesTransient(t *testing.T) {
	chain, canon, db := randomXTestChain(t, 64, rawdb.HashScheme)
	defer chain.Stop()
	eh := (*ethHandler)(makeHandler(t, chain, db))

	var failedOnce bool
	fetch := func(from uint64, amount int) ([]*types.Header, error) {
		if !failedOnce {
			failedOnce = true
			return nil, errors.New("transient timeout")
		}
		hdr := chain.GetHeaderByNumber(from) // peer is on our exact chain
		if hdr == nil {
			return nil, nil
		}
		return []*types.Header{hdr}, nil
	}
	ancestor, err := eh.findCommonAncestor(fetch, uint64(len(canon)))
	if err != nil {
		t.Fatalf("transient failure should have been retried, got error: %v", err)
	}
	if ancestor != uint64(len(canon)) {
		t.Errorf("expected common ancestor at head %d, got %d", len(canon), ancestor)
	}
}

// -----------------------------------------------------------------------------
// Tests 3 & 4: already-canonical skip (Fix C) and depth guard (Fix B).
// -----------------------------------------------------------------------------

// canonicalProbeFetch mimics a peer whose chain matches ours up to (and
// including) forkAt and diverges above it, forcing findCommonAncestor to settle
// on forkAt. Batch requests return our canonical headers for the requested
// range, simulating a backfill that re-fetches blocks we already hold - the
// precondition Fix C guards against.
func canonicalProbeFetch(chain *core.BlockChain, forkAt uint64) headerFetchFn {
	return func(from uint64, amount int) ([]*types.Header, error) {
		if amount == 1 {
			if from <= forkAt {
				h := chain.GetHeaderByNumber(from)
				if h == nil {
					return nil, nil
				}
				return []*types.Header{h}, nil
			}
			bogus := &types.Header{Number: new(big.Int).SetUint64(from), Extra: []byte("divergent")}
			return []*types.Header{bogus}, nil
		}
		out := make([]*types.Header, 0, amount)
		for n := from; n < from+uint64(amount); n++ {
			h := chain.GetHeaderByNumber(n)
			if h == nil {
				break
			}
			out = append(out, h)
		}
		return out, nil
	}
}

// countingInsert counts how many blocks a backfill actually tried to insert.
func countingInsert(count *int32) blockInsertFn {
	return func(blocks types.Blocks) (int, error) {
		atomic.AddInt32(count, int32(len(blocks)))
		return 0, nil
	}
}

// TestBackfillSkipsCanonicalRange verifies Fix C: a backfill whose common
// ancestor undershoots (here by 10, inside the depth limit) re-fetches blocks we
// already hold canonically and inserts none of them.
func TestBackfillSkipsCanonicalRange(t *testing.T) {
	const chainLen = 100
	chain, _, db := randomXTestChain(t, chainLen, rawdb.HashScheme)
	defer chain.Stop()
	eh := (*ethHandler)(makeHandler(t, chain, db))
	peer, closePeer := testPeer(t, 3)
	defer closePeer()

	forkAt := uint64(chainLen - 10) // ancestor 90, head 100: within maxGossipReorgDepth
	var inserted int32
	eh.backfillWith(context.Background(), peer, chainLen, canonicalProbeFetch(chain, forkAt), countingInsert(&inserted))

	if inserted != 0 {
		t.Errorf("Fix C: expected 0 inserts over an already-canonical range, got %d", inserted)
	}
	if eh.guard.isBanned(peer.ID()) {
		t.Errorf("peer was wrongly banned during an in-range backfill")
	}
}

// TestBackfillRefusesDeepAncestor verifies the deep-reorg guard still refuses a
// fork whose common ancestor is more than maxGossipReorgDepth below head AND that
// is not heavier than our chain (canonicalProbeFetch serves our own headers above
// the fork, so the branch carries equal, not greater, work). The peer is struck
// and nothing is inserted. The heavier-chain case is covered separately below.
func TestBackfillRefusesDeepAncestor(t *testing.T) {
	const chainLen = 100
	chain, _, db := randomXTestChain(t, chainLen, rawdb.HashScheme)
	defer chain.Stop()
	eh := (*ethHandler)(makeHandler(t, chain, db))
	peer, closePeer := testPeer(t, 4)
	defer closePeer()

	forkAt := uint64(20) // head 100 - 20 = 80 > maxGossipReorgDepth (64): refuse
	var inserted int32
	eh.backfillWith(context.Background(), peer, chainLen, canonicalProbeFetch(chain, forkAt), countingInsert(&inserted))

	if inserted != 0 {
		t.Errorf("expected 0 inserts for a refused deep backfill, got %d", inserted)
	}
	eh.guard.mu.Lock()
	bucket := eh.guard.buckets[peer.ID()]
	eh.guard.mu.Unlock()
	got := -1
	if bucket != nil {
		got = bucket.strikes
	}
	if got != 1 {
		t.Errorf("expected exactly 1 strike for a too-deep backfill, got %d", got)
	}
	if eh.guard.isBanned(peer.ID()) {
		t.Errorf("peer banned after a single deep-backfill strike (ban should take %d)", violationLimit)
	}
}

// heavierForkFetch models a peer whose chain forks from ours just above forkAt
// and is strictly heavier: single-header ancestor probes diverge above forkAt
// (so the common ancestor resolves to forkAt), and batch requests return fork
// headers up to target, each carrying perBlockDiff of difficulty. With a large
// perBlockDiff the fork outweighs our chain above the ancestor.
func heavierForkFetch(chain *core.BlockChain, forkAt, target uint64, perBlockDiff *big.Int) headerFetchFn {
	return func(from uint64, amount int) ([]*types.Header, error) {
		if amount == 1 {
			if from <= forkAt {
				h := chain.GetHeaderByNumber(from)
				if h == nil {
					return nil, nil
				}
				return []*types.Header{h}, nil
			}
			return []*types.Header{{
				Number:     new(big.Int).SetUint64(from),
				Difficulty: perBlockDiff,
				Extra:      []byte("heavier-fork"),
			}}, nil
		}
		out := make([]*types.Header, 0, amount)
		for n := from; n < from+uint64(amount) && n <= target; n++ {
			out = append(out, &types.Header{
				Number:     new(big.Int).SetUint64(n),
				Difficulty: perBlockDiff,
				TxHash:     types.EmptyTxsHash,
				UncleHash:  types.EmptyUncleHash,
			})
		}
		return out, nil
	}
}

// TestBackfillAcceptsDeepHeavierChain verifies the work-based guard: a backfill
// whose common ancestor is deeper than maxGossipReorgDepth is ACCEPTED, and the
// peer is NOT struck, when the peer's branch is heavier than ours. This is the
// fix for the mainnet wedge where a low-hashrate miner that drifted onto its own
// minority fork refused - and banned - the peers offering the heavier canonical
// chain, isolating itself permanently.
func TestBackfillAcceptsDeepHeavierChain(t *testing.T) {
	const chainLen = 100
	chain, _, db := randomXTestChain(t, chainLen, rawdb.HashScheme)
	defer chain.Stop()
	eh := (*ethHandler)(makeHandler(t, chain, db))
	peer, closePeer := testPeer(t, 6)
	defer closePeer()

	const forkAt = uint64(20) // head 100 - 20 = 80 > maxGossipReorgDepth (64)
	head := chain.CurrentBlock()
	ancHash := chain.GetCanonicalHash(forkAt)
	ourWork := new(big.Int).Sub(
		chain.GetTd(head.Hash(), head.Number.Uint64()),
		chain.GetTd(ancHash, forkAt),
	)
	if ourWork.Sign() <= 0 {
		t.Fatalf("test precondition: our fork-range work should be positive, got %v", ourWork)
	}
	// Each fork block carries our entire fork-range work, so the deep fork is
	// unambiguously heavier than our chain above the ancestor.
	fetch := heavierForkFetch(chain, forkAt, chainLen, ourWork)

	var inserted int32
	eh.backfillWith(context.Background(), peer, chainLen, fetch, countingInsert(&inserted))

	if eh.guard.isBanned(peer.ID()) {
		t.Errorf("peer banned for offering the heavier canonical chain")
	}
	eh.guard.mu.Lock()
	bucket := eh.guard.buckets[peer.ID()]
	eh.guard.mu.Unlock()
	if bucket != nil && bucket.strikes > 0 {
		t.Errorf("peer struck for offering the heavier canonical chain (strikes=%d)", bucket.strikes)
	}
	if inserted == 0 {
		t.Error("heavier deep fork was not imported (inserted=0); the reorg was wrongly refused")
	}
}

// -----------------------------------------------------------------------------
// Test 5: backfill watchdog (Fix D).
// -----------------------------------------------------------------------------

// TestBackfillWatchdogReleasesGuard verifies that the single-flight guard is
// released after backfillTimeout even if the worker never returns on its own.
func TestBackfillWatchdogReleasesGuard(t *testing.T) {
	chain, _, db := randomXTestChain(t, 1, rawdb.HashScheme)
	defer chain.Stop()
	eh := (*ethHandler)(makeHandler(t, chain, db))
	peer, closePeer := testPeer(t, 5)
	defer closePeer()

	prev := backfillTimeout
	backfillTimeout = 50 * time.Millisecond
	defer func() { backfillTimeout = prev }()

	// A worker that blocks until its context is cancelled (i.e. until the
	// watchdog fires) - models a stuck backfill.
	started := make(chan struct{})
	eh.launchBackfill(peer, 1, func(ctx context.Context) {
		close(started)
		<-ctx.Done()
	})

	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("backfill worker never started")
	}
	if !eh.backfilling.Load() {
		t.Fatal("expected backfilling guard to be set while the worker runs")
	}

	deadline := time.After(2 * time.Second)
	for eh.backfilling.Load() {
		select {
		case <-deadline:
			t.Fatal("watchdog did not release the backfilling guard after timeout")
		case <-time.After(5 * time.Millisecond):
		}
	}

	// A fresh backfill can now be launched (guard was truly released).
	ran := make(chan struct{})
	eh.launchBackfill(peer, 1, func(context.Context) { close(ran) })
	select {
	case <-ran:
	case <-time.After(time.Second):
		t.Fatal("could not launch a new backfill after the watchdog released the guard")
	}
}
