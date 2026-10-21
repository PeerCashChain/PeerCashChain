// Copyright 2020 The go-ethereum Authors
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

package eth

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/consensus/randomx"
	"github.com/ethereum/go-ethereum/core"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto/kzg4844"
	"github.com/ethereum/go-ethereum/eth/protocols/eth"
	"github.com/ethereum/go-ethereum/log"
	"github.com/ethereum/go-ethereum/p2p"
	"github.com/ethereum/go-ethereum/p2p/enode"
	"github.com/ethereum/go-ethereum/params"
)

// ethHandler implements the eth.Backend interface to handle the various network
// packets that are sent as replies or broadcasts.
type ethHandler handler

func (h *ethHandler) Chain() *core.BlockChain { return h.chain }
func (h *ethHandler) TxPool() eth.TxPool      { return h.txpool }
func (h *ethHandler) BlobPool() eth.BlobPool  { return h.blobpool }

// RunPeer is invoked when a peer joins on the `eth` protocol.
func (h *ethHandler) RunPeer(peer *eth.Peer, hand eth.Handler) error {
	return (*handler)(h).runEthPeer(peer, hand)
}

// PeerInfo retrieves all known `eth` information about a peer.
func (h *ethHandler) PeerInfo(id enode.ID) interface{} {
	if p := h.peers.peer(id.String()); p != nil {
		return p.info()
	}
	return nil
}

// AcceptTxs retrieves whether transaction processing is enabled on the node
// or if inbound transactions should simply be dropped.
func (h *ethHandler) AcceptTxs() bool {
	return h.synced.Load()
}

// Handle is invoked from a peer's message handler when it receives a new remote
// message that the handler couldn't consume and serve itself.
func (h *ethHandler) Handle(peer *eth.Peer, packet eth.Packet) error {
	// Consume any broadcasts and announces, forwarding the rest to the downloader
	switch packet := packet.(type) {
	case *eth.NewBlockPacket:
		return h.handleNewBlock(peer, packet.Block)

	case *eth.NewPooledTransactionHashesPacket72:
		hashes, err := h.txFetcher.Notify(peer.ID(), packet.Types, packet.Sizes, packet.Hashes)
		if err != nil {
			return err
		}
		if len(hashes) != 0 {
			return h.blobFetcher.Notify(peer.ID(), hashes, packet.Mask)
		}
		return nil

	case *eth.NewPooledTransactionHashesPacket71:
		_, err := h.txFetcher.Notify(peer.ID(), packet.Types, packet.Sizes, packet.Hashes)
		return err

	case *eth.TransactionsPacket:
		txs, err := packet.Items()
		if err != nil {
			return fmt.Errorf("Transactions: %v", err)
		}
		if err := handleTransactions(peer, txs, true); err != nil {
			return fmt.Errorf("Transactions: %v", err)
		}
		return h.txFetcher.Enqueue(peer.ID(), peer.Version(), txs, false)

	case *eth.PooledTransactionsPacket:
		txs, err := packet.List.Items()
		if err != nil {
			return fmt.Errorf("PooledTransactions: %v", err)
		}
		if err := handleTransactions(peer, txs, false); err != nil {
			return fmt.Errorf("PooledTransactions: %v", err)
		}
		return h.txFetcher.Enqueue(peer.ID(), peer.Version(), txs, true)

	case *eth.CellsResponse:
		outer, err := packet.Cells.Items()
		if err != nil {
			return fmt.Errorf("Cells: %v", err)
		}
		cells := make([][]kzg4844.Cell, len(outer))
		for i := range outer {
			if outer[i].Len() > params.BlobTxMaxBlobs*kzg4844.CellsPerBlob {
				return fmt.Errorf("Cells: cells per tx exceeded the possible maximum")
			}
			if cells[i], err = outer[i].Items(); err != nil {
				return fmt.Errorf("Cells: %v", err)
			}
		}
		return h.blobFetcher.Enqueue(peer.ID(), packet.Hashes, cells, packet.Mask)

	default:
		return fmt.Errorf("unexpected eth packet type: %T", packet)
	}
}

