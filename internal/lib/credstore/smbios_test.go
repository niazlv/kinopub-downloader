// Copyright (C) 2026 kleevitskiy <kleevitskiy@gmail.com>
// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

package credstore

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"
)

var testSMBIOSUUID = []byte{
	0x33, 0x22, 0x11, 0x00, 0x55, 0x44, 0x77, 0x66,
	0x88, 0x99, 0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff,
}

const testWMICUUID = "00112233-4455-6677-8899-AABBCCDDEEFF"

func rawSMBIOS(major, minor byte, records ...[]byte) []byte {
	raw := []byte{0, major, minor, 0, 0, 0, 0, 0}
	for _, record := range records {
		raw = append(raw, record...)
	}
	binary.LittleEndian.PutUint32(raw[4:8], uint32(len(raw)-8))
	return raw
}

func systemInfo(uuid []byte) []byte {
	record := make([]byte, 27)
	record[0], record[1] = 1, 27
	copy(record[8:24], uuid)
	return append(record, 0, 0)
}

func TestSMBIOSUUIDWindowsOrdering(t *testing.T) {
	// In particular, a pre-2.6 table must match WMI, not dmidecode's
	// network-order interpretation. Formatting is part of the PBKDF2 input.
	for _, version := range [][2]byte{{2, 1}, {2, 3}, {2, 5}, {2, 6}, {2, 8}, {3, 0}, {3, 10}, {4, 0}} {
		t.Run(fmt.Sprintf("%d.%d", version[0], version[1]), func(t *testing.T) {
			raw := rawSMBIOS(version[0], version[1], systemInfo(testSMBIOSUUID))
			before := bytes.Clone(raw)
			got, err := smbiosUUID(raw)
			if err != nil || string(got) != testWMICUUID {
				t.Fatalf("smbiosUUID = %q, %v; want %q", got, err, testWMICUUID)
			}
			if !bytes.Equal(raw, before) {
				t.Fatal("parser modified firmware data")
			}
		})
	}
}

func TestSMBIOSUUIDStructureTraversal(t *testing.T) {
	info := systemInfo(testSMBIOSUUID)
	withStrings := append(bytes.Clone(info[:27]), []byte("manufacturer\x00product\x00\x00")...)
	minimal := append(bytes.Clone(info[:24]), 0, 0)
	minimal[1] = 24
	extended := append(bytes.Clone(info[:27]), make([]byte, 40)...)
	extended[1] = byte(len(extended))
	extended = append(extended, 0, 0)
	tests := []struct {
		name string
		raw  []byte
	}{
		{"no end marker", rawSMBIOS(3, 0, info)},
		{"unrelated records and strings", rawSMBIOS(3, 0,
			[]byte{0, 4, 0, 0, 'a', 0, 1, 24, 'b', 0, 0},
			[]byte{126, 4, 0, 0, 0, 0}, withStrings, []byte{2, 4, 0, 0, 0, 0})},
		{"minimal UUID field", rawSMBIOS(2, 1, minimal)},
		{"extended formatted area", rawSMBIOS(3, 0, extended)},
		{"end marker and padding", rawSMBIOS(3, 0, info, []byte{127, 4, 0, 0, 0, 0, 0xff})},
		{"bytes outside declared length", append(rawSMBIOS(3, 0, info), 0xff)},
		// Defects after the UUID must not cost the user their login.
		{"unterminated system info", rawSMBIOS(3, 0, info[:27])},
		{"malformed end marker", rawSMBIOS(3, 0, info, []byte{127, 4, 0, 0, 0})},
		{"truncated record after UUID", rawSMBIOS(3, 0, info, []byte{0})},
		{"second system info ignored", rawSMBIOS(3, 0, info, systemInfo(bytes.Repeat([]byte{0x42}, 16)))},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := smbiosUUID(tt.raw)
			if err != nil || string(got) != testWMICUUID {
				t.Fatalf("smbiosUUID = %q, %v; want %q", got, err, testWMICUUID)
			}
		})
	}
}

func TestSMBIOSUUIDOpaqueContents(t *testing.T) {
	// Firmware UUIDs need not have an RFC UUID version or variant. Zero
	// bytes inside the UUID must not be confused with a string terminator.
	uuid := make([]byte, 16)
	uuid[0] = 0xab
	got, err := smbiosUUID(rawSMBIOS(3, 0, systemInfo(uuid)))
	if err != nil || string(got) != "000000AB-0000-0000-0000-000000000000" {
		t.Fatalf("smbiosUUID = %q, %v", got, err)
	}
}

