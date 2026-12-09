// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// Copyright (C) 2026 kleevitskiy <kleevitskiy@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

//go:build windows

package credstore

import (
	"fmt"
	"unsafe"

	"golang.org/x/sys/windows"
)

var getSystemFirmwareTable = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemFirmwareTable")

// machineSeed keeps the UUID text used by WMIC so existing stores keep their key.
func machineSeed() ([]byte, error) {
	raw, err := readSMBIOS()
	if err != nil {
		return nil, err
	}
	return smbiosUUID(raw)
}

func readSMBIOS() ([]byte, error) {
	if err := getSystemFirmwareTable.Find(); err != nil {
		return nil, fmt.Errorf("find GetSystemFirmwareTable: %w", err)
	}
	// The provider signature is the DWORD value of the C literal 'RSMB',
	// not the little-endian encoding of the string. Table ID is always zero.
	const providerRSMB = 0x52534D42
	size, _, callErr := getSystemFirmwareTable.Call(providerRSMB, 0, 0, 0)
	if size == 0 {
		return nil, fmt.Errorf("GetSystemFirmwareTable size: %w", callErr)
	}
	// Firmware is normally small. Bound allocation and retries in case the
	// provider returns a corrupt size or the table changes between calls.
	const maxSize = 16 * 1024 * 1024
	for range 3 {
		if size < 8 || size > maxSize {
			return nil, fmt.Errorf("invalid SMBIOS buffer size: %d", size)
		}
		buf := make([]byte, int(size))
		n, _, callErr := getSystemFirmwareTable.Call(providerRSMB, 0,
			uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
		if n == 0 {
			return nil, fmt.Errorf("GetSystemFirmwareTable read: %w", callErr)
		}
		if n <= uintptr(len(buf)) {
			// LastError is meaningful only on a zero return, not on success
			// or when the API reports that a larger buffer is needed.
			return buf[:n], nil
		}
		size = n
	}
	return nil, fmt.Errorf("SMBIOS buffer size kept changing")
}
