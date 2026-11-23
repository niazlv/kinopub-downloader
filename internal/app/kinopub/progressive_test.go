// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

package kinopub

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/niazlv/kinopub-downloader/internal/domain"
)

// probeCountingHLS is an HLS downloader that records what it was asked: which
// URLs were probed or downloaded as playlists. A progressive file must reach
// none of it — its URL is not a playlist.
type probeCountingHLS struct {
	*fakeHLSDownloader
	mu     sync.Mutex
	probed []string
	pulled []string
}

func newProbeCountingHLS() *probeCountingHLS {
	return &probeCountingHLS{fakeHLSDownloader: newFakeHLS(nil)}
}

func (h *probeCountingHLS) note(list *[]string, url string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	*list = append(*list, url)
}

func (h *probeCountingHLS) DownloadEpisode(ctx context.Context, url string, q domain.Quality, out string, key domain.EpisodeKey, sink domain.ProgressSink) (*domain.HLSDownloadResult, error) {
	h.note(&h.pulled, url)
	return h.fakeHLSDownloader.DownloadEpisode(ctx, url, q, out, key, sink)
}

func (h *probeCountingHLS) ListAudioTracks(_ context.Context, url string, _ domain.Quality) ([]domain.AudioTrackInfo, error) {
	h.note(&h.probed, url)
	return []domain.AudioTrackInfo{{Name: "AniLibria", Language: "rus"}}, nil
}

func (h *probeCountingHLS) ListSubtitleTracks(_ context.Context, url string, _ domain.Quality) ([]domain.SubtitleTrackInfo, error) {
	h.note(&h.probed, url)
	return nil, nil
}

func (h *probeCountingHLS) ListVideoQualities(_ context.Context, url string) ([]domain.VideoQualityInfo, error) {
	h.note(&h.probed, url)
	return []domain.VideoQualityInfo{{Height: 1080, Quality: "1080p"}}, nil
}

// fileDownloader records the progressive jobs handed to Downloader.Download
// and fails the first ones with the queued errors.
type fileDownloader struct {
	muxingDownloader
	mu   sync.Mutex
	jobs []domain.Job
	errs []error
}

func (d *fileDownloader) Download(_ context.Context, job domain.Job, _ domain.ProgressSink) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.jobs = append(d.jobs, job)
	if len(d.errs) > 0 {
		err := d.errs[0]
		d.errs = d.errs[1:]
		return err
	}
	return nil
}

// fileEpisode is a platform episode served as one MP4 behind the gateway.
func fileEpisode(n int) domain.PageEpisode {
	return domain.PageEpisode{
		ManifestURL: "http://gw.example/stream/tkt_" + string(rune('0'+n)) + "/file",
		MediaID:     n, EpisodeTitle: "Серия", Season: 1, Episode: n,
		AudioName: "AnimeVost", AudioLanguage: "rus",
		Kind: domain.MediaProgressive, Quality: "480p",
	}
}

func fileTestEngine(pl *domain.PagePlaylist) (*engine, *probeCountingHLS, *fileDownloader, *recordingReporter, *mockStateStore) {
	hls := newProbeCountingHLS()
	e, rec, ss := newRetryTestEngine(hls, &fakePageScraper{playlist: pl})
	dl := &fileDownloader{}
	e.deps.Downloader = dl
	return e, hls, dl, rec, ss
}

// A PROGRESSIVE episode is downloaded as a file by the downloader's
// progressive path — not as a playlist — and quality and track flags, which
// have nothing to choose from there, neither probe its URL nor fail the run.
func TestRunHLS_ProgressiveEpisodeIsDownloadedAsAFile(t *testing.T) {
	pl := &domain.PagePlaylist{ItemID: 6, Title: "Бамбуковый Клинок",
		Episodes: []domain.PageEpisode{fileEpisode(1)}, Seasons: []domain.PageSeason{{Season: 1, Count: 1}}}
	e, hls, dl, rec, ss := fileTestEngine(pl)

	cfg := retryTestConfig()
	cfg.Quality = "1080p"
	cfg.AudioPref = domain.AudioPreference{Include: []string{"eng"}}
	cfg.SubsPref = domain.SubtitlePreference{Include: []string{"rus"}}

	res, err := e.runHLS(context.Background(), cfg)
	if err != nil {
		t.Fatalf("runHLS: %v", err)
	}
	if res.Succeeded != 1 || res.Failed != 0 {
		t.Fatalf("result = %+v, want 1 succeeded", res)
	}
	if len(hls.probed)+len(hls.pulled) != 0 {
		t.Errorf("the file URL went to the HLS downloader: probed %v, pulled %v", hls.probed, hls.pulled)
	}
	if len(dl.jobs) != 1 {
		t.Fatalf("Download called %d times, want 1", len(dl.jobs))
	}
	job := dl.jobs[0]
	if job.Media.Source.Kind != domain.MediaProgressive || job.Media.Source.URL != "http://gw.example/stream/tkt_1/file" {
		t.Errorf("source = %+v, want the progressive gateway file", job.Media.Source)
	}
	if len(job.Media.Audio) != 1 || job.Media.Audio[0].Studio != "AnimeVost" || job.Media.Audio[0].Language != "rus" {
		t.Errorf("audio = %+v, want the one AnimeVost track", job.Media.Audio)
	}
	if job.OutPath != "/tmp/out/ep.mkv" || job.SeriesTitle != "Бамбуковый Клинок" {
		t.Errorf("job out=%q series=%q", job.OutPath, job.SeriesTitle)
	}
	if len(rec.started) != 1 || len(rec.completed) != 1 {
		t.Errorf("reporter: started %v, completed %v", rec.started, rec.completed)
	}
	if !ss.completed[domain.EpisodeKey{Series: "6", Season: 1, Episode: 1}] {
		t.Error("episode not marked completed")
	}
}

