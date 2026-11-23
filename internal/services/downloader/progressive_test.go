// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

package downloader

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/niazlv/kinopub-downloader/internal/domain"
	"github.com/niazlv/kinopub-downloader/internal/services/progress"
)

// gatewayFile serves content the way the platform's gateway serves a
// progressive file: GET only (HEAD is 405), Range answered with 206 and a
// Content-Range carrying the total. It records the Range of every GET.
type gatewayFile struct {
	content []byte
	mu      sync.Mutex
	ranges  []string
	// cutAt, when > 0, makes the first full-body GET stop after that many
	// bytes, as a dropped connection would.
	cutAt int
	cut   bool
}

func (g *gatewayFile) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", "GET")
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	g.mu.Lock()
	g.ranges = append(g.ranges, r.Header.Get("Range"))
	cut := g.cutAt > 0 && !g.cut && r.Header.Get("Range") == ""
	if cut {
		g.cut = true
	}
	g.mu.Unlock()

	total := len(g.content)
	w.Header().Set("Content-Type", "video/mp4")
	w.Header().Set("Content-Disposition", `attachment; filename="video.mp4"`)
	start, end := 0, total-1
	if rh := r.Header.Get("Range"); rh != "" {
		spec := strings.TrimPrefix(rh, "bytes=")
		from, to, _ := strings.Cut(spec, "-")
		start, _ = strconv.Atoi(from)
		if to != "" {
			end, _ = strconv.Atoi(to)
		}
		if start >= total {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", total))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, end, total))
		w.Header().Set("Content-Length", strconv.Itoa(end-start+1))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(g.content[start : end+1])
		return
	}
	w.Header().Set("Content-Length", strconv.Itoa(total))
	w.WriteHeader(http.StatusOK)
	if cut {
		_, _ = w.Write(g.content[:g.cutAt])
		// Hijack and close: the client sees a body shorter than declared.
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				conn.Close()
			}
		}
		return
	}
	_, _ = w.Write(g.content)
}

func (g *gatewayFile) gets() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]string(nil), g.ranges...)
}

func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i * 7 % 251)
	}
	return b
}

// HEAD refused with 405 must not cost the chunked mode: the size comes from a
// one-byte ranged GET, and the file is downloaded whole.
func TestChunked_HeadRefused_SizeFromRangedGet(t *testing.T) {
	g := &gatewayFile{content: pattern(900 * 1024)}
	srv := httptest.NewServer(g)
	defer srv.Close()

	c := newChunkedForAuth(domain.RequestAuth{})
	size, err := c.probeSize(context.Background(), srv.URL)
	if err != nil {
		t.Fatalf("probeSize: %v", err)
	}
	if size != int64(len(g.content)) {
		t.Fatalf("size = %d, want %d", size, len(g.content))
	}

	out := filepath.Join(t.TempDir(), "ep.mkv.raw")
	sink := &byteSinkRecorder{}
	if err := c.Download(context.Background(), srv.URL, out, domain.EpisodeKey{Season: 1, Episode: 1}, sink); err != nil {
		t.Fatalf("Download: %v", err)
	}
	got, _ := os.ReadFile(out)
	if !bytes.Equal(got, g.content) {
		t.Fatalf("downloaded %d bytes, content differs from the %d served", len(got), len(g.content))
	}
	if n := len(sink.bytesTot); n == 0 || sink.bytesTot[n-1] != int64(len(g.content)) || sink.bytesDone[n-1] != int64(len(g.content)) {
		t.Errorf("byte progress did not reach the total: done=%v total=%v", sink.bytesDone, sink.bytesTot)
	}
	if _, err := os.Stat(out + ".part" + sizeMarkerSuffix); !os.IsNotExist(err) {
		t.Errorf("size marker left behind: %v", err)
	}
}

// A ranged GET answered with the whole body (200) proves nothing about Range
// support; the probe must not take its length, and must not read the body.
func TestChunked_RangeIgnored_NoSize(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Length", "4096")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(make([]byte, 4096))
	}))
	defer srv.Close()

	size, err := newChunkedForAuth(domain.RequestAuth{}).probeSize(context.Background(), srv.URL)
	if err != nil || size != 0 {
		t.Fatalf("probeSize = %d, %v; want 0, nil", size, err)
	}
}

