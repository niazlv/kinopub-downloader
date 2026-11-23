// Copyright (C) 2026 niazlv <niazlv03@gmail.com>
// SPDX-License-Identifier: GPL-3.0-or-later

// Package downloader — chunked.go implements resumable HTTP streaming download
// for progressive MP4 sources. It downloads the raw video file in a single
// streaming GET request (with Range header for resume), writing directly to a
// .part file. On network failure, it retries from the last written byte.
// This approach matches yt-dlp behavior: one long-lived connection, no
// per-chunk overhead, instant resume on interruption.
package downloader

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/niazlv/kinopub-downloader/internal/domain"
	"github.com/niazlv/kinopub-downloader/internal/lib/fsutil"
)

const (
	// maxResumeAttempts is the maximum number of retry attempts before giving up.
	maxResumeAttempts = 10

	// retryBaseDelay is the initial delay between retries (doubles each attempt).
	retryBaseDelay = 3 * time.Second

	// progressReportInterval controls how often we report progress (by bytes).
	// Report every 512KB downloaded.
	progressReportInterval = 512 * 1024
)

// ChunkedDownloader downloads files using HTTP streaming with resume capability.
// It opens a single GET connection and streams the body to disk. On failure,
// it resumes from the last written byte using Range headers.
type ChunkedDownloader struct {
	client *http.Client
	auth   domain.RequestAuth
	logger domain.Logger
}

// NewChunked creates a ChunkedDownloader with the given HTTP client and auth.
// The client's Timeout is cleared because streaming downloads are long-lived
// and should not have a global deadline.
func NewChunked(client *http.Client, auth domain.RequestAuth, logger domain.Logger) *ChunkedDownloader {
	// Create a copy of the client without the global Timeout.
	noTimeoutClient := *client
	noTimeoutClient.Timeout = 0

	return &ChunkedDownloader{
		client: &noTimeoutClient,
		auth:   auth,
		logger: logger.Component("chunked"),
	}
}

// CanHandle reports whether this source can be downloaded via streaming HTTP.
// Only progressive (direct MP4/MKV) sources with a known URL are supported.
func (c *ChunkedDownloader) CanHandle(media domain.ResolvedMedia) bool {
	return media.Source.Kind == domain.MediaProgressive && media.Source.URL != ""
}

