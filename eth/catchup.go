// Copyright 2026 The Ducros authors
// This file is part of duchain, a fork of go-ethereum.
//
// duchain is free software: you can redistribute it and/or modify it under
// the terms of the GNU Lesser General Public License as published by the
// Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.

package eth

import "time"

// catchupInterval is how often we check whether any connected peer is ahead
// of our local chain.
const catchupInterval = 5 * time.Second

const (
	// catchupMissLimit is how many consecutive catchup attempts that leave our
	// head unchanged are tolerated before we start backing off. A legitimate
	// multi-batch catch-up advances the head and so never reaches this; only a
	// peer advertising a head it cannot actually serve stalls here.
	catchupMissLimit = 3
	// catchupBackoffBase / catchupBackoffMax bound the doubling back-off applied
	// after repeated no-progress attempts, so one peer advertising an unreachable
	// head throttles us to at most one attempt per catchupBackoffMax instead of
	// re-entering backfill every catchupInterval (which, while backfilling, also
	// withholds eth_getWork from any attached pool miner).
	catchupBackoffBase = 10 * time.Second
	catchupBackoffMax  = 2 * time.Minute
)

// catchupDecision is the pure back-off state machine behind tryCatchup, split out
// for unit testing. Inputs: our current head, our head at the previous attempt,
// the running miss count, the current back-off deadline, and now. It returns
// whether to SKIP this attempt plus the updated (misses, backoffTill). Forward
// progress (head > lastHead) clears misses and back-off; a no-progress attempt
// increments misses and, past catchupMissLimit, arms a doubling, capped back-off.
func catchupDecision(head, lastHead uint64, misses int, backoffTill, now time.Time) (skip bool, nextMisses int, nextBackoff time.Time) {
	if head > lastHead { // made progress since last attempt - all clear
		return false, 0, time.Time{}
	}
	if now.Before(backoffTill) { // still cooling down from earlier misses
		return true, misses, backoffTill
	}
	nextMisses, nextBackoff = misses, backoffTill
	if lastHead != 0 && head <= lastHead { // a real no-progress attempt (not the first)
		nextMisses++
		if nextMisses >= catchupMissLimit {
			shift := nextMisses - catchupMissLimit
			if shift > 5 {
				shift = 5
			}
			backoff := catchupBackoffBase << uint(shift)
			if backoff > catchupBackoffMax {
				backoff = catchupBackoffMax
			}
			nextBackoff = now.Add(backoff)
		}
	}
	return false, nextMisses, nextBackoff
}

// catchupLoop periodically checks whether any connected peer is ahead of our
// local chain and, if so, triggers the existing RandomX backfill mechanism
// (startBackfill/backfill in handler_eth.go) to pull the missing blocks.
//
// Without this, backfill only ever fires reactively, from inside
// handleNewBlock, when a freshly gossiped block turns out to be more than
// one ahead of our head. A node that's behind but doesn't happen to receive
// a fresh gossiped block while connected — or whose connection to an
// actively-mining peer keeps dropping and re-establishing — never gets that
// trigger and stays stuck indefinitely, since duchain runs no other sync
// path (see f23e14bab). Root-caused live: the RPC node sat at block 0 for
// ~20 minutes with a stable peer at block 186+, because no NewBlock gossip
// ever happened to land during a connected window.
//
// This loop is the missing proactive trigger. It doesn't fetch anything
// itself — it just periodically asks "is any peer ahead of me?" and, if so,
// hands off to the same backfill() that already does proper common-ancestor
// resolution and peer banning on bad data. startBackfill's CompareAndSwap
// guard makes it safe to call repeatedly even if a reactive backfill from
// handleNewBlock is already in flight.
func (h *handler) catchupLoop() {
	defer h.wg.Done()

	ticker := time.NewTicker(catchupInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			h.tryCatchup()
		case <-h.quitSync:
			return
		}
	}
}

// tryCatchup finds whichever connected peer reports the highest block and,
// if it's ahead of our local head, triggers a backfill from it.
func (h *handler) tryCatchup() {
	// A backfill is already running - let it work; don't start another or judge
	// progress mid-flight.
	if h.backfilling.Load() {
		return
	}
	head := h.chain.CurrentBlock().Number.Uint64()

	// Highest peer-advertised head.
	var (
		best      *ethPeer
		bestBlock uint64
	)
	for _, peer := range h.peers.all() {
		rng := peer.BlockRange()
		if rng == nil {
			continue
		}
		if best == nil || rng.LatestBlock > bestBlock {
			best = peer
			bestBlock = rng.LatestBlock
		}
	}
	if best == nil || bestBlock <= head {
		// In step with (or ahead of) every peer - clear any back-off state.
		h.lastCatchupHead, h.catchupMisses, h.catchupBackoffTill = head, 0, time.Time{}
		return
	}

	// A peer claims to be ahead. Run the back-off state machine so a peer
	// advertising a head it cannot serve can't pin us re-entering backfill every
	// interval (the advertised height is unverified, unlike verifiedPeerHead).
	skip, misses, backoff := catchupDecision(head, h.lastCatchupHead, h.catchupMisses, h.catchupBackoffTill, time.Now())
	h.catchupMisses, h.catchupBackoffTill = misses, backoff
	if skip {
		return
	}
	h.lastCatchupHead = head
	(*ethHandler)(h).startBackfill(best.Peer, bestBlock)
}
