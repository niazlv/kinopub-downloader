// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

package hlsdownloader

import (
	"github.com/niazlv/kinopub-downloader/internal/domain"
	"strings"
	"testing"
)

// A single-quality source answers the master URL with the media playlist
// itself. Players accept it; the downloader used to fail with "no variants
// found in master playlist" and lose the episode.
func TestParseMasterPlaylist_MediaPlaylistIsOneVariant(t *testing.T) {
	const body = `#EXTM3U
#EXT-X-TARGETDURATION:6
#EXT-X-PLAYLIST-TYPE:VOD
#EXT-X-VERSION:3
#EXT-X-MEDIA-SEQUENCE:1
#EXTINF:6.000,
/stream/tkt_x/r/seg1
#EXTINF:6.000,
/stream/tkt_x/r/seg2
#EXT-X-ENDLIST
`
	const base = "https://kino.example/stream/tkt_x/master.m3u8"
	m, err := parseMasterPlaylist(strings.NewReader(body), base)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(m.Variants) != 1 || m.Variants[0].URL != base {
		t.Fatalf("variants = %+v, want one variant at the playlist URL", m.Variants)
	}
	for _, q := range []string{"", "1080p", "720p", "max"} {
		v, err := SelectVariant(m.Variants, domain.Quality(q))
		if err != nil || v.URL != base {
			t.Fatalf("quality %q: %+v, %v", q, v, err)
		}
	}
}

func TestParseMasterPlaylist_RealMasterUnchanged(t *testing.T) {
	const body = `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=2500000,RESOLUTION=1920x1080
hd/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=900000,RESOLUTION=854x480
sd/index.m3u8
`
	m, err := parseMasterPlaylist(strings.NewReader(body), "https://kino.example/m/master.m3u8")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(m.Variants) != 2 {
		t.Fatalf("variants = %d, want 2", len(m.Variants))
	}
}

func TestParseMasterPlaylist_EmptyStaysEmpty(t *testing.T) {
	m, err := parseMasterPlaylist(strings.NewReader("#EXTM3U\n"), "https://kino.example/m/master.m3u8")
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(m.Variants) != 0 {
		t.Fatalf("variants = %+v, want none", m.Variants)
	}
}
