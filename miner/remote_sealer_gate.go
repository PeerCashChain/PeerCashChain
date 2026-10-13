// Copyright 2026 The PeerCash authors
// This file is part of peercash, a fork of go-ethereum.
//
// peercash is free software: you can redistribute it and/or modify it under
// the terms of the GNU Lesser General Public License as published by the
// Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.

package miner

import "time"

// workGateMaxGap mirrors eth's maxGossipReorgDepth: if a seal-verified peer
// head is more than this many blocks above ours, we are meaningfully behind the
// network and must not hand out mining work - a block sealed on our stale head
// would be a deep stale block (the likely origin of the 15,359 incident: a
// path-scheme node rewound ~30k blocks after a hard kill and immediately served
// work at the stale height). 64 is comfortably more than any legitimate ~10s-PoW
// reorg.
const workGateMaxGap = 64

// workGateCap bounds how long the "peers are ahead" condition ALONE may withhold
// work. After this, work is served again (with a warning) so a peer lying about
// its height - or a gap we simply cannot close - can't halt mining forever. The
// syncing/backfilling condition is deliberately NOT capped: while actively
// catching up we always refuse. It is a var so tests can shorten it.
var workGateCap = 10 * time.Minute

// syncStatusReader is the view of node sync state the remote sealer needs to
// decide whether serving mining work is safe. It is implemented by
// *eth.Ethereum. VerifiedPeerHead MUST be a seal-verified height, never a
// peer's merely advertised number, or a lying peer could halt mining.
type syncStatusReader interface {
	Synced() bool             // node considers itself in sync
	Backfilling() bool        // a RandomX gap-sync is in progress
	VerifiedPeerHead() uint64 // highest seal-verified peer block number (0 if none)
}

// workGate decides whether to withhold mining work. behindSince is the caller's
// memory of when the "peers ahead" condition began (zero if not currently in
// it); the returned newBehindSince replaces it. refuse reports whether to
// withhold work; reason is a short string for the error/log (non-empty whenever
// something noteworthy happened, including the cap-exceeded resume).
//
// Precedence:
//   - backfilling or not-synced  -> always refuse (uncapped), timer reset.
//   - verified peer head > head+gap -> refuse, but only until workGateCap
//     elapses, after which serve work again (reason "peers-ahead-cap-exceeded").
//   - otherwise (within the gap)  -> serve, timer reset.
//
// It never considers the head's timestamp: a stale-head time rule would deadlock
// a small network (the sole miner refusing on an old head means no block is ever
// produced).
func workGate(st syncStatusReader, head uint64, behindSince, now time.Time) (refuse bool, reason string, newBehindSince time.Time) {
	if st.Backfilling() {
		return true, "backfilling", time.Time{}
	}
	if !st.Synced() {
		return true, "not synced", time.Time{}
	}
	if vph := st.VerifiedPeerHead(); vph > head+workGateMaxGap {
		if behindSince.IsZero() {
			behindSince = now
		}
		if now.Sub(behindSince) >= workGateCap {
			// Cap exceeded: resume serving despite the gap, so a lying or
			// unreachable peer can't halt mining indefinitely.
			return false, "peers-ahead-cap-exceeded", behindSince
		}
		return true, "peers ahead", behindSince
	}
	return false, "", time.Time{}
}
