// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// Copyright (C) 2026 kleevitskiy <kleevitskiy@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

package downloader

import (
	"strings"
	"testing"

	"github.com/niazlv/kinopub-downloader/internal/domain"
)

// A stream with the studio muxed in has no audio rendition to name it; the
// source's label goes onto the muxed track instead of an unnamed "eng".
func TestBuildHLSMuxArgs_LabelsMuxedAudioFromSource(t *testing.T) {
	job := subsMuxJob()
	job.Episode.MediaSources = []domain.MediaSource{{Kind: domain.MediaHLS, AudioName: "AniLibria", AudioLanguage: "rus"}}
	hls := hlsWithSubs()
	hls.AudioTracks = nil
	hls.SubtitleTracks = nil

	got := joined(BuildHLSMuxArgs(job, hls, "/out/S01E01.mkv.tmp", nil))
	for _, want := range []string{"-map 0:a?", "-metadata:s:a:0 title=AniLibria", "-metadata:s:a:0 language=rus"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}

	// Unknown language (original audio) — only the name; the segments'
	// own tag is left alone rather than guessed.
	job.Episode.MediaSources[0].AudioLanguage = ""
	got = joined(BuildHLSMuxArgs(job, hls, "/out/S01E01.mkv.tmp", nil))
	if strings.Contains(got, "language=") {
		t.Errorf("language invented:\n%s", got)
	}
}

// Separate renditions are named by the playlist; a source label must not
// overwrite the first of them.
func TestBuildHLSMuxArgs_RenditionsKeepPlaylistNames(t *testing.T) {
	job := subsMuxJob()
	job.Episode.MediaSources = []domain.MediaSource{{Kind: domain.MediaHLS, AudioName: "Чужое", AudioLanguage: "jpn"}}
	hls := hlsWithSubs()
	hls.SubtitleTracks = nil

	got := joined(BuildHLSMuxArgs(job, hls, "/out/S01E01.mkv.tmp", nil))
	if !strings.Contains(got, "title=AniLibria") || strings.Contains(got, "Чужое") || strings.Contains(got, "language=jpn") {
		t.Errorf("rendition label overwritten:\n%s", got)
	}
}

// No label at all — no metadata for a muxed track, as before.
func TestBuildHLSMuxArgs_NoLabelNoMuxedMetadata(t *testing.T) {
	hls := hlsWithSubs()
	hls.AudioTracks = nil
	hls.SubtitleTracks = nil
	if got := joined(BuildHLSMuxArgs(subsMuxJob(), hls, "/out/S01E01.mkv.tmp", nil)); strings.Contains(got, "-metadata:s:a:0") {
		t.Errorf("unexpected audio metadata:\n%s", got)
	}
}
