// Copyright 2026 The PeerCash authors
// This file is part of peercash, a fork of go-ethereum.
//
// peercash is free software: you can redistribute it and/or modify it under
// the terms of the GNU Lesser General Public License as published by the
// Free Software Foundation, either version 3 of the License, or (at your
// option) any later version.

//go:build randomx

package randomx

// usingStub is false in the production build: this binary was compiled with the
// `randomx` tag, so the cgo RandomX binding (bindings_cgo.go) is linked. See
// AssertProductionReady in selfcheck.go.
const usingStub = false
