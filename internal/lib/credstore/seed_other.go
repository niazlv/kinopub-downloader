// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// Copyright (C) 2026 kleevitskiy <kleevitskiy@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

//go:build !linux && !windows

package credstore

// legacySeeds returns seeds older versions may have encrypted with, tried only
// when the primary seed fails. macOS has always derived the key from a stable
// hardware identifier, so there is no legacy seed there.
func legacySeeds() [][]byte { return nil }
