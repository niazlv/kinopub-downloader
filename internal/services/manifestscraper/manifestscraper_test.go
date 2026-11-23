// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

package manifestscraper

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/niazlv/kinopub-downloader/internal/domain"
)

func manifestJSON(protocol, url string, audios string) []byte {
	exp := time.Now().Add(time.Hour).UTC().Format(time.RFC3339)
	return []byte(`{"v":1,"title":"Бамбуковый Клинок","season":1,"episode":1,` +
		`"filename":"Бамбуковый.Клинок.S01E01","protocol":"` + protocol + `","url":"` + url + `",` +
		`"expiresAt":"` + exp + `","audios":` + audios + `,"subtitles":[],` +
		`"renditions":[{"height":480,"codec":""}],"select":{"audios":[],"subtitles":[]},` +
		`"source":{"id":"animevost","name":"AnimeVost"}}`)
}

// A progressive manifest (an MP4 behind the gateway) is accepted, in any
// case, and turns into an episode the pipeline downloads as one file.
func TestParse_AcceptsProgressive(t *testing.T) {
	for _, proto := range []string{"PROGRESSIVE", "progressive"} {
		m, err := Parse(manifestJSON(proto, "http://gw.example/stream/tkt_1/file",
			`[{"id":"0","language":"rus","title":"AnimeVost"}]`))
		if err != nil {
			t.Fatalf("%s: Parse: %v", proto, err)
		}
		if !m.Progressive() {
			t.Errorf("%s: Progressive() = false", proto)
		}
		pe := m.PageEpisode()
		want := domain.PageEpisode{
			ManifestURL: "http://gw.example/stream/tkt_1/file",
			Season:      1, Episode: 1,
			AudioName: "AnimeVost", AudioLanguage: "rus",
			Kind: domain.MediaProgressive, Quality: "480p",
		}
		if pe != want {
			t.Errorf("%s: PageEpisode = %+v, want %+v", proto, pe, want)
		}
	}
}

// HLS — and the protocol-less manifests that predate PROGRESSIVE — stay
// playlists: the zero Kind, no declared file quality.
func TestParse_HLSStaysAPlaylist(t *testing.T) {
	for _, proto := range []string{"HLS", "hls", ""} {
		m, err := Parse(manifestJSON(proto, "http://gw.example/stream/tkt_1/master.m3u8", `[]`))
		if err != nil {
			t.Fatalf("%q: Parse: %v", proto, err)
		}
		pe := m.PageEpisode()
		if m.Progressive() || pe.Kind != domain.MediaHLS || pe.Quality != "" {
			t.Errorf("%q: progressive=%v kind=%v quality=%q, want a playlist", proto, m.Progressive(), pe.Kind, pe.Quality)
		}
	}
}

// Several audio tracks are renditions of the playlist: no single label.
func TestPageEpisode_SeveralAudiosNameNone(t *testing.T) {
	m, err := Parse(manifestJSON("HLS", "http://gw.example/m.m3u8",
		`[{"id":"1","language":"rus","title":"A"},{"id":"2","language":"jpn","title":"B"}]`))
	if err != nil {
		t.Fatal(err)
	}
	if pe := m.PageEpisode(); pe.AudioName != "" || pe.AudioLanguage != "" {
		t.Errorf("label = %q/%q, want none", pe.AudioName, pe.AudioLanguage)
	}
}

func TestParse_RejectsUnknownProtocol(t *testing.T) {
	_, err := Parse(manifestJSON("DASH", "http://gw.example/m.mpd", `[]`))
	if err == nil || !strings.Contains(err.Error(), "DASH") {
		t.Fatalf("want an error naming DASH, got %v", err)
	}
}

// --from hands the pipeline the progressive episode as is.
func TestScraper_ProgressiveEpisode(t *testing.T) {
	m, err := Parse(manifestJSON("PROGRESSIVE", "http://gw.example/stream/tkt_1/file",
		`[{"id":"0","language":"rus","title":"AnimeVost"}]`))
	if err != nil {
		t.Fatal(err)
	}
	pl, err := New(m, nil).ExtractAllSeasons(context.Background(), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(pl.Episodes) != 1 || pl.Episodes[0].Kind != domain.MediaProgressive || pl.Episodes[0].AudioName != "AnimeVost" {
		t.Fatalf("episodes = %+v", pl.Episodes)
	}
}