func TestSMBIOSUUIDRejectsInvalidTables(t *testing.T) {
	info := systemInfo(testSMBIOSUUID)
	shortUUID := append(bytes.Clone(info[:23]), 0, 0)
	shortUUID[1] = 23
	tooLong := rawSMBIOS(3, 0, info)
	binary.LittleEndian.PutUint32(tooLong[4:8], ^uint32(0))
	tooShort := rawSMBIOS(3, 0, info)
	binary.LittleEndian.PutUint32(tooShort[4:8], 24)
	tests := []struct {
		name string
		raw  []byte
		want string
	}{
		{"nil", nil, "header"},
		{"short raw header", []byte{0, 3, 0, 0, 0, 0, 0}, "header"},
		{"unknown version", rawSMBIOS(0, 0, info), "has no system UUID"},
		{"SMBIOS 1", rawSMBIOS(1, 9, info), "has no system UUID"},
		{"SMBIOS 2.0", rawSMBIOS(2, 0, info), "has no system UUID"},
		{"oversized table length", tooLong, "truncated SMBIOS table"},
		{"short declared length", tooShort, "structure length"},
		{"empty table", rawSMBIOS(3, 0), "not found"},
		{"missing system info", rawSMBIOS(3, 0, []byte{0, 4, 0, 0, 0, 0}), "not found"},
		{"end before system info", rawSMBIOS(3, 0, []byte{127, 4, 0, 0, 0, 0}, info), "not found"},
		{"short record header", rawSMBIOS(3, 0, []byte{1, 27, 0}), "structure header"},
		{"zero record length", rawSMBIOS(3, 0, []byte{0, 0, 0, 0, 0, 0}), "structure length"},
		{"short record length", rawSMBIOS(3, 0, []byte{0, 3, 0, 0, 0, 0}), "structure length"},
		{"oversized record length", rawSMBIOS(3, 0, []byte{0, 255, 0, 0, 0, 0}), "structure length"},
		{"no string terminator", rawSMBIOS(3, 0, []byte{0, 4, 0, 0}), "unterminated"},
		{"single NUL", rawSMBIOS(3, 0, []byte{0, 4, 0, 0, 0}), "unterminated"},
		{"unterminated strings", rawSMBIOS(3, 0, []byte{0, 4, 0, 0, 'a', 0, 'b', 0}), "unterminated"},
		{"UUID absent in old record", rawSMBIOS(2, 1, []byte{1, 8, 0, 0, 0, 0, 0, 0, 0, 0}), "no complete UUID"},
		{"truncated UUID field", rawSMBIOS(3, 0, shortUUID), "no complete UUID"},
		{"all zero", rawSMBIOS(3, 0, systemInfo(make([]byte, 16))), "not present"},
		{"all FF", rawSMBIOS(3, 0, systemInfo(bytes.Repeat([]byte{0xff}, 16))), "not present"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := smbiosUUID(tt.raw)
			if err == nil || !strings.Contains(err.Error(), tt.want) || got != nil {
				t.Fatalf("smbiosUUID = %q, %v; want nil seed and error containing %q", got, err, tt.want)
			}
		})
	}
}

func TestSMBIOSUUIDDecryptsWMICCredentials(t *testing.T) {
	// Fixed legacy credentials.enc: PBKDF2-SHA256 using the literal WMIC
	// seed 00112233-4455-6677-8899-AABBCCDDEEFF, the existing v1 salt,
	// 100,000 iterations, AES-256-GCM, and nonce 000102030405060708090A0B.
	// Keeping ciphertext fixed catches changes to formatting AND key derivation.
	blob, err := hex.DecodeString("000102030405060708090a0b30a856956ee41de1b99ca1cc0e3bbeb42695f294fa145343bdaeb904fe4d00b3e32dd88376171edfb0b7356b1cb680ce877647bf8f432186cc77a712b12899383fd2e2")
	if err != nil {
		t.Fatal(err)
	}
	for _, minor := range []byte{1, 5, 6, 8} {
		t.Run(fmt.Sprintf("2.%d", minor), func(t *testing.T) {
			seed, err := smbiosUUID(rawSMBIOS(2, minor, systemInfo(testSMBIOSUUID)))
			if err != nil {
				t.Fatal(err)
			}
			creds, err := decryptWith(seed, blob)
			if err != nil {
				t.Fatalf("cannot decrypt legacy WMIC credentials: %v", err)
			}
			if creds.Cookie != "legacy-cookie" || creds.UserAgent != "legacy-UA" {
				t.Fatalf("unexpected legacy credentials: %+v", creds)
			}
		})
	}
}

