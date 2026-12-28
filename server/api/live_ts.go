package api

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/c2bw/jellych/stream"
)

const (
	// Jellyfin waits for up to three HLS segments of its own before starting.
	// Those hold about twelve seconds of Twitch video, so send slightly more.
	liveTSBacklogSeconds = 14
	// Twitch playlists hold about thirty seconds, so more has no effect.
	liveTSMinBacklogSeconds = 2
	liveTSMaxBacklogSeconds = 30
	// Segments fetched ahead of the writer. This also bounds memory per viewer.
	liveTSPrefetch        = 3
	liveTSFetchAttempts   = 2
	liveTSFetchTimeout    = 15 * time.Second
	liveTSWriteTimeout    = 10 * time.Minute
	liveTSMaxSegmentBytes = 64 << 20
	// A sequence this far behind means the broadcast restarted, not that an
	// edge server returned a slightly stale playlist.
	liveTSSequenceReset = 15
)

var (
	liveTSPollInterval = time.Second
	liveTSStallTimeout = 30 * time.Second
	liveTSRetryDelay   = 250 * time.Millisecond
)

var errLiveTSUnsupported = errors.New("live stream does not use MPEG-TS segments")

// liveTSTracker owns the continuous live responses of one API instance.
type liveTSTracker struct {
	ctx    context.Context
	cancel context.CancelFunc
	mu     sync.Mutex
	active map[string]int
}

func newLiveTSTracker() *liveTSTracker {
	ctx, cancel := context.WithCancel(context.Background())
	return &liveTSTracker{ctx: ctx, cancel: cancel, active: make(map[string]int)}
}

func (t *liveTSTracker) open(channel string) func() {
	t.mu.Lock()
	t.active[channel]++
	t.mu.Unlock()
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.active[channel]--; t.active[channel] <= 0 {
			delete(t.active, channel)
		}
	}
}

func (t *liveTSTracker) isActive(channel string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.active[channel] > 0
}

// CloseLiveStreams ends continuous live responses, which would otherwise hold
// up a graceful HTTP server shutdown.
func (a *API) CloseLiveStreams() {
	a.liveTS.cancel()
}

type liveTSSegment struct {
	sequence int64
	duration float64
	url      string
}

func parseLiveTSPlaylist(playlist []byte) (segments []liveTSSegment, ended bool, err error) {
	var sequence int64
	var duration float64
	for _, line := range strings.Split(string(playlist), "\n") {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			sequence, err = strconv.ParseInt(strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")), 10, 64)
			if err != nil {
				return nil, false, fmt.Errorf("invalid live media sequence: %w", err)
			}
		case strings.HasPrefix(line, "#EXT-X-MAP:"):
			return nil, false, errLiveTSUnsupported
		case line == "#EXT-X-ENDLIST":
			ended = true
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			duration, _ = strconv.ParseFloat(strings.TrimSpace(value), 64)
		case line[0] != '#':
			segments = append(segments, liveTSSegment{sequence: sequence, duration: duration, url: line})
			sequence++
			duration = 0
		}
	}
	return segments, ended, nil
}

// parseLiveTSBacklog reads an optional backlog length in whole seconds.
func parseLiveTSBacklog(raw string) (int, error) {
	if raw == "" {
		return liveTSBacklogSeconds, nil
	}
	seconds, err := strconv.Atoi(raw)
	if err != nil || seconds < liveTSMinBacklogSeconds || seconds > liveTSMaxBacklogSeconds {
		return 0, fmt.Errorf("backlog must be a whole number of seconds from %d to %d", liveTSMinBacklogSeconds, liveTSMaxBacklogSeconds)
	}
	return seconds, nil
}

// liveTSBacklog returns the shortest tail holding at least seconds of media.
func liveTSBacklog(segments []liveTSSegment, backlog int) []liveTSSegment {
	seconds := float64(backlog)
	for i := len(segments) - 1; i >= 0; i-- {
		if seconds -= segments[i].duration; seconds <= 0 {
			return segments[i:]
		}
	}
	return segments
}

// nextLiveTSSegments returns the segments following last. Sequence numbers,
// unlike URLs, stay the same when a new upstream session is resolved.
func nextLiveTSSegments(segments []liveTSSegment, last int64, backlog int) []liveTSSegment {
	if len(segments) == 0 {
		return nil
	}
	if last-segments[len(segments)-1].sequence > liveTSSequenceReset {
		return liveTSBacklog(segments, backlog)
	}
	for i, segment := range segments {
		if segment.sequence > last {
			return segments[i:]
		}
	}
	return nil
}

