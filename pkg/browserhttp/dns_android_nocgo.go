// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// SPDX-License-Identifier: MIT OR GPL-3.0-or-later

//go:build android && !cgo

package browserhttp

// systemResolver: pure-Go build (Termux) — netd is out of reach, ask public DNS.
const systemResolver = false
