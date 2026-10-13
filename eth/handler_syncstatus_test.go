// Copyright 2026 The PeerCash authors
// This file is part of peercash, a fork of go-ethereum.
//
// peercash is free software: you can redistribute it and/or modify it under
// the terms of the GNU Lesser General Public License as published by the
// Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.

package eth

import (
	"testing"

	"github.com/ethereum/go-ethereum/core/rawdb"
)

// TestSyncStatusDuringBackfill verifies that syncStatus (which feeds
// eth_syncing) reports progress only while a RandomX backfill is genuinely
// behind its target - the fix for eth_syncing reading false during a backfill.
func TestSyncStatusDuringBackfill(t *testing.T) {
	chain, _, db := randomXTestChain(t, 5, rawdb.PathScheme) // head = 5
	defer chain.Stop()
	h := makeHandler(t, chain, db)

	// Not backfilling: eth_syncing must report "not syncing".
	if active, _, _, _ := h.syncStatus(); active {
		t.Fatal("expected inactive when no backfill is running")
	}

	// In-flight backfill from head 5 toward 100.
	h.backfilling.Store(true)
	h.backfillStart.Store(5)
	h.backfillTarget.Store(100)
	active, start, current, highest := h.syncStatus()
	if !active || start != 5 || current != 5 || highest != 100 {
		t.Fatalf("active=%v start=%d current=%d highest=%d; want true/5/5/100", active, start, current, highest)
	}

	// Target already reached (current >= highest): report caught up, not syncing.
	h.backfillTarget.Store(5)
	if active, _, _, _ := h.syncStatus(); active {
		t.Fatal("expected inactive once the backfill target is reached")
	}
}