func TestContentRangeTotal(t *testing.T) {
	for h, want := range map[string]int64{
		"bytes 0-0/111489363": 111489363,
		"bytes 0-0/*":         0,
		"":                    0,
		"bytes */42":          42,
	} {
		if got := contentRangeTotal(h); got != want {
			t.Errorf("contentRangeTotal(%q) = %d, want %d", h, got, want)
		}
	}
}

// A dropped connection resumes from the last written byte with a Range
// request, and the result is the file, byte for byte.
func TestChunked_ResumesAfterDroppedConnection(t *testing.T) {
	g := &gatewayFile{content: pattern(800 * 1024), cutAt: 300 * 1024}
	srv := httptest.NewServer(g)
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "ep.mkv.raw")
	c := newChunkedForAuth(domain.RequestAuth{})
	if err := c.Download(context.Background(), srv.URL, out, domain.EpisodeKey{Season: 1, Episode: 1}, nil); err != nil {
		t.Fatalf("Download: %v", err)
	}
	got, _ := os.ReadFile(out)
	if !bytes.Equal(got, g.content) {
		t.Fatalf("resumed file differs: %d bytes, want %d", len(got), len(g.content))
	}
	var resumed bool
	for _, r := range g.gets() {
		if strings.HasPrefix(r, "bytes=") && r != "bytes=0-0" {
			resumed = true
		}
	}
	if !resumed {
		t.Errorf("no resume request among %q", g.gets())
	}
}

// A .part left by a download of another file (the link now resolves to a
// different dub or source) must not be continued: the new file starts over.
func TestChunked_PartOfAnotherFileStartsOver(t *testing.T) {
	g := &gatewayFile{content: pattern(200 * 1024)}
	srv := httptest.NewServer(g)
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "ep.mkv.raw")
	part := out + ".part"
	if err := os.WriteFile(part, bytes.Repeat([]byte{0xAA}, 50*1024), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeSizeMarker(part, 999_999); err != nil {
		t.Fatal(err)
	}

	c := newChunkedForAuth(domain.RequestAuth{})
	if err := c.Download(context.Background(), srv.URL, out, domain.EpisodeKey{Season: 1, Episode: 1}, nil); err != nil {
		t.Fatalf("Download: %v", err)
	}
	got, _ := os.ReadFile(out)
	if !bytes.Equal(got, g.content) {
		t.Fatalf("stale bytes were kept: got %d bytes, content differs", len(got))
	}
}

// The same file — marker agrees — resumes where it stopped.
func TestChunked_PartOfSameFileResumes(t *testing.T) {
	g := &gatewayFile{content: pattern(200 * 1024)}
	srv := httptest.NewServer(g)
	defer srv.Close()

	out := filepath.Join(t.TempDir(), "ep.mkv.raw")
	part := out + ".part"
	half := len(g.content) / 2
	if err := os.WriteFile(part, g.content[:half], 0o644); err != nil {
		t.Fatal(err)
	}
	if err := writeSizeMarker(part, int64(len(g.content))); err != nil {
		t.Fatal(err)
	}

	c := newChunkedForAuth(domain.RequestAuth{})
	if err := c.Download(context.Background(), srv.URL, out, domain.EpisodeKey{Season: 1, Episode: 1}, nil); err != nil {
		t.Fatalf("Download: %v", err)
	}
	got, _ := os.ReadFile(out)
	if !bytes.Equal(got, g.content) {
		t.Fatal("resumed content differs")
	}
	want := fmt.Sprintf("bytes=%d-", half)
	var found bool
	for _, r := range g.gets() {
		found = found || r == want
	}
	if !found {
		t.Errorf("expected a %q request, got %q", want, g.gets())
	}
}

// progressiveJob is a platform episode served as one file: the manifest named
// the studio muxed into it.
func progressiveJob(url, outPath string) domain.Job {
	src := domain.MediaSource{Kind: domain.MediaProgressive, URL: url, Quality: "480p",
		AudioName: "AnimeVost", AudioLanguage: "rus"}
	return domain.Job{
		Episode: domain.Episode{
			Key:          domain.EpisodeKey{Series: "6", Season: 1, Episode: 1},
			Title:        "1 серия",
			MediaSources: []domain.MediaSource{src},
		},
		Media: domain.ResolvedMedia{
			Source: src,
			Audio:  []domain.AudioTrack{{Language: "rus", Studio: "AnimeVost"}},
		},
		OutPath:     outPath,
		SeriesTitle: "Бамбуковый Клинок",
	}
}

