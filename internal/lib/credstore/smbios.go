// Copyright (C) 2026 kleevitskiy <kleevitskiy@gmail.com>
// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

package credstore

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
)

var errSMBIOSUUIDUnavailable = errors.New("SMBIOS system UUID is not present")

// systemUUID finds the 16 raw UUID bytes in the RawSMBIOSData buffer returned
// by the Windows RSMB provider. It has no OS dependencies so malformed firmware
// can be tested without Windows or access to the host's hardware identifiers.
func systemUUID(raw []byte) ([]byte, error) {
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
	for len(table) > 0 {
		if len(table) < 4 {
			return nil, fmt.Errorf("truncated SMBIOS structure header")
		}
		kind, size := table[0], int(table[1])
		if size < 4 || size > len(table) {
			return nil, fmt.Errorf("invalid SMBIOS type %d structure length: %d", kind, size)
		}
		if kind == 127 {
			break // Bytes after End-of-Table may be firmware padding.
		}
		if kind == 1 {
			// Stop here: a defect further down the table says nothing about
			// the UUID, and rejecting it would lock the user out of `login`.
			if !hasUUID {
				return nil, fmt.Errorf("%w: SMBIOS 2.0 has no system UUID", errSMBIOSUUIDUnavailable)
			}
			if size < 24 {
				return nil, fmt.Errorf("%w: system information has no complete UUID", errSMBIOSUUIDUnavailable)
			}
			uuid := table[8:24]
			if allBytes(uuid, 0) || allBytes(uuid, 0xff) {
				return nil, fmt.Errorf("%w (all zero or all FF)", errSMBIOSUUIDUnavailable)
			}
			return uuid, nil
		}
		// Each formatted structure is followed by strings terminated by a
		// double NUL, including structures with no strings at all.
		end := bytes.Index(table[size:], []byte{0, 0})
		if end < 0 {
			return nil, fmt.Errorf("unterminated SMBIOS type %d string set", kind)
		}
		table = table[size+end+2:]
	}
	return nil, fmt.Errorf("%w: system information not found", errSMBIOSUUIDUnavailable)
}

func allBytes(b []byte, want byte) bool {
	return bytes.Count(b, []byte{want}) == len(b)
}

// smbiosUUID renders the system UUID the way WMIC did.
func smbiosUUID(raw []byte) ([]byte, error) {
	uuid, err := systemUUID(raw)
	if err != nil {
		return nil, err
	}
	// WMI/WMIC uses Windows GUID ordering even before SMBIOS 2.6. Do not
	// switch to network order for older tables as dmidecode does: that would
	// change the seed and make existing encrypted credentials unreadable.
	// https://lists.xen.org/archives/html/xen-devel/2026-01/msg00194.html
	// UUID contents are opaque in SMBIOS; RFC variant/version bits need not
	// be valid. Uppercase and the absence of braces are also part of the key.
	return []byte(fmt.Sprintf("%08X-%04X-%04X-%X-%X",
		binary.LittleEndian.Uint32(uuid[:4]),
		binary.LittleEndian.Uint16(uuid[4:6]),
		binary.LittleEndian.Uint16(uuid[6:8]), uuid[8:10], uuid[10:])), nil
}

// legacySMBIOSSeeds returns what WMIC-era versions may have keyed a store on
// when that differs from today's seed. They only open existing files; nothing
// new is ever encrypted with them.
//
//   - No UUID: the placeholder. WMI documents all zeros, some firmware exposes
//     all FF instead.
//   - A UUID: the same bytes in table order. Wine's wmic prints them unswapped,
//     and Microsoft does not document which order WMI promises.
func legacySMBIOSSeeds(raw []byte) [][]byte {
	uuid, err := systemUUID(raw)
	if errors.Is(err, errSMBIOSUUIDUnavailable) {
		return [][]byte{
			[]byte("00000000-0000-0000-0000-000000000000"),
			[]byte("FFFFFFFF-FFFF-FFFF-FFFF-FFFFFFFFFFFF"),
		}
	}
	if err != nil {
		return nil
	}
	return [][]byte{[]byte(fmt.Sprintf("%X-%X-%X-%X-%X",
		uuid[:4], uuid[4:6], uuid[6:8], uuid[8:10], uuid[10:]))}
}
