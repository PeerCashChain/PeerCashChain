// Copyright 2026 The PeerCash authors
// This file is part of peercash, a fork of go-ethereum.
//
// peercash is free software: you can redistribute it and/or modify it under
// the terms of the GNU Lesser General Public License as published by the
// Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.

//go:build !randomx

package randomx

// usingStub is true when this binary was built WITHOUT the `randomx` tag and so
// seals/verifies with the keccak stub (bindings_stub.go) instead of real
// RandomX. AssertProductionReady refuses to run such a build on a real PeerCash
// network (see selfcheck.go) - it rejects every canonical block and can never
// sync, which is exactly the 2026-10-09 "invalid mix digest" failure.
const usingStub = true