// End to end through Downloader.Download: the progressive job is fetched by
// the chunked path from a gateway-like server (no HEAD), then remuxed by
// ffmpeg with -c copy, the muxed audio labelled from the source — and the
// progress reaches a --progress-json reporter as "progress" events with
// bytes, as the Android shell reads them.
func TestDownloader_ProgressiveViaGateway(t *testing.T) {
	g := &gatewayFile{content: pattern(1536 * 1024)}
	srv := httptest.NewServer(g)
	defer srv.Close()

	var ffArgs []string
	var remuxed []byte
	run := func(_ context.Context, name string, args, _ []string, _ io.Writer) error {
		ffArgs = args
		// Act as ffmpeg: read the -i input, write the last arg.
		var in string
		for i := range args {
			if args[i] == "-i" && i+1 < len(args) {
				in = args[i+1]
			}
		}
		b, err := os.ReadFile(in)
		if err != nil {
			return err
		}
		remuxed = b
		return os.WriteFile(args[len(args)-1], b, 0o644)
	}

	var jsonOut bytes.Buffer
	reporter := progress.NewJSON(&jsonOut)

	dir := t.TempDir()
	out := filepath.Join(dir, "S01E01.mkv")
	d := New(run, &testProxy{}, testLogger{}, WithHTTPClient(srv.Client()))
	if err := d.Download(context.Background(), progressiveJob(srv.URL+"/stream/tkt_x/file", out), reporter); err != nil {
		t.Fatalf("Download: %v", err)
	}

	if !bytes.Equal(remuxed, g.content) {
		t.Fatalf("ffmpeg got %d bytes, want the whole %d-byte file", len(remuxed), len(g.content))
	}
	got := joined(ffArgs)
	for _, want := range []string{
		"-i " + out + ".raw", "-map 0", "-c copy",
		"-metadata:s:a:0 title=AnimeVost", "-metadata:s:a:0 language=rus",
		"SHOW=Бамбуковый Клинок", "-f matroska", out + ".tmp",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("remux args miss %q:\n%s", want, got)
		}
	}
	if _, err := os.Stat(out); err != nil {
		t.Errorf("final file: %v", err)
	}
	for _, leftover := range []string{out + ".raw", out + ".raw.part", out + ".raw.part" + sizeMarkerSuffix, out + ".tmp"} {
		if _, err := os.Stat(leftover); !os.IsNotExist(err) {
			t.Errorf("leftover %s: %v", filepath.Base(leftover), err)
		}
	}

	// The JSON lines a host reads: byte progress up to the whole file.
	var last progress.Event
	var events int
	sc := bufio.NewScanner(&jsonOut)
	for sc.Scan() {
		var ev progress.Event
		if err := json.Unmarshal(sc.Bytes(), &ev); err != nil {
			t.Fatalf("not a JSON line: %q", sc.Text())
		}
		if ev.Type == "progress" {
			events++
			last = ev
		}
	}
	if events == 0 {
		t.Fatal("no progress events")
	}
	total := int64(len(g.content))
	if last.Key != "S01E01" || last.Downloaded != total || last.TotalBytes != total || last.Percent != 100 || last.Approx {
		t.Errorf("last progress event = %+v, want S01E01 %d/%d 100%% exact", last, total, total)
	}
}

func TestBuildRemuxArgs_LabelsMuxedAudioOnlyFromSource(t *testing.T) {
	job := progressiveJob("https://gw.example/stream/t/file", "/out/S01E01.mkv")
	got := joined(BuildRemuxArgs(job, "/out/S01E01.mkv.raw", "/out/S01E01.mkv.tmp"))
	for _, want := range []string{"-metadata:s:a:0 title=AnimeVost", "-metadata:s:a:0 language=rus"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q:\n%s", want, got)
		}
	}

	// A feed file has no source label: its own track metadata stays.
	job.Episode.MediaSources = []domain.MediaSource{{Kind: domain.MediaProgressive, URL: "https://cdn.example/a.mp4"}}
	if got := joined(BuildRemuxArgs(job, "/out/a.raw", "/out/a.mkv.tmp")); strings.Contains(got, "-metadata:s:a:") {
		t.Errorf("feed file got an audio label:\n%s", got)
	}
}
