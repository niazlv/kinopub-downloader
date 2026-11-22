// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

package platformscraper

import (
	"context"
	"testing"
)

// The studio and the source go to the platform with every manifest request:
// on most platform sources a studio is a separate stream, chosen where the
// stream is resolved.
func TestExtractAllSeasons_ChoiceGoesWithEveryManifest(t *testing.T) {
	log := &queryLog{}
	srv := fakePlatform{queries: log}.serve(t)
	_, err := New(srv.Client(), nil, WithChoice("anilibria", "animego_me")).
		ExtractAllSeasons(context.Background(), srv.URL+"/#/title/201")
	if err != nil {
		t.Fatalf("ExtractAllSeasons: %v", err)
	}
	if len(log.got) != 3 {
		t.Fatalf("manifest requests = %q, want 3", log.got)
	}
	for _, q := range log.got {
		if q != "source=animego_me&voice=anilibria" {
			t.Errorf("manifest query = %q", q)
		}
	}
}

// Without a choice the request is the plain one older platforms know.
func TestExtractAllSeasons_NoChoiceNoQuery(t *testing.T) {
	log := &queryLog{}
	srv := fakePlatform{queries: log}.serve(t)
	if _, err := New(srv.Client(), nil).ExtractAllSeasons(context.Background(), srv.URL+"/#/title/301"); err != nil {
		t.Fatalf("ExtractAllSeasons: %v", err)
	}
	if len(log.got) != 1 || log.got[0] != "" {
		t.Errorf("manifest queries = %q, want one empty", log.got)
	}
}

// One track in the manifest is the studio muxed into the stream: the
// playlist cannot name it, so the episode carries the manifest's name.
func TestExtractAllSeasons_SingleAudioNamesMuxedTrack(t *testing.T) {
	srv := fakePlatform{audios: []any{map[string]any{"id": "t215", "language": "rus", "title": "Дубляж"}}}.serve(t)
	pl, err := New(srv.Client(), nil).ExtractAllSeasons(context.Background(), srv.URL+"/#/title/301")
	if err != nil {
		t.Fatalf("ExtractAllSeasons: %v", err)
	}
	if e := pl.Episodes[0]; e.AudioName != "Дубляж" || e.AudioLanguage != "rus" {
		t.Errorf("muxed audio = %q/%q", e.AudioName, e.AudioLanguage)
	}

	// Several tracks are playlist renditions, named by the playlist itself.
	srv = fakePlatform{audios: []any{
		map[string]any{"id": "1", "language": "rus", "title": "DUB"},
		map[string]any{"id": "2", "language": "eng", "title": "Original"},
	}}.serve(t)
	pl, err = New(srv.Client(), nil).ExtractAllSeasons(context.Background(), srv.URL+"/#/title/301")
	if err != nil {
		t.Fatalf("ExtractAllSeasons: %v", err)
	}
	if e := pl.Episodes[0]; e.AudioName != "" || e.AudioLanguage != "" {
		t.Errorf("renditions leaked into the muxed label: %q/%q", e.AudioName, e.AudioLanguage)
	}
}
