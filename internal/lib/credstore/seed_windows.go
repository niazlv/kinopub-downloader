// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// Copyright (C) 2026 kleevitskiy <kleevitskiy@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

//go:build windows

package credstore

import (
	"fmt"
	"strings"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

var getSystemFirmwareTable = windows.NewLazySystemDLL("kernel32.dll").NewProc("GetSystemFirmwareTable")

// machineSeed keeps the UUID text used by WMIC so existing stores keep their key.
//
// Some boards and virtual machines ship no UUID, or a table too broken to read
// one from. WMIC reported a placeholder shared by every such machine; refusing
// to save there would make `login` impossible, so MachineGuid stands in.
func machineSeed() ([]byte, error) {
	seed, err := firmwareSeed()
	if err == nil {
		return seed, nil
	}
	guid, guidErr := machineGUID()
	if guidErr != nil {
		return nil, fmt.Errorf("%w; %w", err, guidErr)
	}
	return guid, nil
}

func firmwareSeed() ([]byte, error) {
	raw, err := readSMBIOS()
	if err != nil {
		return nil, err
	}
	return smbiosUUID(raw)
}

// machineGUID reads the identifier Windows generates at install time. It is
// readable without administrator rights and, like /etc/machine-id on Linux,
// survives everything short of a reinstall.
func machineGUID() ([]byte, error) {
	// WOW64_64KEY: a 32-bit build would otherwise look in the redirected view,
	// where the value does not exist.
	key, err := registry.OpenKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Cryptography`,
		registry.QUERY_VALUE|registry.WOW64_64KEY)
	if err != nil {
		return nil, fmt.Errorf("open MachineGuid key: %w", err)
	}
	defer key.Close()
	guid, _, err := key.GetStringValue("MachineGuid")
	if err != nil {
		return nil, fmt.Errorf("read MachineGuid: %w", err)
	}
	if guid = strings.TrimSpace(guid); guid == "" {
		return nil, fmt.Errorf("MachineGuid is empty")
	}
	return []byte(guid), nil
}

// legacySeeds returns the other texts WMIC may have produced on this machine,
// and MachineGuid for a store written while the firmware gave no UUID (a BIOS
// update can add one). Load tries them only when the primary seed fails, then
// re-encrypts the store.
func legacySeeds() [][]byte {
	var seeds [][]byte
	if raw, err := readSMBIOS(); err == nil {
		seeds = legacySMBIOSSeeds(raw)
	}
	if guid, err := machineGUID(); err == nil {
		seeds = append(seeds, guid)
	}
	return seeds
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
