// Copyright (c) 2026 Kristoffer Dalby
// SPDX-License-Identifier: EUPL-1.2

package niximport

// Helpers for tests that need the cache package, which imports this one.
var (
	BuildNarFor    = buildNarFor
	FakeNixStore   = fakeNixStore
	NarInfoFor     = narInfoFor
	StoreFixture   = storeFixture
	SynthStorePath = synthStorePath
)

const TestNarURL = testNarURL