// Download fetches the raw media file using HTTP streaming with resume.
// It writes to outPath+".part" during download and renames to outPath on
// completion. The sink receives progress updates based on bytes downloaded.
//
// On failure, the .part file is preserved for resume on the next attempt.
func (c *ChunkedDownloader) Download(ctx context.Context, url string, outPath string, key domain.EpisodeKey, sink domain.ProgressSink) error {
	partPath := outPath + ".part"

	// 1. Determine total file size via HEAD request. Without a size we cannot
	// tell a finished download from a truncated one, and every completeness
	// check below (resume offset, the streaming loop bound, the final size
	// verification) degenerates: the caller must fall back to ffmpeg, which
	// streams to EOF without needing a declared length.
	totalSize, err := c.probeSize(ctx, url)
	if err != nil {
		return fmt.Errorf("probe: %w", err)
	}
	if totalSize <= 0 {
		return fmt.Errorf("server did not report a content length; cannot verify completeness")
	}

	c.logger.Info("streaming download starting",
		domain.F("episode", key.Label()),
		domain.F("total_size", formatBytes(totalSize)),
	)

	track := domain.TrackRef{Kind: domain.TrackVideo, Index: 0}

	// 2. Check existing partial file, and record which file it is a part of
	// before writing to it, so the next attempt can tell.
	offset := c.getPartialOffset(partPath, totalSize)
	if err := writeSizeMarker(partPath, totalSize); err != nil {
		return fmt.Errorf("record download size: %w", err)
	}

	// Already complete?
	if offset >= totalSize && totalSize > 0 {
		c.logger.Info("file already complete, renaming",
			domain.F("episode", key.Label()),
		)
		if sink != nil {
			sink.TrackProgress(key, track, 100)
			if byteSink, ok := sink.(domain.ByteProgressSink); ok {
				byteSink.ByteProgress(key, totalSize, totalSize)
			}
		}
		if err := os.Rename(partPath, outPath); err != nil {
			return err
		}
		removeSizeMarker(partPath)
		return nil
	}

	// Report initial progress if resuming.
	if offset > 0 && sink != nil && totalSize > 0 {
		c.logger.Info("resuming download",
			domain.F("episode", key.Label()),
			domain.F("offset", formatBytes(offset)),
			domain.F("remaining", formatBytes(totalSize-offset)),
		)
		pct := int(offset * 100 / totalSize)
		sink.TrackProgress(key, track, pct)
		if byteSink, ok := sink.(domain.ByteProgressSink); ok {
			byteSink.ByteProgress(key, offset, totalSize)
		}
	}

	// 3. Stream with retry loop.
	consecutiveFailures := 0

	for offset < totalSize {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Open streaming connection from current offset. streamFrom returns the
		// absolute end position it wrote up to, which is not necessarily
		// offset+written: a server that ignores our Range header restarts the
		// body at byte 0, and treating those bytes as a continuation would leave
		// an unwritten hole in the middle of the file.
		newOffset, err := c.streamFrom(ctx, url, partPath, offset, totalSize, key, track, sink)
		progressed := newOffset > offset
		offset = newOffset

		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}

			// If we haven't downloaded anything at all, fail fast (URL expired).
			if offset == 0 {
				return fmt.Errorf("download failed immediately (URL may be expired): %w", err)
			}

			consecutiveFailures++
			if consecutiveFailures >= maxResumeAttempts {
				return fmt.Errorf("download failed after %d retries at %s: %w",
					maxResumeAttempts, formatBytes(offset), err)
			}

			c.logger.Warn("connection lost, resuming",
				domain.F("episode", key.Label()),
				domain.F("downloaded", formatBytes(offset)),
				domain.F("attempt", consecutiveFailures),
				domain.F("error", err.Error()),
			)

			// Exponential backoff: 3s, 6s, 12s, ... capped at 30s.
			delay := retryBaseDelay * time.Duration(1<<(consecutiveFailures-1))
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			continue
		}

		// A "successful" response that advanced nothing (an empty body, or a 416
		// telling us the range is already past the end) would spin this loop at
		// full speed against the CDN. Treat it as a failed attempt so it goes
		// through the same bounded backoff as a dropped connection.
		if !progressed {
			consecutiveFailures++
			if consecutiveFailures >= maxResumeAttempts {
				return fmt.Errorf("download stalled at %s after %d attempts: server returned no data "+
					"for bytes %d-%d", formatBytes(offset), maxResumeAttempts, offset, totalSize)
			}
			c.logger.Warn("server returned no data, retrying",
				domain.F("episode", key.Label()),
				domain.F("downloaded", formatBytes(offset)),
				domain.F("attempt", consecutiveFailures),
			)
			delay := retryBaseDelay * time.Duration(1<<(consecutiveFailures-1))
			if delay > 30*time.Second {
				delay = 30 * time.Second
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
			continue
		}

		// Stream completed successfully.
		consecutiveFailures = 0
	}

	// 4. Verify and rename.
	info, err := os.Stat(partPath)
	if err != nil {
		return fmt.Errorf("stat part file: %w", err)
	}
	if totalSize > 0 && info.Size() != totalSize {
		return fmt.Errorf("size mismatch: got %d, expected %d", info.Size(), totalSize)
	}

	if err := os.Rename(partPath, outPath); err != nil {
		return fmt.Errorf("rename part to final: %w", err)
	}
	removeSizeMarker(partPath)

	c.logger.Info("download complete",
		domain.F("episode", key.Label()),
		domain.F("size", formatBytes(totalSize)),
	)

	return nil
}

