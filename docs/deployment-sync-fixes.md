# Deployment runbook - sync-wedge fixes (A-D)

How to roll the gossip/backfill hardening (commit afdea236f on branch
`fix/gossip-admission-backfill-guards`) to the fleet and the wallet.

> These are node-local networking/sync changes. NOT a consensus change, NOT a
> hard fork, NO genesis change. Old and new binaries are fully compatible on the
> same chain, so you roll one node at a time with no coordination. NO resync is
> required: each node reopens the same datadir on the same block. The chain, all
> blocks, and all balances are untouched.

## 0. Pre-flight (decide + version)

- [ ] Review the diff one more time (`git show afdea236f`, `eth/handler_eth.go`,
      `eth/handler_backfill_test.go`).
- [ ] DECISION: ship A-D only now, or add the RequiredBlocks checkpoints
      (Option B) first and cut one combined release. The committed branch is
      A-D only.
- [ ] Merge path: open a PR, review, merge to `main`, then TAG a release
      (e.g. `vX.Y.Z`) so every box builds from a fixed commit, not a moving
      branch.
- [ ] Bump the node version string and plan to publish SHA256 checksums for each
      built binary (release convention).

## 1. Build the binaries (do this while nodes keep running)

Confirm the toolchain is Go 1.24.0 on every build host (newer Go breaks the
cockroachdb/swiss dependency).

### Linux droplets (build on each server, or build once per identical arch)

```
export CGO_LDFLAGS="-L$HOME/RandomX/build -lrandomx -lstdc++ -lm"
# If headers aren't found, also: export CGO_CFLAGS="-I$HOME/RandomX/src"
go build -o peercash ./cmd/geth
sha256sum peercash          # record it
./peercash version          # sanity check it runs
```

### Windows miner node (MSYS2 UCRT64 shell)

```
export CGO_CFLAGS="-I/c/Users/b_str/peercash-chain/RandomX/src"
export CGO_LDFLAGS="-L/c/Users/b_str/peercash-chain/RandomX -lrandomx -lstdc++"
"$(go env GOPATH)/bin/go1.24.0.exe" build -o build/bin/peercash.exe ./cmd/geth
sha256sum build/bin/peercash.exe   # record it
./build/bin/peercash.exe version
```

## 2. Roll node-by-node (one at a time, keep an RPC serving)

Order: Windows miner -> NYC3 (167.71.85.230) -> PeerMain1 (134.122.29.72).
Never update all at once.

For each node:

- [ ] Binary is already built (step 1) and its SHA256 recorded.
- [ ] Keep the CURRENT binary for rollback: `cp /usr/local/bin/peercash
      /usr/local/bin/peercash.prev` (Windows: copy the old exe aside).
- [ ] Stop the node service/process.
      - Linux: `sudo systemctl stop <mainnet node service>`
        (confirm the unit name - the running mainnet node is `peercash-new`).
      - Windows: stop the node process however you run it.
- [ ] Swap in the new binary:
      - Linux: `sudo mv peercash /usr/local/bin/peercash`
      - Windows: replace `build/bin/peercash.exe`.
- [ ] Start the service/process again.
      - Linux: `sudo systemctl start <mainnet node service>`
- [ ] VERIFY before touching the next node (see section 3).
- [ ] Only then move to the next node.

The droplets stay on their current flags (`--state.scheme hash --gcmode
archive`) - unchanged. The Windows miner node + its bridge + XMRig keep their
current setup; only the node binary changes.

## 3. Verify (per node, before moving on)

- [ ] Service is active and the process stays up (no crash loop).
- [ ] Head advances within a block time or two of restart.
- [ ] Peers reconnect (peer count returns to normal).
- [ ] Logs show NORMAL operation, and the new benign admission messages may
      appear (these are EXPECTED and good):
      - `Ignoring deep propagated block`
      - `Ignoring already-known propagated block`
      - `RandomX backfill refused: common ancestor too deep`
- [ ] Logs DO NOT show the wedge signature over a full peer-reconnect cycle:
      - `Truncating from head type=state`
      - endless `Importing heavy sidechain segment`
- [ ] RPC responds (block number, peer count) on nodes that serve RPC.

## 4. Rollback (if a node misbehaves)

- [ ] Stop the service/process.
- [ ] Swap the old binary back (`peercash.prev` -> `peercash`).
- [ ] Start it again. No resync, no data change - it is the same datadir.
- [ ] Note what went wrong before retrying.

## 5. Wallet release (work in parallel, SHIP LAST)

The wallet bundles its own node binary (mainnet miner-node). Updating it means
cutting a new wallet version.

- [ ] Rebuild the node binary for the wallet's target platform(s) from the same
      tagged commit; record SHA256s.
- [ ] Bundle it into the wallet app and build the wallet release.
- [ ] The wallet node stays on its DEFAULT path scheme - no config change needed
      (Fix A protects path-scheme nodes; do not force archive on end users).
- [ ] If shipping checkpoints (Option B), make sure the bundled binary includes
      them.
- [ ] RELEASE TO USERS ONLY AFTER the fleet has run the new binary cleanly for a
      while - the wallet is the slowest surface to roll back.

## 6. Post-deploy

- [ ] Publish the release notes + SHA256 checksums.
- [ ] Keep watching fleet logs for a few days for the wedge signatures.
- [ ] If not already done, schedule the follow-ups in `sync-wedge-fixes.md`
      (Fix E, catchupLoop peer-height) and the RequiredBlocks checkpoints.