// A season can mix both kinds (the platform switches sources per episode):
// each episode goes its own way, and the probes read the playlist, never the
// file.
func TestRunHLS_PlaylistAndFileInOneRun(t *testing.T) {
	hlsEp := domain.PageEpisode{ManifestURL: "http://gw.example/stream/tkt_2/master.m3u8",
		MediaID: 2, Season: 1, Episode: 2}
	pl := &domain.PagePlaylist{ItemID: 6, Title: "T",
		Episodes: []domain.PageEpisode{fileEpisode(1), hlsEp}, Seasons: []domain.PageSeason{{Season: 1, Count: 2}}}
	e, hls, dl, _, _ := fileTestEngine(pl)

	cfg := retryTestConfig()
	cfg.AudioPref = domain.AudioPreference{Include: []string{"rus"}}

	res, err := e.runHLS(context.Background(), cfg)
	if err != nil {
		t.Fatalf("runHLS: %v", err)
	}
	if res.Succeeded != 2 {
		t.Fatalf("result = %+v, want 2 succeeded", res)
	}
	for _, u := range hls.probed {
		if u != hlsEp.ManifestURL {
			t.Errorf("probed %q, want only the playlist", u)
		}
	}
	if len(hls.pulled) != 1 || hls.pulled[0] != hlsEp.ManifestURL {
		t.Errorf("HLS downloads = %v, want only E02's playlist", hls.pulled)
	}
	if len(dl.jobs) != 1 || dl.jobs[0].Episode.Key.Episode != 1 {
		t.Errorf("file downloads = %+v, want only E01", dl.jobs)
	}
}

// A dropped connection is retried later like an HLS episode (the .part
// survives the attempt, so the retry resumes); a permanent error is not.
func TestRunHLS_ProgressiveRetryClassification(t *testing.T) {
	pl := &domain.PagePlaylist{ItemID: 6, Title: "T",
		Episodes: []domain.PageEpisode{fileEpisode(1)}, Seasons: []domain.PageSeason{{Season: 1, Count: 1}}}

	e, _, dl, rec, _ := fileTestEngine(pl)
	dl.errs = []error{errors.New("chunked download: download failed after 10 retries at 50.0 MB: unexpected EOF")}
	res, err := e.runHLS(context.Background(), retryTestConfig())
	if err != nil {
		t.Fatalf("runHLS: %v", err)
	}
	if res.Succeeded != 1 || len(dl.jobs) != 2 || len(rec.deferred) != 1 {
		t.Errorf("transient: result %+v, attempts %d, deferred %v", res, len(dl.jobs), rec.deferred)
	}

	e, _, dl, rec, _ = fileTestEngine(pl)
	dl.errs = []error{domain.ErrEmptyOutput}
	res, err = e.runHLS(context.Background(), retryTestConfig())
	if err != nil {
		t.Fatalf("runHLS: %v", err)
	}
	if res.Failed != 1 || len(dl.jobs) != 1 || len(rec.failed) != 1 {
		t.Errorf("fatal: result %+v, attempts %d, failed %v", res, len(dl.jobs), rec.failed)
	}
}

// --subs-only has nothing to take from a single file, and must not download
// the video to find that out.
func TestRunHLS_ProgressiveSubsOnlyFailsWithoutDownloading(t *testing.T) {
	pl := &domain.PagePlaylist{ItemID: 6, Title: "T",
		Episodes: []domain.PageEpisode{fileEpisode(1)}, Seasons: []domain.PageSeason{{Season: 1, Count: 1}}}
	e, _, dl, _, _ := fileTestEngine(pl)
	cfg := retryTestConfig()
	cfg.SubtitlesOnly = true

	res, err := e.runHLS(context.Background(), cfg)
	if err != nil {
		t.Fatalf("runHLS: %v", err)
	}
	if res.Failed != 1 || len(dl.jobs) != 0 {
		t.Fatalf("result %+v, downloads %d; want a failed episode and no download", res, len(dl.jobs))
	}
	if !errors.Is(res.Outcomes[0].Err, domain.ErrNoSubtitlesMatched) {
		t.Errorf("err = %v, want ErrNoSubtitlesMatched", res.Outcomes[0].Err)
	}
}

// -F on a title served as files lists the file — its quality and studio — as
// a finished file, instead of failing for want of a playlist.
func TestRunHLS_ListFormatsOfAFile(t *testing.T) {
	pl := &domain.PagePlaylist{ItemID: 6, Title: "T",
		Episodes: []domain.PageEpisode{fileEpisode(1), fileEpisode(2)}, Seasons: []domain.PageSeason{{Season: 1, Count: 2}}}
	e, hls, dl, _, _ := fileTestEngine(pl)
	cfg := retryTestConfig()
	cfg.ListFormats = true

	res, err := e.runHLS(context.Background(), cfg)
	if err != nil {
		t.Fatalf("runHLS: %v", err)
	}
	l := res.Formats
	if l == nil || !l.Feed || l.Matching != 2 {
		t.Fatalf("listing = %+v, want a finished-file listing for 2 episodes", l)
	}
	if len(l.Video) != 1 || l.Video[0].Height != 480 || l.Video[0].Quality != "" {
		t.Errorf("video = %+v, want one 480p file without a selector", l.Video)
	}
	if len(l.Audio) != 1 || l.Audio[0].Name != "AnimeVost" || l.Audio[0].Language != "rus" {
		t.Errorf("audio = %+v", l.Audio)
	}
	if len(hls.probed)+len(dl.jobs) != 0 {
		t.Errorf("a listing touched the network: probed %v, downloads %d", hls.probed, len(dl.jobs))
	}
}