// handleGetLiveTS serves a channel as one continuous MPEG-TS response. Clients
// get the recent backlog at once instead of polling a playlist for it.
func (a *API) handleGetLiveTS(w http.ResponseWriter, r *http.Request) {
	channel, ok := requireValidChannelName(w, r.PathValue("channel"))
	if !ok {
		return
	}
	backlog, err := parseLiveTSBacklog(r.URL.Query().Get("backlog"))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	setHeaders := func() {
		w.Header().Set("Content-Type", "video/mp2t")
		w.Header().Set("Cache-Control", "no-store")
		// Keep nginx from spooling an endless response to disk.
		w.Header().Set("X-Accel-Buffering", "no")
	}
	if r.Method == http.MethodHead {
		setHeaders()
		return
	}

	defer a.liveTS.open(channel)()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(a.liveTS.ctx, cancel)()

	started := time.Now()
	lastProgress := started
	sending := false
	var last int64
	controller := http.NewResponseController(w)
	write := func(segment liveTSSegment, data []byte) error {
		if !sending {
			setHeaders()
			slog.Info("live stream started", "channel", channel, "elapsed", time.Since(started))
			sending = true
		}
		_ = controller.SetWriteDeadline(time.Now().Add(liveTSWriteTimeout))
		if _, err := w.Write(data); err != nil {
			return err
		}
		lastProgress = time.Now()
		return controller.Flush()
	}

	for {
		segments, ended, err := a.resolveLiveTSSegments(ctx, channel)
		if ctx.Err() != nil {
			return
		}
		if err != nil && (!sending || errors.Is(err, errLiveTSUnsupported)) {
			if !errors.Is(err, stream.ErrLiveStreamOffline) {
				slog.Warn("failed to open live stream", "channel", channel, "error_type", fmt.Sprintf("%T", err))
			}
			if !sending {
				writeLiveTSError(w, err)
			}
			return
		}
		if err == nil {
			pending := nextLiveTSSegments(segments, last, backlog)
			if !sending {
				pending = liveTSBacklog(segments, backlog)
			}
			if len(pending) > 0 {
				if err := a.sendLiveTSSegments(ctx, channel, pending, write); err != nil {
					return
				}
				last = pending[len(pending)-1].sequence
			}
			if !sending {
				http.Error(w, "failed to fetch live stream media", http.StatusBadGateway)
				return
			}
			if ended {
				return
			}
		}
		if time.Since(lastProgress) >= liveTSStallTimeout {
			slog.Info("live stream ended", "channel", channel, "elapsed", time.Since(started))
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(liveTSPollInterval):
		}
	}
}

func writeLiveTSError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, stream.ErrLiveStreamOffline):
		http.Error(w, "stream is offline or unavailable", http.StatusNotFound)
	case errors.Is(err, errLiveTSUnsupported):
		http.Error(w, errLiveTSUnsupported.Error(), http.StatusBadGateway)
	default:
		http.Error(w, "failed to resolve live stream playlist", http.StatusBadGateway)
	}
}

func (a *API) resolveLiveTSSegments(ctx context.Context, channel string) ([]liveTSSegment, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	playlist, err := a.streams.ResolveLiveProxyPlaylist(ctx, channel)
	if err != nil {
		return nil, false, err
	}
	return parseLiveTSPlaylist(playlist)
}

// sendLiveTSSegments fetches a few segments in parallel and writes them in
// order. A segment is buffered whole so a retry never repeats partial data. One
// that stays unavailable is skipped, as an HLS client would do.
func (a *API) sendLiveTSSegments(ctx context.Context, channel string, segments []liveTSSegment, write func(liveTSSegment, []byte) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	type result struct {
		data []byte
		err  error
	}
	results := make([]chan result, len(segments))
	for i := range results {
		results[i] = make(chan result, 1)
	}
	slots := make(chan struct{}, liveTSPrefetch)
	go func() {
		for i, segment := range segments {
			select {
			case slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			go func() {
				data, err := a.fetchLiveTSSegment(ctx, segment.url)
				results[i] <- result{data: data, err: err}
			}()
		}
	}()

	for i, segment := range segments {
		var fetched result
		select {
		case <-ctx.Done():
			return ctx.Err()
		case fetched = <-results[i]:
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if fetched.err != nil {
			slog.Warn("skipping unavailable live segment", "channel", channel, "sequence", segment.sequence, "error_type", fmt.Sprintf("%T", fetched.err))
		} else if err := write(segment, fetched.data); err != nil {
			return err
		}
		<-slots
	}
	return nil
}

func (a *API) fetchLiveTSSegment(ctx context.Context, segmentURL string) ([]byte, error) {
	for attempt := 1; ; attempt++ {
		data, err := a.fetchLiveTSSegmentOnce(ctx, segmentURL)
		if err == nil || attempt == liveTSFetchAttempts || ctx.Err() != nil {
			return data, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(liveTSRetryDelay):
		}
	}
}

func (a *API) fetchLiveTSSegmentOnce(ctx context.Context, segmentURL string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, liveTSFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, segmentURL, nil)
	if err != nil {
		return nil, err
	}
	resp, err := a.vodMediaHTTPClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("upstream live segment returned status %d", resp.StatusCode)
	}
	if resp.ContentLength > liveTSMaxSegmentBytes {
		return nil, errVODMediaObjectTooLarge
	}
	var body bytes.Buffer
	if resp.ContentLength > 0 {
		body.Grow(int(resp.ContentLength) + bytes.MinRead)
	}
	if _, err := body.ReadFrom(io.LimitReader(resp.Body, liveTSMaxSegmentBytes+1)); err != nil {
		return nil, err
	}
	if body.Len() > liveTSMaxSegmentBytes {
		return nil, errVODMediaObjectTooLarge
	}
	return body.Bytes(), nil
}