// maxGossipReorgDepth bounds how far below our current head a propagated or
// backfilled block may fork and still be acted on. A block that forks deeper
// than this can never win the total-difficulty fork choice on a ~10s PoW chain
// (a legitimate reorg is only a handful of blocks deep), while attempting to
// insert it forces the path state scheme to rewind the persistent trie to the
// fork point (triedb.Recover -> "Truncating from head") and re-execute every
// block since, which wedges the node.
//
// The value is deliberately kept inside pathdb's in-memory diff-layer window
// (128 layers): any side block within 64 of the head therefore has a live
// parent state, so the destructive Recover path is never reached regardless of
// the configured state scheme. This is node-local admission policy, not a
// consensus rule - it changes only which announcements a node chooses to act
// on, never block validity or the canonical chain.
const maxGossipReorgDepth = 64

// backfillFetchAttempts is how many times a single header request is tried
// during common-ancestor resolution before the backfill is aborted. A failed
// or timed-out fetch is retried rather than being misread as a hash mismatch,
// which would otherwise collapse the bisection toward genesis and make a slow
// peer trigger a deep, redundant re-import.
const backfillFetchAttempts = 3

// backfillTimeout is the overall wall-clock budget for a single backfill run.
// A watchdog releases the single-flight guard after this long, so a stuck or
// pathologically slow backfill can never permanently block future syncs or
// silence minedBroadcastLoop. It is a var (not a const) so tests can shorten it.
var backfillTimeout = 10 * time.Minute

// handleNewBlock imports a block propagated by a peer on a RandomX proof-of-work
// network. Import failures (e.g. an unknown ancestor because we're behind) are
// logged but not returned, so the peer is not disconnected over them. A
// successful import fires a ChainHeadEvent, which the broadcast loop relays on.
func (h *ethHandler) handleNewBlock(peer *eth.Peer, block *types.Block) error {
	if h.chain.Config().RandomX == nil {
		// Ignore block gossip on non-PoW networks.
		return nil
	}
	if block == nil {
		return nil
	}
	// Rate-limit announcements per peer before doing any work at all. Excess
	// messages are ignored; a peer flooding far past the limit is banned and
	// dropped (returning an error disconnects it).
	if ok, hard := h.guard.allowAnnounce(peer.ID()); !ok {
		if hard {
			h.guard.ban(peer.ID())
			return errors.New("NewBlock announcement flood")
		}
		log.Debug("Throttling block announcements", "peer", peer.ID())
		return nil
	}
	header := block.Header()
	// Cheap sanity gate before spending any hashing effort on the announcement.
	if header.Time > uint64(time.Now().Unix()+15) {
		log.Debug("Ignoring future-dated propagated block", "number", block.NumberU64(), "peer", peer.ID())
		return nil
	}
	// Admission policy (duchain): decide whether this announcement is worth acting
	// on at all, BEFORE spending any PoW verification or insertion effort. These
	// are the cheapest possible rejections, and they close the state-rollback hole
	// that wedged the mainnet RPC nodes: a block that is never inserted can never
	// drag the path-scheme state trie backwards. Such announcements are still
	// rate-limited by allowAnnounce above, so dropping them here is not a DoS hole.
	head := h.chain.CurrentBlock().Number.Uint64()
	// Already have this block - nothing to do, and no reason to re-verify it or
	// to strike the peer for relaying something we accepted before.
	if h.chain.HasBlock(block.Hash(), block.NumberU64()) {
		log.Debug("Ignoring already-known propagated block", "number", block.NumberU64(), "peer", peer.ID())
		return nil
	}
	// Forks deeper than maxGossipReorgDepth below our head cannot win fork choice
	// and would trigger the catastrophic path-scheme rewind (see the constant's
	// doc). Drop quietly, without a strike: relaying a stale-but-valid block is
	// not misbehaviour.
	if block.NumberU64()+maxGossipReorgDepth < head {
		log.Debug("Ignoring deep propagated block", "number", block.NumberU64(), "head", head, "peer", peer.ID())
		return nil
	}
	// Authenticate the announcement with its own PoW seal whenever the epoch key
	// is derivable from our local chain, so a peer cannot trigger imports or
	// backfills for free. A bogus seal is a protocol violation: ban the peer and
	// return the error to drop it. When the seed block is beyond our head the
	// seal can't be checked yet; the backfill import then validates everything
	// block by block.
	if pow, ok := h.chain.Engine().(*randomx.RandomX); ok {
		switch err := pow.VerifySeal(h.chain, header); {
		case err == nil:
			// Seal verified against our local epoch seed: this is a genuine,
			// PoW-backed peer head. Record it (if higher) so the remote sealer
			// can refuse to serve mining work when we are provably behind the
			// network - without trusting a peer's merely advertised height.
			(*handler)(h).noteVerifiedPeerHead(block.NumberU64())
		case errors.Is(err, randomx.ErrUnknownSeedBlock):
			// Seed block is beyond our head, so the seal can't be checked yet;
			// neither valid nor invalid. The backfill import validates it later.
		default:
			h.guard.ban(peer.ID())
			return fmt.Errorf("propagated block #%d [%x] has invalid PoW seal: %w", block.NumberU64(), block.Hash(), err)
		}
	}
	// When the parent is known, the header can be validated in full right now —
	// including the declared difficulty against the LWMA retarget — closing the
	// "cheap minimum-difficulty header" hole left by the seal-only gate above.
	// Failure is likewise a protocol violation: ban and drop.
	parentKnown := h.chain.GetHeader(header.ParentHash, header.Number.Uint64()-1) != nil
	if parentKnown {
		if err := h.chain.Engine().VerifyHeader(h.chain, header); err != nil {
			h.guard.ban(peer.ID())
			return fmt.Errorf("propagated block #%d [%x] has invalid header: %w", block.NumberU64(), block.Hash(), err)
		}
	}
	// If the block is more than one ahead of our head, we're missing its
	// ancestors. Backfill the gap from this peer instead of failing the import;
	// the announced block will land once we've caught up. (head was read above.)
	if block.NumberU64() > head+1 {
		h.startBackfill(peer, block.NumberU64())
		return nil
	}
	if _, err := h.chain.InsertChain(types.Blocks{block}); err != nil {
		// With the header fully validated above (parent known), an import failure
		// means forged content (bad body/state): count it against the peer. With
		// an unknown parent the failure can be benign (we're mid-reorg or behind).
		if parentKnown && h.guard.strike(peer.ID()) {
			h.guard.ban(peer.ID())
			return fmt.Errorf("repeated invalid propagated blocks, last: %w", err)
		}
		log.Debug("Failed to import propagated block", "number", block.NumberU64(), "hash", block.Hash(), "err", err)
		return nil
	}
	log.Info("Imported propagated block", "number", block.NumberU64(), "hash", block.Hash(), "peer", peer.ID())
	return nil
}