// streamFrom opens a single GET connection starting at offset and streams the
// body to the .part file. It returns the absolute position the file is now
// contiguously written up to, and any error (nil means the stream completed to
// EOF). Returning an absolute position rather than a byte count is what keeps
// the caller honest when the server ignores our Range header and restarts the
// body from zero: the file then holds fewer valid bytes than before, and the
// next Range request must be computed from the real end of the data.
func (c *ChunkedDownloader) streamFrom(
	ctx context.Context,
	url, partPath string,
	offset, totalSize int64,
	key domain.EpisodeKey,
	track domain.TrackRef,
	sink domain.ProgressSink,
) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return offset, err
	}
	c.applyAuth(req)

	// Request from offset to end.
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}

	resp, err := c.client.Do(req)
	if err != nil {
		return offset, err
	}
	defer resp.Body.Close()

	// base is where this response's first byte lands in the file. It equals the
	// requested offset for a 206, and 0 for a 200 (the server sent the whole
	// file regardless of what we asked for).
	base := offset

	// Validate response.
	switch resp.StatusCode {
	case http.StatusOK:
		// Full file from start — only valid if offset is 0.
		if offset > 0 {
			// Server ignored Range — can't resume, so this body overwrites the
			// partial file from the beginning and everything past what it writes
			// is stale.
			base = 0
		}
	case http.StatusPartialContent:
		// Expected for Range requests.
	case http.StatusRequestedRangeNotSatisfiable:
		// Already past the end.
		return offset, nil
	default:
		return offset, fmt.Errorf("HTTP %d", resp.StatusCode)
	}

	// Open file for writing at base.
	f, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return offset, fmt.Errorf("open part file: %w", err)
	}
	defer f.Close()

	if _, err := f.Seek(base, io.SeekStart); err != nil {
		return offset, fmt.Errorf("seek: %w", err)
	}

	// Stream body to file with progress reporting.
	buf := make([]byte, 64*1024) // 64KB read buffer
	var written int64
	var lastReport int64

	// A CDN that accepts the connection and then stops sending would otherwise
	// hold the read open forever: the request context has no deadline (streaming
	// downloads are long-lived by design) and the client's Timeout was cleared in
	// NewChunked. Bound each individual read instead, so a stalled connection
	// surfaces as an error and the caller's retry loop resumes from the last
	// written byte.
	stall := newStallGuard(ctx, resp.Body, stallTimeout)
	defer stall.stop()

	report := func(currentTotal int64) {
		if sink == nil || totalSize <= 0 {
			return
		}
		pct := int(currentTotal * 100 / totalSize)
		if pct > 100 {
			pct = 100
		}
		sink.TrackProgress(key, track, pct)
		if byteSink, ok := sink.(domain.ByteProgressSink); ok {
			byteSink.ByteProgress(key, currentTotal, totalSize)
		}
	}

	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			stall.alive()
			nw, writeErr := f.Write(buf[:n])
			written += int64(nw)
			if writeErr != nil {
				return base + written, writeErr
			}

			// Report progress periodically.
			if (written - lastReport) >= progressReportInterval {
				lastReport = written
				report(base + written)
			}
		}
		if readErr != nil {
			if readErr == io.EOF {
				report(base + written)
				return base + written, nil
			}
			if stalled := stall.err(); stalled != nil {
				return base + written, stalled
			}
			return base + written, readErr
		}
	}
}

// stallTimeout bounds how long a streaming download may go without receiving
// any data before the connection is considered dead.
const stallTimeout = 90 * time.Second

// stallGuard closes a response body when no data has arrived for the given
// timeout, turning a silently stalled connection into a read error the retry
// loop can act on. Read progress is reported via alive().
type stallGuard struct {
	mu       sync.Mutex
	last     time.Time
	tripped  bool
	done     chan struct{}
	stopOnce sync.Once
}