func TestLegacySMBIOSSeedsOpenPlaceholderStores(t *testing.T) {
	// Fixed WMIC-era blobs with the same payload and nonce as the valid-UUID
	// fixture above, keyed on the all-zero and all-FF UUID strings respectively.
	fixtures := []string{
		"000102030405060708090a0b0deaa5918f0feb33d6102a56b0c3a3b6731459ce2b3c44439eb4fabd81e11d6d752a1e6c1b1f3e47b942ac13fb6ff49fa89ed0cab2ec38a456fc47830e6e40c64c8388",
		"000102030405060708090a0b4ce32424cf0d5044dd97cbbe822f865d4491680777b72157aa12975306bf5270617584fe794c5816ad9d5812c8e099b7ea8f36930dc3a7a687c6362e950301b3b0f59b",
	}
	for i, fixture := range fixtures {
		blob, err := hex.DecodeString(fixture)
		if err != nil {
			t.Fatal(err)
		}
		for _, raw := range [][]byte{
			rawSMBIOS(2, 0, []byte{1, 8, 0, 0, 0, 0, 0, 0, 0, 0}),
			rawSMBIOS(3, 0, []byte{127, 4, 0, 0, 0, 0}),
			rawSMBIOS(3, 0, systemInfo(make([]byte, 16))),
			rawSMBIOS(3, 0, systemInfo(bytes.Repeat([]byte{0xff}, 16))),
		} {
			// The shared placeholder may open an old store, never key a new one.
			seed, seedErr := smbiosUUID(raw)
			if seed != nil || !errors.Is(seedErr, errSMBIOSUUIDUnavailable) {
				t.Fatalf("placeholder used as the primary seed: %q, %v", seed, seedErr)
			}
			seeds := legacySMBIOSSeeds(raw)
			if len(seeds) != 2 {
				t.Fatalf("legacy seeds = %q, want both placeholders", seeds)
			}
			creds, err := decryptWith(seeds[i], blob)
			if err != nil || creds.Cookie != "legacy-cookie" || creds.UserAgent != "legacy-UA" {
				t.Fatalf("legacy store = %+v, %v", creds, err)
			}
		}
	}
}

func TestLegacySMBIOSSeedsTableOrder(t *testing.T) {
	got := legacySMBIOSSeeds(rawSMBIOS(3, 0, systemInfo(testSMBIOSUUID)))
	if len(got) != 1 || string(got[0]) != "33221100-5544-7766-8899-AABBCCDDEEFF" {
		t.Fatalf("legacy seeds = %q, want the UUID in table order only", got)
	}
	// A corrupt table must not unlock the placeholders every machine shares.
	if got := legacySMBIOSSeeds(rawSMBIOS(3, 0, []byte{1, 255, 0, 0, 0, 0})); got != nil {
		t.Fatalf("legacy seeds from a corrupt table: %q", got)
	}
}

func FuzzSMBIOSUUID(f *testing.F) {
	raw := rawSMBIOS(3, 0, systemInfo(testSMBIOSUUID), []byte{127, 4, 0, 0, 0, 0})
	for n := 0; n <= len(raw); n++ {
		f.Add(raw[:n])
	}
	format := regexp.MustCompile(`^[0-9A-F]{8}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{4}-[0-9A-F]{12}$`)
	f.Fuzz(func(t *testing.T, raw []byte) {
		before := bytes.Clone(raw)
		seed, err := smbiosUUID(raw)
		if !bytes.Equal(before, raw) {
			t.Fatal("parser modified input")
		}
		if err == nil && !format.Match(seed) {
			t.Fatalf("non-WMIC seed format: %q", seed)
		}
		if err != nil && seed != nil {
			t.Fatalf("seed returned with error: %q, %v", seed, err)
		}
	})
}