// noteVerifiedPeerHead raises verifiedPeerHead to n if n is higher, via a
// compare-and-swap loop. Only call it for a block whose PoW seal this node has
// actually verified, so the value can never be inflated by a peer lying about
// its height.
func (h *handler) noteVerifiedPeerHead(n uint64) {
	for {
		cur := h.verifiedPeerHead.Load()
		if n <= cur {
			return
		}
		if h.verifiedPeerHead.CompareAndSwap(cur, n) {
			return
		}
	}
}

// syncStatus reports whether a RandomX backfill is in progress and, if so, the
// block numbers that describe its progress for eth_syncing: where it started,
// our current head, and the highest block it is working toward (the backfill
// target). When no backfill is running, or we have already reached the target,
// it returns active=false and eth_syncing reports "not syncing".
func (h *handler) syncStatus() (active bool, start, current, highest uint64) {
	if !h.backfilling.Load() {
		return false, 0, 0, 0
	}
	current = h.chain.CurrentBlock().Number.Uint64()
	highest = h.backfillTarget.Load()
	if current >= highest {
		return false, 0, 0, 0
	}
	start = h.backfillStart.Load()
	return true, start, current, highest
}

// startBackfill launches the RandomX gap-sync toward target in the background,
// unless one is already running.
func (h *ethHandler) startBackfill(peer *eth.Peer, target uint64) {
	h.launchBackfill(peer, target, func(ctx context.Context) {
		h.backfill(ctx, peer, target)
	})
}

