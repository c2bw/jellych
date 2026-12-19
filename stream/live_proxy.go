package stream

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"
)

const liveProxyURLCacheTTL = 2 * time.Minute
const maxLiveProxyURLCacheEntries = 256
const liveProxyRequestTimeout = 30 * time.Second
const liveProxyResolutionTimeout = 8 * time.Second
const liveProxyFetchTimeout = 5 * time.Second

// ErrLiveStreamOffline indicates the requested channel is offline or not playable.
var ErrLiveStreamOffline = errors.New("live stream offline or unavailable")

var resolveLiveProxyUpstream = func(ctx context.Context, channel string) (string, error) {
	upstreamURL, _, err := resolveLiveStreamURL(ctx, channel)
	if err != nil {
		if isOfflineLiveStreamError(err) {
			return "", fmt.Errorf("%w: %v", ErrLiveStreamOffline, err)
		}
		return "", err
	}
	return upstreamURL, nil
}

var liveProxyHTTPClient = &http.Client{Timeout: liveProxyRequestTimeout}

var fetchLiveProxyPlaylist = func(ctx context.Context, playlistURL string) ([]byte, error) {
	return FetchAndNormalizeHLSPlaylistWithClient(ctx, liveProxyHTTPClient, playlistURL)
}

type liveProxyURLCacheEntry struct {
	url       string
	expiresAt time.Time
}

type liveProxyURLCall struct {
	done chan struct{}
	url  string
	err  error
}

var liveProxyURLCache = struct {
	sync.Mutex
	entries  map[string]liveProxyURLCacheEntry
	inflight map[string]*liveProxyURLCall
}{}

// ResolveLiveStreamURL resolves a fresh upstream Twitch HLS media playlist URL
// for channel without fetching or rewriting the playlist body.
func ResolveLiveStreamURL(ctx context.Context, channel string) (string, error) {
	key := strings.ToLower(strings.TrimSpace(channel))
	if err := ValidateChannelName(key); err != nil {
		return "", err
	}
	return resolveLiveProxyUpstream(ctx, key)
}

// ResolveLiveProxyPlaylist resolves the upstream live HLS media playlist for
// channel and returns the normalized playlist with absolute segment URLs.
// The resolved upstream weaver URL is cached across polls while each call
// fetches the latest live sliding-window playlist.
func ResolveLiveProxyPlaylist(ctx context.Context, channel string) ([]byte, error) {
	key := strings.ToLower(strings.TrimSpace(channel))
	if err := ValidateChannelName(key); err != nil {
		return nil, err
	}

	// Leave room in the handler's 30s budget to replace a stalled CDN session.
	for attempt := 1; ; attempt++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		start := time.Now()
		upstreamURL, err := resolveCachedLiveProxyURL(ctx, key)
		resolveTime := time.Since(start)
		var data []byte
		if err == nil {
			fetchCtx, cancel := context.WithTimeout(ctx, liveProxyFetchTimeout)
			data, err = fetchLiveProxyPlaylist(fetchCtx, upstreamURL)
			cancel()
			if err != nil && ctx.Err() == nil {
				evictCachedLiveProxyURL(key, upstreamURL)
			}
		}

		elapsed := time.Since(start)
		level := slog.LevelDebug
		if resolveTime >= 50*time.Millisecond || elapsed >= 2*time.Second || attempt > 1 || err != nil {
			level = slog.LevelInfo
		}
		var failure slog.Attr
		var status playlistStatusError
		switch {
		case errors.As(err, &status):
			failure = slog.Int("upstream_status", int(status))
		case errors.Is(err, ErrLiveStreamOffline):
			failure = slog.String("failure", "offline")
		case errors.Is(err, context.DeadlineExceeded):
			failure = slog.String("failure", "timeout")
		case err != nil:
			failure = slog.String("error_type", fmt.Sprintf("%T", err))
		}
		slog.Log(ctx, level, "live proxy playlist", "channel", key, "attempt", attempt,
			"resolve", resolveTime, "fetch", elapsed-resolveTime, "ok", err == nil, failure)
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err == nil || attempt == 2 || !retryLiveProxyError(err) {
			return data, err
		}
	}
}

func retryLiveProxyError(err error) bool {
	var status playlistStatusError
	if errors.As(err, &status) {
		// A new signed URL can also recover an expired or missing CDN session.
		return status == 403 || status == 404 || status == 408 || status == 410 || status >= 500
	}
	var networkErr net.Error
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE) ||
		errors.As(err, &networkErr) && networkErr.Timeout()
}

func evictCachedLiveProxyURL(channel, url string) {
	liveProxyURLCache.Lock()
	defer liveProxyURLCache.Unlock()
	if entry, ok := liveProxyURLCache.entries[channel]; ok && entry.url == url {
		delete(liveProxyURLCache.entries, channel)
	}
}

func resolveCachedLiveProxyURL(ctx context.Context, channel string) (string, error) {
	now := time.Now()
	liveProxyURLCache.Lock()
	if entry, ok := liveProxyURLCache.entries[channel]; ok {
		if now.Before(entry.expiresAt) {
			entry.expiresAt = now.Add(liveProxyURLCacheTTL)
			liveProxyURLCache.entries[channel] = entry
			liveProxyURLCache.Unlock()
			return entry.url, nil
		}
		delete(liveProxyURLCache.entries, channel)
	}
	if call := liveProxyURLCache.inflight[channel]; call != nil {
		liveProxyURLCache.Unlock()
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-call.done:
			return call.url, call.err
		}
	}
	if liveProxyURLCache.entries == nil {
		liveProxyURLCache.entries = make(map[string]liveProxyURLCacheEntry)
	}
	if liveProxyURLCache.inflight == nil {
		liveProxyURLCache.inflight = make(map[string]*liveProxyURLCall)
	}
	call := &liveProxyURLCall{done: make(chan struct{})}
	liveProxyURLCache.inflight[channel] = call
	liveProxyURLCache.Unlock()

	go runLiveProxyURLResolution(channel, call)

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case <-call.done:
		return call.url, call.err
	}
}

func runLiveProxyURLResolution(channel string, call *liveProxyURLCall) {
	ctx, cancel := context.WithTimeout(context.Background(), liveProxyResolutionTimeout)
	defer cancel()
	upstreamURL, err := resolveLiveProxyUpstream(ctx, channel)

	liveProxyURLCache.Lock()
	call.url = upstreamURL
	call.err = err
	if err == nil && upstreamURL != "" {
		now := time.Now()
		for cachedChannel, entry := range liveProxyURLCache.entries {
			if now.After(entry.expiresAt) {
				delete(liveProxyURLCache.entries, cachedChannel)
			}
		}
		if len(liveProxyURLCache.entries) >= maxLiveProxyURLCacheEntries {
			for cachedChannel := range liveProxyURLCache.entries {
				delete(liveProxyURLCache.entries, cachedChannel)
				break
			}
		}
		liveProxyURLCache.entries[channel] = liveProxyURLCacheEntry{
			url:       upstreamURL,
			expiresAt: now.Add(liveProxyURLCacheTTL),
		}
	}
	delete(liveProxyURLCache.inflight, channel)
	close(call.done)
	liveProxyURLCache.Unlock()
}

func isOfflineLiveStreamError(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "no playback token returned") ||
		strings.Contains(msg, "stream may be offline") ||
		strings.Contains(msg, "no playable stream url returned") ||
		strings.Contains(msg, "404 not found")
}
