# Wallet node state scheme: recommend `--state.scheme hash` for new datadirs

Pure-ASCII (RULE 5).

## Recommendation

Yes - the wallet's bundled node should default to `--state.scheme hash` for NEW
datadirs. Keep existing path-scheme datadirs as they are (the scheme cannot be
switched in place; it only applies when a datadir is first created).

## Why

The path scheme (pathdb) keeps only a bounded in-memory window of recent state
(128 diff layers) and flushes the persistent trie to disk periodically, not
every block. After an UNCLEAN shutdown (hard kill, power loss, OS sleep/crash),
it resumes from the last fully-persisted state and rewinds/re-executes forward
from there. If the node had not flushed for a long time, that rewind can be
enormous:

- Observed 2026-10-13: a path-scheme node that had not flushed state in ~5 days
  was hard-killed and rewound ~30,000 blocks on restart. Before the mining-safety
  guard added in this branch, `eth_getWork` then immediately served work on the
  stale head (height 37,642), which is how a deep stale block can be produced -
  the likely origin of the 15,359 stale-block incident.

The hash scheme commits each block's state trie to disk as it goes. An unclean
shutdown therefore loses at most the very tip (a block or two), never tens of
thousands of blocks, so there is no massive rewind and no stale-head window.

For a WALLET this trade-off is clear:
- Wallets run on consumer machines that are routinely slept, closed, and hard-
  killed - exactly the conditions that trigger the deep path-scheme rewind.
- A wallet follows the chain; it is not a high-throughput archive/RPC node where
  pathdb's disk/pruning advantages matter most.
- Crash-resilience (always resuming near the true head) is worth more to a wallet
  than pathdb's lower disk usage.

Cost: the hash scheme uses more disk and does not prune as aggressively. For a
wallet following a ~10s chain this is acceptable.

## Defense in depth (already landed on this branch)

Even on the path scheme, the remote sealer now refuses to serve work while
syncing/backfilling or when a seal-verified peer head is more than 64 blocks
ahead (see docs/sync-wedge-fixes.md and the work-gate), and the backfill
watchdog bounds a stuck gap-sync. Recommending the hash scheme for wallets is an
additional, independent safeguard against the rewind happening at all - not a
replacement for those guards.