// launchBackfill runs a backfill worker under the single-flight guard with a
// watchdog (Fix D). The watchdog guarantees that h.backfilling is released no
// later than backfillTimeout after the run starts - even if the worker is stuck
// inside a slow InsertChain - so a wedged backfill can never permanently block
// future syncs or silence minedBroadcastLoop (which suppresses gossip while
// h.backfilling is set). Cancelling ctx also lets a cooperative worker bail out
// between inserts. Splitting the mechanism out from startBackfill lets tests
// drive it with an injected worker.
func (h *ethHandler) launchBackfill(peer *eth.Peer, target uint64, run func(context.Context)) {
	if !h.backfilling.CompareAndSwap(false, true) {
		return
	}
	// Record the gap being filled so eth_syncing can report true with real
	// current/highest numbers while this runs (see (*handler).syncStatus).
	h.backfillStart.Store(h.chain.CurrentBlock().Number.Uint64())
	h.backfillTarget.Store(target)
	ctx, cancel := context.WithTimeout(context.Background(), backfillTimeout)
	done := make(chan struct{})
	go func() {
		defer close(done)
		run(ctx)
	}()
	go func() {
		defer cancel()
		select {
		case <-done:
		case <-time.After(backfillTimeout):
			log.Warn("RandomX backfill watchdog fired, releasing guard", "peer", peer.ID(), "target", target, "timeout", backfillTimeout)
		}
		h.backfilling.Store(false)
	}()
}

// backfill fetches and imports the missing blocks between our head and target by
// requesting headers from the peer in batches. Our blocks carry no transactions
// or uncles, so they are reconstructed from headers alone; tx-bearing chains
// would additionally need RequestBodies here. ctx is cancelled by the watchdog
// in launchBackfill; the loop checks it so a long backfill aborts cleanly.
func (h *ethHandler) backfill(ctx context.Context, peer *eth.Peer, target uint64) {
	h.backfillWith(ctx, peer, target,
		func(from uint64, amount int) ([]*types.Header, error) { return h.fetchHeaders(peer, from, amount) },
		h.chain.InsertChain,
	)
}

// headerFetchFn fetches up to amount contiguous headers starting at from.
type headerFetchFn func(from uint64, amount int) ([]*types.Header, error)

// blockInsertFn inserts a slice of blocks, returning the index processed and any
// error (the signature of core.BlockChain.InsertChain).
type blockInsertFn func(types.Blocks) (int, error)