// newStallGuard starts watching body and returns the guard. Call stop() when
// the read loop finishes.
func newStallGuard(ctx context.Context, body io.Closer, timeout time.Duration) *stallGuard {
	g := &stallGuard{last: time.Now(), done: make(chan struct{})}
	go func() {
		ticker := time.NewTicker(timeout / 3)
		defer ticker.Stop()
		for {
			select {
			case <-g.done:
				return
			case <-ctx.Done():
				return
			case now := <-ticker.C:
				g.mu.Lock()
				idle := now.Sub(g.last)
				if idle >= timeout && !g.tripped {
					g.tripped = true
					g.mu.Unlock()
					// Closing the body unblocks the in-flight Read.
					_ = body.Close()
					return
				}
				g.mu.Unlock()
			}
		}
	}()
	return g
}

// alive records that data was just received.
func (g *stallGuard) alive() {
	g.mu.Lock()
	g.last = time.Now()
	g.mu.Unlock()
}

// err returns a descriptive error when the guard closed the body, else nil. It
// lets the read loop report the stall rather than the generic "read on closed
// body" error that closing produces.
func (g *stallGuard) err() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.tripped {
		return fmt.Errorf("connection stalled: no data received for %s", stallTimeout)
	}
	return nil
}

// stop ends the watch. Safe to call more than once.
func (g *stallGuard) stop() {
	g.stopOnce.Do(func() { close(g.done) })
}

// getPartialOffset returns the size of an existing .part file, or 0 if none.
// If the partial file is larger than totalSize, or its size marker says it
// belongs to a file of another size, it's deleted and 0 is returned.
func (c *ChunkedDownloader) getPartialOffset(partPath string, totalSize int64) int64 {
	info, err := os.Stat(partPath)
	if err != nil {
		return 0
	}
	offset := info.Size()
	if totalSize > 0 && offset > totalSize {
		c.logger.Warn("partial file larger than expected, starting fresh",
			domain.F("partial_size", offset),
			domain.F("server_size", totalSize),
		)
		os.Remove(partPath)
		return 0
	}
	if recorded, ok := readSizeMarker(partPath); ok && totalSize > 0 && recorded != totalSize {
		// The URL now serves a different file: a platform hands out a new
		// link per run and may resolve it to another dub or another source.
		// Appending its tail to the old bytes would yield a corrupt video that
		// still passes the size check.
		c.logger.Warn("partial file belongs to a different file, starting fresh",
			domain.F("partial_of", recorded),
			domain.F("server_size", totalSize),
		)
		os.Remove(partPath)
		return 0
	}
	return offset
}

// sizeMarkerSuffix names the file next to a .part that records the total size
// of the file being downloaded into it.
const sizeMarkerSuffix = ".size"

// readSizeMarker returns the total size recorded for partPath. A missing or
// unreadable marker reports false: a .part left by an older build has none,
// and is resumed on the size checks alone, as before.
func readSizeMarker(partPath string) (int64, bool) {
	b, err := os.ReadFile(partPath + sizeMarkerSuffix)
	if err != nil {
		return 0, false
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// writeSizeMarker records the total size of the file partPath is a part of.
func writeSizeMarker(partPath string, totalSize int64) error {
	return fsutil.AtomicWrite(partPath+sizeMarkerSuffix, []byte(strconv.FormatInt(totalSize, 10)), 0644)
}

// removeSizeMarker drops the marker once the .part is gone.
func removeSizeMarker(partPath string) {
	_ = os.Remove(partPath + sizeMarkerSuffix)
}

// probeSize determines the file size: from a HEAD request, or — when HEAD is
// refused or states no length — from a one-byte ranged GET, whose
// Content-Range carries the total. Returns 0 if the size cannot be determined.
//
// The second try exists because HEAD is not universal: the platform's gateway
// routes the file for GET only and answers HEAD with 405, while serving Range
// requests perfectly well — and Range is all this downloader needs.
func (c *ChunkedDownloader) probeSize(ctx context.Context, url string) (int64, error) {
	probeCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	size, headErr := c.headSize(probeCtx, url)
	if headErr == nil && size > 0 {
		return size, nil
	}
	if ctx.Err() != nil {
		return 0, ctx.Err()
	}

	ranged, err := c.rangeSize(probeCtx, url)
	switch {
	case err == nil:
		return ranged, nil
	case headErr != nil:
		return 0, fmt.Errorf("%v; ranged GET: %w", headErr, err)
	default:
		return 0, err
	}
}

// headSize asks for the size with a HEAD request.
func (c *ChunkedDownloader) headSize(ctx context.Context, url string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, url, nil)
	if err != nil {
		return 0, err
	}
	c.applyAuth(req)

	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return 0, fmt.Errorf("HEAD returned HTTP %d", resp.StatusCode)
	}

	size := resp.ContentLength
	if size <= 0 {
		clStr := resp.Header.Get("Content-Length")
		if clStr != "" {
			size, _ = strconv.ParseInt(clStr, 10, 64)
		}
	}

	return size, nil
}

