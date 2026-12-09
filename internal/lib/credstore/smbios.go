// Copyright (C) 2026 kleevitskiy <kleevitskiy@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

package credstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

var errSMBIOSUUIDUnavailable = errors.New("SMBIOS system UUID is not present")

// smbiosUUID parses the RawSMBIOSData buffer returned by the Windows RSMB
// provider. It has no OS dependencies so malformed firmware can be tested
// without Windows or access to the host's hardware identifiers.
func smbiosUUID(raw []byte) ([]byte, error) {
	// RawSMBIOSData: calling method, major, minor, DMI revision, DWORD length.
	if len(raw) < 8 {
		return nil, fmt.Errorf("truncated RawSMBIOSData header")
	}
	major, minor := raw[1], raw[2]
	if major < 2 {
		return nil, fmt.Errorf("SMBIOS %d.%d has no system UUID", major, minor)
	}
	length := binary.LittleEndian.Uint32(raw[4:8])
	if uint64(length) > uint64(len(raw)-8) {
		return nil, fmt.Errorf("truncated SMBIOS table")
	}
	hasUUID := major > 2 || minor >= 1
	table := raw[8 : 8+int(length)]
	var uuid []byte
	var seenSystem bool
	for len(table) > 0 {
		if len(table) < 4 {
			return nil, fmt.Errorf("truncated SMBIOS structure header")
		}
		kind, size := table[0], int(table[1])
		if size < 4 || size > len(table) {
			return nil, fmt.Errorf("invalid SMBIOS type %d structure length: %d", kind, size)
		}
		// Each formatted structure is followed by strings terminated by a
		// double NUL, including structures with no strings at all.
		end := bytes.Index(table[size:], []byte{0, 0})
		if end < 0 {
			return nil, fmt.Errorf("unterminated SMBIOS type %d string set", kind)
		}
		if kind == 127 {
			break // Bytes after End-of-Table may be firmware padding.
		}
		if kind == 1 {
			if seenSystem {
				return nil, fmt.Errorf("multiple SMBIOS system information structures")
			}
			if size < 8 {
				return nil, fmt.Errorf("truncated SMBIOS system information")
			}
			seenSystem = true
			if hasUUID {
				if size < 24 {
					return nil, fmt.Errorf("SMBIOS system information has no complete UUID")
				}
				uuid = table[8:24]
			}
		}
		table = table[size+end+2:]
	}
	if !hasUUID {
		return nil, fmt.Errorf("%w: SMBIOS 2.0 has no system UUID", errSMBIOSUUIDUnavailable)
	}
	if uuid == nil {
		return nil, fmt.Errorf("%w: system information not found", errSMBIOSUUIDUnavailable)
	}
	var allZero, allFF = true, true
	for _, b := range uuid {
		allZero = allZero && b == 0
		allFF = allFF && b == 0xff
	}
	if allZero || allFF {
		return nil, fmt.Errorf("%w (all zero or all FF)", errSMBIOSUUIDUnavailable)
	}
	// WMI/WMIC uses Windows GUID ordering even before SMBIOS 2.6. Do not
	// switch to network order for older tables as dmidecode does: that would
	// change the seed and make existing encrypted credentials unreadable.
	// https://lists.xen.org/archives/html/xen-devel/2026-01/msg00194.html
	// UUID contents are opaque in SMBIOS; RFC variant/version bits need not
	// be valid. Uppercase and the absence of braces are also part of the key.
	return []byte(fmt.Sprintf("%08X-%04X-%04X-%02X%02X-%X",
		binary.LittleEndian.Uint32(uuid[:4]),
		binary.LittleEndian.Uint16(uuid[4:6]),
		binary.LittleEndian.Uint16(uuid[6:8]), uuid[8], uuid[9], uuid[10:])), nil
}

// legacySMBIOSCredentials allows reading stores the old WMIC code wrote using
// a missing UUID. WMI documents all zeros for an unavailable UUID; some firmware
// exposes the all-FF sentinel instead. These public, shared identifiers must
// never key new stores. Only try them after an explicit UUID-unavailable error,
// never after an API failure or corrupt table, and never rewrite the file.
func legacySMBIOSCredentials(seedErr error, blob []byte) (Credentials, bool) {
	if !errors.Is(seedErr, errSMBIOSUUIDUnavailable) {
		return Credentials{}, false
	}
	for _, seed := range []string{
		"00000000-0000-0000-0000-000000000000",
		"FFFFFFFF-FFFF-FFFF-FFFF-FFFFFFFFFFFF",
	} {
		if creds, err := decryptWith([]byte(seed), blob); err == nil {
			return creds, true
		}
	}
	return Credentials{}, false
}