// backfillWith is the testable core of backfill: the header source and block
// sink are injected so unit tests can exercise the ancestor resolution, the
// depth guard and the already-canonical skip without real p2p or a real chain.
func (h *ethHandler) backfillWith(ctx context.Context, peer *eth.Peer, target uint64, fetch headerFetchFn, insert blockInsertFn) {
	const batch = 128

	// Find where our chain and the peer's chain last agree, so divergent forks
	// (not just a strict prefix) are handled correctly. A failure here means we
	// could not get a trustworthy answer from the peer - abort rather than guess
	// (Fix B).
	ancestor, err := h.findCommonAncestor(fetch, target)
	if err != nil {
		log.Warn("RandomX backfill aborted: could not resolve common ancestor", "peer", peer.ID(), "target", target, "err", err)
		return
	}
	// A deep reorg is NOT automatically an attack. PoW fork choice follows the
	// heaviest chain regardless of how far back the split is, so a low-hashrate
	// miner that drifted onto its own minority fork must still be able to reorg
	// back to the heavier canonical chain even when the common ancestor is far
	// below its head. The original depth-only guard refused - and struck - any
	// fork deeper than maxGossipReorgDepth, which banned the honest peers offering
	// the real chain and wedged the node on its own fork permanently (mainnet,
	// 2026-10-21).
	//
	// So for a deep fork we weigh the work: only when the peer's branch carries
	// MORE cumulative difficulty than ours above the common ancestor is it the
	// legitimate canonical chain to follow - backfill it, and do not punish the
	// peer. A deep fork that is not heavier can never win fork choice (and
	// importing its side blocks is what risks the path-scheme rewind), so that
	// case is still refused and struck. The weighing is advisory: InsertChain
	// below re-validates every block's PoW and LWMA difficulty, so a peer that
	// inflates its headers' difficulty still cannot get a bogus-heavy fork in.
	head := h.chain.CurrentBlock().Number.Uint64()
	if head > ancestor && head-ancestor > maxGossipReorgDepth {
		heavier, err := h.peerForkHeavier(fetch, ancestor, target)
		switch {
		case err != nil:
			// Couldn't weigh the fork (flaky peer, or total difficulty missing).
			// Don't guess and don't punish - abort; a later announcement retries.
			log.Warn("RandomX backfill aborted: could not weigh deep fork", "peer", peer.ID(), "ancestor", ancestor, "head", head, "err", err)
			return
		case !heavier:
			log.Warn("RandomX backfill refused: deep fork is not heavier", "peer", peer.ID(), "ancestor", ancestor, "head", head, "limit", maxGossipReorgDepth)
			if h.guard.strike(peer.ID()) {
				h.guard.ban(peer.ID())
				peer.Disconnect(p2p.DiscSubprotocolError)
			}
			return
		default:
			log.Warn("RandomX accepting deep reorg to heavier chain", "peer", peer.ID(), "ancestor", ancestor, "head", head, "depth", head-ancestor)
		}
	}
	log.Info("Starting RandomX chain backfill", "peer", peer.ID(), "target", target, "ancestor", ancestor)

	next := ancestor + 1
	for next <= target {
		if ctx.Err() != nil {
			log.Warn("RandomX backfill aborted by watchdog", "peer", peer.ID(), "at", next)
			return
		}
		headers, err := fetch(next, batch)
		if err != nil || len(headers) == 0 {
			log.Debug("RandomX backfill stopped", "from", next, "got", len(headers), "err", err)
			return
		}
		blocks := h.assembleBlocks(peer, headers)
		// Insert one block at a time so that each block's full LWMA ancestor
		// window (difficultyWindow = 60 headers) is committed to the DB before
		// the next header is validated. InsertChain calls VerifyHeaders on the
		// entire slice before writing anything, so batching N > 1 blocks means
		// chain.GetHeader() returns nil for in-flight ancestors, causing the
		// LWMA fallback to produce a wrong difficulty and reject valid blocks.
		for _, block := range blocks {
			if ctx.Err() != nil {
				log.Warn("RandomX backfill aborted by watchdog", "peer", peer.ID(), "at", block.NumberU64())
				return
			}
			// Skip blocks we already hold canonically (Fix C). An undershot common
			// ancestor would otherwise re-insert blocks we already have, and on the
			// path scheme re-inserting a deep canonical block triggers the same
			// destructive Recover/re-execution as a deep side block. Only genuinely
			// new blocks are inserted.
			if h.chain.GetCanonicalHash(block.NumberU64()) == block.Hash() {
				continue
			}
			if _, err := insert(types.Blocks{block}); err != nil {
				// We asked this peer for its canonical chain from a common ancestor,
				// so consensus-invalid data here is the peer's fault: strike it, and
				// ban + disconnect on repeat offence. (Network errors above, by
				// contrast, are not counted.)
				if h.guard.strike(peer.ID()) {
					h.guard.ban(peer.ID())
					peer.Disconnect(p2p.DiscSubprotocolError)
				}
				log.Debug("RandomX backfill import failed", "block", block.NumberU64(), "err", err)
				return
			}
		}
		last := blocks[len(blocks)-1].NumberU64()
		log.Info("RandomX backfill progress", "imported", next, "to", last, "target", target)
		next = last + 1
	}
	log.Info("RandomX chain backfill complete", "head", h.chain.CurrentBlock().Number.Uint64())
}

