# Claude Code - Mainnet Scaffolding Kickoff

How to drive Claude Code through building the `mainnet/` sibling directory safely.
Read the short "how to use this" note, then paste the PROMPT block.

---

## How to use this

1. Put `CLAUDE.md` and `PEERCASH-MAINNET-CHECKLIST.md` at the **repo root** (above both
   `testnet/` and `mainnet/`), so Claude Code reads the context automatically.
2. Make sure the repo is laid out (or will be) as siblings - NOT mainnet nested in testnet:
   ```
   peercash-node/
     CLAUDE.md
     PEERCASH-MAINNET-CHECKLIST.md
     testnet/        (existing, known-good)
     mainnet/        (to be created)
   ```
3. Paste the PROMPT below as your first message to Claude Code.
4. **Review its PLAN before letting it write anything.** It is instructed to plan first.
5. Nothing about genesis is final until YOU run the genesis tests (see the checklist RULE 4).

---

## PROMPT - paste this to Claude Code

```
Read CLAUDE.md and PEERCASH-MAINNET-CHECKLIST.md at the repo root first - they contain
hard rules you must follow.

TASK: Scaffold a new `mainnet/` directory as a SIBLING of the existing `testnet/`
directory (NOT nested inside testnet). Mirror testnet's structure and setup as the
known-good template, but adapted for mainnet.

WORK IN TWO STEPS. Do step 1 and STOP for my review before doing step 2.

STEP 1 - PLAN ONLY (write nothing yet):
Produce a plan that lists:
  a) Every file/dir you will create under mainnet/, and which testnet file each is
     based on.
  b) A table of EVERY value that must DIFFER between testnet and mainnet - at minimum:
       - chainId: testnet 563321  ->  mainnet 620156
       - networkId: match chainId (620156)
       - datadir path (separate from testnet's)
       - systemd service name (separate from peercash-testnet.service)
       - RPC/WS bind + domains (mainnet uses rpc.peercash.io / ws / explorer.peercash.io)
       - genesis params (see constraints below)
       - any ports, bootnode config, or network-name strings
  c) Anything you are UNSURE about or that needs my decision - list it explicitly.
  d) Confirm you will NOT copy any testnet value that should be mainnet-specific
     (call out the cross-contamination risks you see).

STEP 2 - EXECUTE (only after I approve the plan):
Create the mainnet/ scaffolding per the approved plan.

HARD CONSTRAINTS (from CLAUDE.md - do not violate):
- Do NOT rename eth_* RPC methods or EVM internals (RULE 1). Brand only user-facing layer.
- Do NOT finalize or stamp a mainnet genesis. For genesis, PROPOSE the parameters
  (chainId 620156, block time ~10s, difficulty, reward schedule) and present them for my
  review. The genesis alloc MUST be empty (no premine) - verify and state this explicitly.
- Keep mainnet and testnet configs strictly separate - no shared datadir, service, or port.
- Keep the diff from upstream go-ethereum minimal (RULE 2).
- Any files that will be pasted onto the server must be pure ASCII (RULE 5).
- Genesis is irreversible; it is a human-gated decision (RULE 6). You scaffold and
  propose; I verify and decide.

ALSO PRODUCE: a genesis reliability test script (bash) that, given the mainnet
genesis.json, will on a clean temp datadir: init N times and confirm the genesis hash is
identical every run (flag any mismatch), start the node and confirm it's healthy, and
report pass/fail. I will run this myself before treating any genesis as real.

Start with STEP 1 (the plan). Do not write files yet.
```

---

## What to check in its STEP 1 plan before approving

- [ ] It's creating `mainnet/` as a **sibling**, not inside `testnet/`.
- [ ] The differ-table has chainId **620156** and networkId **620156** (not 563321 anywhere in mainnet).
- [ ] **Separate datadir** and **separate systemd service** from testnet.
- [ ] Genesis **alloc is empty** (no premine) - it should state this.
- [ ] It is **proposing** genesis params, not finalizing them.
- [ ] Mainnet domains (rpc/explorer.peercash.io), not testnet's.
- [ ] It flagged anything it's unsure about rather than guessing.

If the plan copies a testnet value that should be mainnet-specific, or finalizes genesis,
send it back - that's exactly the cross-contamination / irreversibility risk the sibling
layout + plan-first step exist to catch.

---

## After it scaffolds (your steps, not Claude Code's)

1. **Run the genesis test script** it produced - confirm deterministic hash + reliable
   start across many runs (checklist RULE 4). Do NOT skip this.
2. **Multi-node check** - start 2 nodes from the same mainnet genesis + bootnode config and
   confirm they agree on the genesis hash and peer with each other.
3. **Verify empty alloc** - confirm zero pre-funded accounts in the genesis.
4. Only once genesis passes: **freeze genesis.json and record its SHA256** - treat it as
   immutable from that point.
5. Everything else (bootnodes, RPC, explorer, website, registry PR) proceeds per the
   checklist - and the registry PR waits until rpc.peercash.io is live returning 620156.
