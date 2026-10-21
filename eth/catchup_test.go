// Copyright 2026 The Ducros authors
// This file is part of duchain, a fork of go-ethereum.
//
// duchain is free software: you can redistribute it and/or modify it under
// the terms of the GNU Lesser General Public License as published by the
// Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.

package eth

import (
	"testing"
	"time"
)

// TestHeadIsRecent checks the broadcast recency gate that lets a miner's own
// freshly sealed blocks propagate even while a backfill is running, while still
// suppressing re-announcement of old blocks a catch-up walks the head through.
func TestHeadIsRecent(t *testing.T) {
	const now = int64(1_000_000)
	win := int64(broadcastRecencyWindow / time.Second)

	cases := []struct {
		name       string
		headerTime int64
		want       bool
	}{
		{"now", now, true},
		{"just inside window", now - win, true},
		{"just outside window", now - win - 1, false},
		{"far in the past (backfilled block)", now - 100000, false},
		{"future-dated (clock skew) counts as recent", now + 100, true},
	}
	for _, c := range cases {
		if got := headIsRecent(uint64(c.headerTime), now); got != c.want {
			t.Errorf("%s: headIsRecent(%d, %d) = %v, want %v", c.name, c.headerTime, now, got, c.want)
		}
	}
}

// TestCatchupDecision exercises the back-off state machine that stops a peer
// advertising an unreachable head from pinning us re-entering backfill every
// interval, without ever throttling a catch-up that is making real progress.
func TestCatchupDecision(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	past := now.Add(-time.Hour)
	future := now.Add(time.Hour)

	t.Run("progress clears misses and back-off", func(t *testing.T) {
		skip, misses, backoff := catchupDecision(150, 100, 2, future, now)
		if skip || misses != 0 || !backoff.IsZero() {
			t.Fatalf("progress: got skip=%v misses=%d backoff=%v; want false,0,zero", skip, misses, backoff)
		}
	})

	t.Run("first attempt (lastHead 0) proceeds, no miss", func(t *testing.T) {
		skip, misses, _ := catchupDecision(100, 0, 0, time.Time{}, now)
		if skip || misses != 0 {
			t.Fatalf("first attempt: got skip=%v misses=%d; want false,0", skip, misses)
		}
	})

	t.Run("no progress below limit accumulates misses, still attempts", func(t *testing.T) {
		skip, misses, backoff := catchupDecision(100, 100, 0, time.Time{}, now)
		if skip || misses != 1 || !backoff.IsZero() {
			t.Fatalf("miss 1: got skip=%v misses=%d backoff=%v; want false,1,zero", skip, misses, backoff)
		}
	})

	t.Run("reaching the miss limit arms a back-off", func(t *testing.T) {
		skip, misses, backoff := catchupDecision(100, 100, catchupMissLimit-1, time.Time{}, now)
		if skip || misses != catchupMissLimit {
			t.Fatalf("at limit: got skip=%v misses=%d; want false,%d", skip, misses, catchupMissLimit)
		}
		if want := now.Add(catchupBackoffBase); !backoff.Equal(want) {
			t.Fatalf("at limit: backoff=%v want %v", backoff, want)
		}
	})

	t.Run("within back-off window we skip", func(t *testing.T) {
		skip, misses, backoff := catchupDecision(100, 100, catchupMissLimit, future, now)
		if !skip || misses != catchupMissLimit || !backoff.Equal(future) {
			t.Fatalf("cooling down: got skip=%v misses=%d backoff=%v; want true,%d,unchanged", skip, misses, backoff, catchupMissLimit)
		}
	})

	t.Run("back-off grows then caps at max", func(t *testing.T) {
		// Many misses: shift is capped at 5, and the resulting window at catchupBackoffMax.
		_, _, backoff := catchupDecision(100, 100, 100, past, now)
		if want := now.Add(catchupBackoffMax); !backoff.Equal(want) {
			t.Fatalf("cap: backoff=%v want %v", backoff, want)
		}
	})
}