// peerForkHeavier reports whether the peer's branch, from the common ancestor up
// to target, carries more cumulative difficulty than our own chain does above the
// same ancestor - i.e. whether it is the heavier chain that PoW fork choice must
// follow. Our side is read from stored total difficulty; the peer side is summed
// from the fork headers it serves (the import loop re-fetches them, so this adds
// one extra header pass only on the rare deep-reorg path). The result is advisory:
// InsertChain re-validates every block, so a peer inflating its headers'
// difficulty still cannot get a bogus-heavy fork imported.
func (h *ethHandler) peerForkHeavier(fetch headerFetchFn, ancestor, target uint64) (bool, error) {
	ancHash := h.chain.GetCanonicalHash(ancestor)
	if ancHash == (common.Hash{}) {
		return false, fmt.Errorf("no canonical hash at ancestor %d", ancestor)
	}
	headHdr := h.chain.CurrentBlock()
	headTd := h.chain.GetTd(headHdr.Hash(), headHdr.Number.Uint64())
	ancTd := h.chain.GetTd(ancHash, ancestor)
	if headTd == nil || ancTd == nil {
		return false, errors.New("total difficulty unavailable")
	}
	ourWork := new(big.Int).Sub(headTd, ancTd)

	const batch = 128
	peerWork := new(big.Int)
	for from := ancestor + 1; from <= target; {
		headers, err := fetch(from, batch)
		if err != nil {
			return false, err
		}
		if len(headers) == 0 {
			break
		}
		maxN := from - 1
		for _, hd := range headers {
			n := hd.Number.Uint64()
			if n < from || n > target || hd.Difficulty == nil {
				continue // out of range or malformed; InsertChain is the real check
			}
			peerWork.Add(peerWork, hd.Difficulty)
			if n > maxN {
				maxN = n
			}
		}
		if maxN < from { // no usable forward headers; stop rather than spin
			break
		}
		from = maxN + 1
	}
	return peerWork.Cmp(ourWork) > 0, nil
}

// assembleBlocks turns a batch of headers into full blocks. For headers with a
// non-empty body it fetches the bodies from the peer; empty blocks (the common
// case for this chain) are reconstructed from the header alone. On any body
// retrieval problem it falls back to headers-only, which is correct for empty
// blocks and simply lets InsertChain reject if a body was actually required.
func (h *ethHandler) assembleBlocks(peer *eth.Peer, headers []*types.Header) types.Blocks {
	// Determine which headers carry a body.
	needBodies := false
	for _, hd := range headers {
		if hd.TxHash != types.EmptyTxsHash || hd.UncleHash != types.EmptyUncleHash || hd.WithdrawalsHash != nil {
			needBodies = true
			break
		}
	}
	var bodies []*eth.BlockBody
	if needBodies {
		hashes := make([]common.Hash, len(headers))
		for i, hd := range headers {
			hashes[i] = hd.Hash()
		}
		if fetched, err := h.fetchBodies(peer, hashes); err == nil && len(fetched) == len(headers) {
			bodies = fetched
		} else {
			log.Debug("RandomX backfill: body fetch incomplete, using headers only", "err", err)
		}
	}
	blocks := make(types.Blocks, 0, len(headers))
	for i, hd := range headers {
		block := types.NewBlockWithHeader(hd)
		if bodies != nil {
			txs, _ := bodies[i].Transactions.Items()
			uncles, _ := bodies[i].Uncles.Items()
			var withdrawals types.Withdrawals
			if bodies[i].Withdrawals != nil {
				withdrawals, _ = bodies[i].Withdrawals.Items()
			}
			block = block.WithBody(types.Body{Transactions: txs, Uncles: uncles, Withdrawals: withdrawals})
		}
		blocks = append(blocks, block)
	}
	return blocks
}

// fetchBodies performs a blocking request for the block bodies of the given hashes.
func (h *ethHandler) fetchBodies(peer *eth.Peer, hashes []common.Hash) ([]*eth.BlockBody, error) {
	resCh := make(chan *eth.Response, 1)
	req, err := peer.RequestBodies(hashes, resCh)
	if err != nil {
		return nil, err
	}
	defer req.Close()

	select {
	case res := <-resCh:
		bodies, ok := res.Res.(*eth.BlockBodiesResponse)
		res.Done <- nil
		if !ok {
			return nil, fmt.Errorf("unexpected body response type %T", res.Res)
		}
		resp := *bodies
		out := make([]*eth.BlockBody, len(resp))
		for i := range resp {
			out[i] = &resp[i]
		}
		return out, nil
	case <-time.After(10 * time.Second):
		return nil, errors.New("body request timed out")
	}
}