// rangeSize asks for the first byte and reads the total from Content-Range
// ("bytes 0-0/12345"). Only a 206 counts: a server that answers the range with
// the whole body (200) cannot resume, and its body is closed unread rather
// than downloaded here. An unknown total ("bytes 0-0/*") reports 0.
func (c *ChunkedDownloader) rangeSize(ctx context.Context, url string) (int64, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return 0, err
	}
	c.applyAuth(req)
	req.Header.Set("Range", "bytes=0-0")

	resp, err := c.client.Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusPartialContent:
	case http.StatusOK:
		return 0, nil
	default:
		return 0, fmt.Errorf("GET returned HTTP %d", resp.StatusCode)
	}
	return contentRangeTotal(resp.Header.Get("Content-Range")), nil
}

// contentRangeTotal parses the complete length out of a Content-Range header
// ("bytes 0-0/12345" → 12345); 0 when it is absent or unknown ("*").
func contentRangeTotal(h string) int64 {
	_, total, ok := strings.Cut(h, "/")
	if !ok {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// applyAuth sets authentication headers on the request.
// NOTE: Cookie is NOT sent to CDN hosts (cdntogo.net, etc.) — it causes
// throttling and timeouts. Only User-Agent and extra headers (Referer) are sent.
// Cookie is only needed for requests back to the site itself.
func (c *ChunkedDownloader) applyAuth(req *http.Request) {
	if c.auth.UserAgent != "" {
		req.Header.Set("User-Agent", c.auth.UserAgent)
	}
	if c.auth.Cookie != "" && c.cookieAllowed(req.URL.Host) {
		req.Header.Set("Cookie", c.auth.Cookie)
	}
	for k, v := range c.auth.Headers {
		req.Header.Set(k, v)
	}
}

// cookieAllowed reports whether host is the site the run targets (or one of its
// subdomains) and may therefore receive the session Cookie. When the caller
// never told us which site is in play, any known site host is accepted so a
// mirror is still authenticated rather than silently downgraded.
func (c *ChunkedDownloader) cookieAllowed(host string) bool {
	if c.auth.Site.IsZero() {
		return domain.AnyKnownSiteOwns(host)
	}
	return c.auth.Site.Owns(host)
}

// formatBytes formats a byte count as a human-readable string.
func formatBytes(b int64) string {
	const (
		KB = 1024
		MB = 1024 * KB
		GB = 1024 * MB
	)
	switch {
	case b >= GB:
		return fmt.Sprintf("%.1f GB", float64(b)/float64(GB))
	case b >= MB:
		return fmt.Sprintf("%.1f MB", float64(b)/float64(MB))
	case b >= KB:
		return fmt.Sprintf("%.1f KB", float64(b)/float64(KB))
	default:
		return fmt.Sprintf("%d B", b)
	}
}
