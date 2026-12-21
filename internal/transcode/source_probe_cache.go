package transcode

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// sourceProbeCache remembers probeSource results per source identity. Every
// job ffprobes its source before ffmpeg starts (rotation, bitrate, HEVC
// extradata), and a playback dispatches many jobs for one file: the start,
// each scrub that restarts the encode, each ABR rung start. Those values never
// change for a given file, so a probe is reused while the file's identity
// (path, size, modification time) holds.
//
// A local source is identified by os.Stat. An HTTP source (a storage-less
// worker reading the primary's /media/stream, or an object-store signed URL)
// by a one-byte ranged GET: the total size from Content-Range plus the ETag or
// Last-Modified validator — one small request instead of an ffprobe pass over
// HTTP. A source with no usable identity, and a failed probe, is never cached.
type sourceProbeCache struct {
	mu sync.Mutex
	m  map[string]sourceProbeCacheEntry
}

type sourceProbeCacheEntry struct {
	probe sourceProbe
	at    time.Time
}

// sourceProbeCacheMax bounds the cache; past it the oldest entry goes.
const sourceProbeCacheMax = 512

// runSourceProbe indirects probeSource so tests can count probes.
var runSourceProbe = probeSource

// sourceIdentityClient fetches HTTP source identities. Short timeout: on any
// failure the job just probes uncached.
var sourceIdentityClient = &http.Client{Timeout: 3 * time.Second}

// probe returns the source probe for input, from the cache when the source's
// identity is unchanged.
func (c *sourceProbeCache) probe(ctx context.Context, input string) sourceProbe {
	key := sourceIdentity(ctx, input)
	if key != "" {
		c.mu.Lock()
		e, ok := c.m[key]
		c.mu.Unlock()
		if ok {
			return e.probe
		}
	}
	p, ok := runSourceProbe(ctx, input)
	if ok && key != "" {
		c.store(key, p, time.Now())
	}
	return p
}

func (c *sourceProbeCache) store(key string, p sourceProbe, now time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = make(map[string]sourceProbeCacheEntry)
	}
	if _, ok := c.m[key]; !ok && len(c.m) >= sourceProbeCacheMax {
		var oldest string
		var oldestAt time.Time
		for k, e := range c.m {
			if oldest == "" || e.at.Before(oldestAt) {
				oldest, oldestAt = k, e.at
			}
		}
		delete(c.m, oldest)
	}
	c.m[key] = sourceProbeCacheEntry{probe: p, at: now}
}

// sourceIdentity names input's current version, or "" when it can't tell.
func sourceIdentity(ctx context.Context, input string) string {
	if isHTTPURL(input) {
		return httpSourceIdentity(ctx, input)
	}
	fi, err := os.Stat(input)
	if err != nil || !fi.Mode().IsRegular() {
		return ""
	}
	return "file\x00" + input + "\x00" + strconv.FormatInt(fi.Size(), 10) + "\x00" + strconv.FormatInt(fi.ModTime().UnixNano(), 10)
}

// httpSourceIdentity reads an HTTP source's size and validator with a
// one-byte ranged GET. The query string (a per-session stream token or a URL
// signature) is left out of the key; host and path name the file.
func httpSourceIdentity(ctx context.Context, src string) string {
	u, err := url.Parse(src)
	if err != nil {
		return ""
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, src, nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Range", "bytes=0-0")
	// The primary attributes /media/stream traffic to a Now Playing entry by
	// User-Agent product; name it like the ffprobe/ffmpeg requests of the same
	// job ("Lavf/…") so the card doesn't flicker to another client name.
	req.Header.Set("User-Agent", "Lavf/onscreen-worker")
	resp, err := sourceIdentityClient.Do(req)
	if err != nil {
		return ""
	}
	defer func() { _ = resp.Body.Close() }()
	var size string
	switch resp.StatusCode {
	case http.StatusPartialContent:
		cr := resp.Header.Get("Content-Range") // "bytes 0-0/12345"
		i := strings.LastIndexByte(cr, '/')
		if i < 0 || cr[i+1:] == "*" {
			return ""
		}
		size = cr[i+1:]
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16))
	case http.StatusOK:
		if resp.ContentLength < 0 {
			return ""
		}
		size = strconv.FormatInt(resp.ContentLength, 10)
	default:
		return ""
	}
	validator := resp.Header.Get("ETag")
	if validator == "" {
		validator = resp.Header.Get("Last-Modified")
	}
	if validator == "" {
		return ""
	}
	return "http\x00" + u.Host + u.Path + "\x00" + size + "\x00" + validator
}