// findCommonAncestor binary-searches for the highest block number at which our
// canonical chain and the peer's agree, returning that number. Since both sides
// are canonical chains sharing the same genesis, "hashes match at height n" is
// monotone (true up to the fork point, false after), so a bisection over
// [0, min(head, target)] needs only O(log n) header round trips.
//
// Only a successfully-fetched header whose hash genuinely differs from ours may
// lower hi (Fix B). A failed or timed-out probe is retried up to
// backfillFetchAttempts times and, if it still cannot be answered, aborts the
// whole search with an error. This is the fix for the slow-peer wedge: the old
// code treated any fetch error as a mismatch, so a single slow peer collapsed
// the bisection toward genesis and triggered a deep, redundant re-import.
func (h *ethHandler) findCommonAncestor(fetch headerFetchFn, target uint64) (uint64, error) {
	hi := h.chain.CurrentBlock().Number.Uint64()
	if target < hi {
		hi = target
	}
	// Invariant: everything at or below lo matches (genesis is shared), everything
	// above hi is a confirmed mismatch.
	lo := uint64(0)
	for lo < hi {
		mid := lo + (hi-lo+1)/2
		theirs, err := fetchSingleHeader(fetch, mid)
		if err != nil {
			return 0, fmt.Errorf("common-ancestor probe at %d failed: %w", mid, err)
		}
		ours := h.chain.GetHeaderByNumber(mid)
		if ours != nil && ours.Hash() == theirs.Hash() {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return lo, nil
}

// fetchSingleHeader fetches exactly the header at number, retrying transient
// failures (transport errors, timeouts, malformed/empty responses) up to
// backfillFetchAttempts times. It returns an error only when every attempt
// failed, so callers can distinguish "the peer could not answer" from "the peer
// answered, with a different block".
func fetchSingleHeader(fetch headerFetchFn, number uint64) (*types.Header, error) {
	var lastErr error
	for attempt := 0; attempt < backfillFetchAttempts; attempt++ {
		hdrs, err := fetch(number, 1)
		switch {
		case err != nil:
			lastErr = err
		case len(hdrs) != 1:
			lastErr = fmt.Errorf("expected 1 header at %d, got %d", number, len(hdrs))
		default:
			return hdrs[0], nil
		}
	}
	return nil, lastErr
}

// fetchHeaders performs a blocking request for up to amount contiguous headers
// starting at block number from.
func (h *ethHandler) fetchHeaders(peer *eth.Peer, from uint64, amount int) ([]*types.Header, error) {
	resCh := make(chan *eth.Response, 1)
	req, err := peer.RequestHeadersByNumber(from, amount, 0, false, resCh)
	if err != nil {
		return nil, err
	}
	defer req.Close()

	select {
	case res := <-resCh:
		headers, ok := res.Res.(*eth.BlockHeadersRequest)
		res.Done <- nil
		if !ok {
			return nil, fmt.Errorf("unexpected header response type %T", res.Res)
		}
		return *headers, nil
	case <-time.After(10 * time.Second):
		return nil, errors.New("header request timed out")
	}
}

// handleTransactions marks all given transactions as known to the peer
// and performs basic validations.
func handleTransactions(peer *eth.Peer, list []*types.Transaction, directBroadcast bool) error {
	seen := make(map[common.Hash]struct{}, len(list))
	for _, tx := range list {
		if tx.Type() == types.BlobTxType {
			if directBroadcast {
				return errors.New("disallowed broadcast blob transaction")
			} else {
				// If we receive any blob transactions missing sidecars, or with
				// sidecars that don't correspond to the versioned hashes reported
				// in the header, disconnect from the sending peer.
				if tx.BlobTxSidecar() == nil {
					return errors.New("received sidecar-less blob transaction")
				}
				if err := tx.BlobTxSidecar().ValidateBlobCommitmentHashes(tx.BlobHashes()); err != nil {
					return err
				}
			}
		}

		// Check for duplicates.
		hash := tx.Hash()
		if _, exists := seen[hash]; exists {
			return fmt.Errorf("multiple copies of the same hash %v", hash)
		}
		seen[hash] = struct{}{}

		// Mark as known.
		peer.MarkTransaction(hash)
	}
	return nil
}
