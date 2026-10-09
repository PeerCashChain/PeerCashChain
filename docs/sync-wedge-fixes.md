# Sync-wedge incident (2026-10-09) - fixes and follow-ups

Node-local admission and sync-policy hardening for the RandomX gossip/backfill
path. These are NOT consensus changes and need NO hard fork: they change only
which announcements a node chooses to act on, never block validity or the
canonical chain. All code lives in `eth/handler_eth.go` (+ watchdog in the same
file); tests in `eth/handler_backfill_test.go`.

## Background

Both mainnet RPC nodes wedged on 2026-10-09 after a peer gossiped a stale,
non-canonical block ~26k blocks below head. The old `handleNewBlock` fed any
block with `number <= head+1` straight into `InsertChain`. On the path state
scheme, inserting such a deep side block makes `insertSideChain` call
`triedb.Recover`, which rewinds the persistent trie to the fork point
("Truncating from head") and then re-executes every block since - wedging the
node. A separate variant was triggered by a slow peer: `findCommonAncestor`
treated any header-fetch timeout as a hash mismatch, collapsing the bisection
toward genesis and re-importing blocks we already had.

## Fixes shipped

- **A - deep/stale gossip admission** (`handleNewBlock`): drop already-known
  blocks and any block forking more than `maxGossipReorgDepth` (64) below head,
  before any PoW verification or insertion. 64 sits inside pathdb's 128
  in-memory diff layers, so any accepted side block has a live parent state and
  the destructive `Recover` path is never reached, on any state scheme.
- **B - common-ancestor error handling + depth guard** (`findCommonAncestor`,
  `backfillWith`): a failed/timed-out probe is retried up to
  `backfillFetchAttempts` (3) and then aborts the backfill; only a genuine hash
  mismatch lowers the search bound. A resolved ancestor deeper than
  `maxGossipReorgDepth` below head is refused and the peer is struck.
- **C - already-canonical skip** (`backfillWith`): blocks we already hold
  canonically (`GetCanonicalHash(n) == block.Hash()`) are skipped, so an
  undershot ancestor cannot re-import/re-execute known blocks.
- **D - backfill watchdog** (`launchBackfill`): the single-flight `backfilling`
  guard is released no later than `backfillTimeout` (10m) after a run starts,
  even if the worker is stuck, so a wedged backfill cannot permanently block
  future syncs or silence `minedBroadcastLoop`. The context is also cancelled so
  a cooperative worker bails between inserts.

Operational note: `--state.scheme hash --gcmode archive` is defense-in-depth and
masks the pathology, but the DEFAULT scheme is path, so these code fixes are the
real remedy and must ship to every node, including the wallet's bundled binary.

## TODO - deferred follow-ups (next pass)

These were intentionally left out of the incident fix to keep the diff surgical.

- [ ] **Fix E - broadcast guard for stale/backward heads** (`minedBroadcastLoop`,
  `eth/handler.go`). `minedBroadcastLoop` re-broadcasts every `ChainHeadEvent`
  (except while `backfilling`). A node that reorgs its head backward could
  therefore amplify an old block to peers. Only broadcast when the head actually
  advanced and the head block is recent (e.g. timestamp within a sane window).
  Low impact given Fix A, but cheap insurance against amplification.

- [ ] **catchupLoop trusts unauthenticated peer-advertised height**
  (`eth/catchup.go`). `tryCatchup` picks the peer with the highest advertised
  `BlockRange().LatestBlock` and triggers a backfill toward it. A peer can lie
  about its height to force repeated common-ancestor probes every 5s. Fix B
  blunts the damage (a lying/slow peer now aborts instead of wedging), but
  consider: rate-limiting catchup per peer, requiring the advertised height to
  be corroborated, and/or striking peers that advertise heights they cannot
  then serve.
