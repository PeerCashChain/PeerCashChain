# PeerCash release checklist

Pure-ASCII (RULE 5). Run this for every binary handed to anyone - node AND
wallet - before release.

## RandomX build integrity (MANDATORY)

The 2026-10-09 incident: a Windows build shipped the keccak *stub* hasher
instead of real RandomX because it was compiled without `-tags randomx`. It
rejected mainnet block 1 with "invalid mix digest", dropped every peer, and
could never sync. `CGO_ENABLED=1` is NOT sufficient - the `randomx` BUILD TAG is
what selects the real hasher (consensus/randomx/bindings_cgo.go) over the stub
(bindings_stub.go).

For every release binary:

1. Build with the tag:

       go build -tags randomx ./cmd/peercash        # (+ cgo RandomX lib linked)

2. Confirm the tag is actually in the binary:

       go version -m <binary> | grep -- '-tags=randomx'

   This MUST print a line containing `build -tags=randomx`. If it does not, the
   binary is a stub build - discard it.

3. Startup self-check is built in (consensus/randomx/selfcheck.go). A node whose
   chain ID is mainnet (620156) or testnet (563321) will:
     (a) refuse to start (log.Crit) if the keccak stub is compiled in; and
     (b) refuse to start if its RandomX hasher cannot reproduce the canonical
         mainnet block-1 seal (catches a wrong/miscompiled librandomx too).
   Smoke-test: start the binary against mainnet/testnet once and confirm it does
   NOT log.Crit with "RandomX build self-check failed".

4. Run the read-only seal-check tool against live mainnet, for EVERY release
   binary (node and wallet - build the tool with the same toolchain):

       go build -tags randomx ./cmd/peercash-sealcheck
       peercash-sealcheck -rpc https://rpc.peercash.io -blocks 1,2048,68047

   It must print PASS for every block and "all N seal checks passed". A stub /
   wrong-library build prints FAIL and exits non-zero.

5. Record and publish, per artifact:
     - sha256 of the binary
     - the full `go version -m <binary>` output (proves the `-tags=randomx`
       line and the exact VCS revision)

Do not hand over any artifact that fails steps 2-4.
