// Copyright 2026 The PeerCash authors
// This file is part of peercash, a fork of go-ethereum.
//
// peercash is free software: you can redistribute it and/or modify it under
// the terms of the GNU Lesser General Public License as published by the
// Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.

package miner

import (
	"testing"
	"time"
)

// fakeStatus is a controllable syncStatusReader for the work-gate tests.
type fakeStatus struct {
	synced      bool
	backfilling bool
	vph         uint64
}

func (f fakeStatus) Synced() bool             { return f.synced }
func (f fakeStatus) Backfilling() bool        { return f.backfilling }
func (f fakeStatus) VerifiedPeerHead() uint64 { return f.vph }

var gateNow = time.Unix(1_000_000, 0)

// refuses while a backfill is running (uncapped: condition 1).
func TestWorkGateRefusesDuringBackfill(t *testing.T) {
	st := fakeStatus{synced: true, backfilling: true, vph: 100}
	refuse, reason, nb := workGate(st, 100, time.Time{}, gateNow)
	if !refuse {
		t.Fatalf("expected refuse while backfilling, reason=%q", reason)
	}
	if !nb.IsZero() {
		t.Fatalf("backfill refusal must not start the peers-ahead cap timer")
	}
}

// refuses while not yet synced.
func TestWorkGateRefusesWhenNotSynced(t *testing.T) {
	st := fakeStatus{synced: false}
	if refuse, _, _ := workGate(st, 100, time.Time{}, gateNow); !refuse {
		t.Fatal("expected refuse while not synced")
	}
}

// refuses when a verified peer head is more than 64 ahead, and starts the timer.
func TestWorkGateRefusesWhenPeersFarAhead(t *testing.T) {
	st := fakeStatus{synced: true, vph: 100 + workGateMaxGap + 1}
	refuse, reason, nb := workGate(st, 100, time.Time{}, gateNow)
	if !refuse || reason != "peers ahead" {
		t.Fatalf("expected peers-ahead refusal, got refuse=%v reason=%q", refuse, reason)
	}
	if nb != gateNow {
		t.Fatalf("expected behindSince set to now, got %v", nb)
	}
	// Exactly at the gap (64) is within tolerance: serve.
	if refuse, _, _ := workGate(fakeStatus{synced: true, vph: 100 + workGateMaxGap}, 100, time.Time{}, gateNow); refuse {
		t.Fatal("a peer head exactly maxGap ahead must not refuse")
	}
}

// resumes serving once the gap closes, and clears the timer.
func TestWorkGateResumesAfterGapCloses(t *testing.T) {
	behind := gateNow.Add(-time.Minute) // we were already behind
	st := fakeStatus{synced: true, vph: 110}
	refuse, reason, nb := workGate(st, 100, behind, gateNow) // gap now 10 (<64)
	if refuse {
		t.Fatalf("expected serve once caught up, reason=%q", reason)
	}
	if !nb.IsZero() {
		t.Fatalf("expected cap timer reset once caught up, got %v", nb)
	}
}

// resumes after the 10-minute cap even with a peer stuck claiming a high head
// (defense in depth: a lying/unreachable peer can't halt mining forever).
func TestWorkGateCapResumesDespiteLyingPeer(t *testing.T) {
	st := fakeStatus{synced: true, vph: 100 + 1_000_000}
	behind := gateNow // condition-2 started now

	// Just before the cap: still refusing.
	if refuse, _, _ := workGate(st, 100, behind, behind.Add(workGateCap-time.Second)); !refuse {
		t.Fatal("expected still refusing just before the cap")
	}
	// At/after the cap: serve despite the (persisting) gap.
	refuse, reason, _ := workGate(st, 100, behind, behind.Add(workGateCap))
	if refuse {
		t.Fatalf("expected serve after cap, reason=%q", reason)
	}
	if reason != "peers-ahead-cap-exceeded" {
		t.Fatalf("expected cap-exceeded reason, got %q", reason)
	}
}

// never refuses merely because the head is old: workGate has no head-timestamp
// input, so no passage of wall-clock time alone can withhold work from a synced,
// caught-up node (a stale-head time rule would deadlock a single-miner network).
func TestWorkGateIgnoresHeadAge(t *testing.T) {
	st := fakeStatus{synced: true, vph: 100} // caught up
	farFuture := gateNow.Add(100 * 24 * time.Hour)
	if refuse, reason, _ := workGate(st, 100, time.Time{}, farFuture); refuse {
		t.Fatalf("must not refuse a synced, caught-up node regardless of time, reason=%q", reason)
	}
}
