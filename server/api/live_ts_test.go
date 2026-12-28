package api

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/c2bw/jellych/stream"
)

type liveTSFixture struct {
	api      *API
	server   *httptest.Server
	upstream *httptest.Server
	starts   atomic.Int32
	failures sync.Map // segment name -> *atomic.Int32 of failures left
}

// playlist lists two-second segments first..last under a session-specific path.
func (f *liveTSFixture) playlist(session string, first, last int, tail string) []byte {
	var b strings.Builder
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:%d\n", first)
	for i := first; i <= last; i++ {
		fmt.Fprintf(&b, "#EXTINF:2.000,live\n%s/%s/%d.ts\n", f.upstream.URL, session, i)
	}
	return []byte(b.String() + tail)
}

func newLiveTSFixture(t *testing.T, resolve func(f *liveTSFixture, call int) ([]byte, error)) *liveTSFixture {
	t.Helper()
	oldPoll, oldStall, oldRetry := liveTSPollInterval, liveTSStallTimeout, liveTSRetryDelay
	liveTSPollInterval, liveTSStallTimeout, liveTSRetryDelay = 2*time.Millisecond, 150*time.Millisecond, time.Millisecond
	f := &liveTSFixture{}
	f.upstream = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimSuffix(r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:], ".ts")
		if left, ok := f.failures.Load(name); ok && left.(*atomic.Int32).Add(-1) >= 0 {
			// Truncate the body, which must not leak into the output.
			w.Header().Set("Content-Length", "100")
			_, _ = io.WriteString(w, "partial")
			return
		}
		_, _ = io.WriteString(w, "["+name+"]")
	}))
	var calls atomic.Int32
	state := &APIState{}
	state.SetChannels([]string{"alpha"})
	state.SetJellyfinWebhookSecret("secret")
	f.api = NewWithDependencies(state, Dependencies{
		VODMediaHTTPClient: f.upstream.Client(),
		Streams: completeTestStreamOperations(StreamOperations{
			Start: func(string) error { f.starts.Add(1); return nil },
			ResolveLiveProxyPlaylist: func(context.Context, string) ([]byte, error) {
				return resolve(f, int(calls.Add(1)))
			},
		}),
	})
	f.server = httptest.NewServer(f.api.Handler())
	t.Cleanup(func() {
		f.api.CloseLiveStreams()
		f.server.Close()
		f.upstream.Close()
		liveTSPollInterval, liveTSStallTimeout, liveTSRetryDelay = oldPoll, oldStall, oldRetry
	})
	return f
}

func (f *liveTSFixture) get(t *testing.T, query ...string) (*http.Response, string) {
	t.Helper()
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(f.server.URL + "/api/live-proxy/alpha/stream.mpegts" + strings.Join(query, ""))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp, string(body)
}

func wantSegments(first, last int) string {
	var b strings.Builder
	for i := first; i <= last; i++ {
		fmt.Fprintf(&b, "[%d]", i)
	}
	return b.String()
}

func TestLiveTSSendsBacklogThenNewSegmentsOnce(t *testing.T) {
	f := newLiveTSFixture(t, func(f *liveTSFixture, call int) ([]byte, error) {
		switch call {
		case 1:
			return f.playlist("one", 100, 114, ""), nil
		case 2: // slightly stale edge
			return f.playlist("one", 99, 113, ""), nil
		case 3:
			return nil, errors.New("temporary failure")
		case 4: // a new session has different URLs for the same segments
			return f.playlist("two", 101, 116, ""), nil
		default:
			return f.playlist("two", 103, 117, "#EXT-X-ENDLIST\n"), nil
		}
	})
	resp, body := f.get(t)
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != "video/mp2t" {
		t.Fatalf("status=%d headers=%v", resp.StatusCode, resp.Header)
	}
	if want := wantSegments(108, 117); body != want {
		t.Fatalf("body = %s; want %s", body, want)
	}
}

func TestLiveTSBacklogSetting(t *testing.T) {
	for query, want := range map[string]string{
		"":            wantSegments(9, 15),
		"?backlog=8":  wantSegments(12, 15),
		"?backlog=9":  wantSegments(11, 15),
		"?backlog=30": wantSegments(1, 15),
	} {
		t.Run(query, func(t *testing.T) {
			f := newLiveTSFixture(t, func(f *liveTSFixture, _ int) ([]byte, error) {
				return f.playlist("one", 1, 15, "#EXT-X-ENDLIST\n"), nil
			})
			if _, body := f.get(t, query); body != want {
				t.Fatalf("body = %s; want %s", body, want)
			}
			if resp, _ := f.get(t, "?backlog=-1"); resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("invalid backlog status = %d", resp.StatusCode)
			}
		})
	}
}

func TestLiveTSRetriesTruncatedSegmentAndSkipsMissingOne(t *testing.T) {
	f := newLiveTSFixture(t, func(f *liveTSFixture, _ int) ([]byte, error) {
		return f.playlist("one", 1, 7, "#EXT-X-ENDLIST\n"), nil
	})
	once, always := &atomic.Int32{}, &atomic.Int32{}
	once.Store(1)
	always.Store(1000)
	f.failures.Store("2", once)
	f.failures.Store("5", always)
	if _, body := f.get(t); body != "[1][2][3][4][6][7]" {
		t.Fatalf("body = %s", body)
	}
}

func TestLiveTSFollowsRestartedBroadcast(t *testing.T) {
	f := newLiveTSFixture(t, func(f *liveTSFixture, call int) ([]byte, error) {
		if call == 1 {
			return f.playlist("one", 500, 501, ""), nil
		}
		return f.playlist("two", 0, 1, "#EXT-X-ENDLIST\n"), nil
	})
	if _, body := f.get(t); body != "[500][501][0][1]" {
		t.Fatalf("body = %s", body)
	}
}

func TestLiveTSEndsWhenUpstreamStalls(t *testing.T) {
	f := newLiveTSFixture(t, func(f *liveTSFixture, call int) ([]byte, error) {
		if call == 1 {
			return f.playlist("one", 1, 3, ""), nil
		}
		return nil, stream.ErrLiveStreamOffline
	})
	if _, body := f.get(t); body != "[1][2][3]" {
		t.Fatalf("body = %s", body)
	}
}

func TestLiveTSReportsStartupErrors(t *testing.T) {
	for name, tc := range map[string]struct {
		playlist string
		err      error
		status   int
	}{
		"offline": {err: stream.ErrLiveStreamOffline, status: http.StatusNotFound},
		"failure": {err: errors.New("https://secret.example/token"), status: http.StatusBadGateway},
		"empty":   {playlist: "#EXTM3U\n", status: http.StatusBadGateway},
		"fmp4":    {playlist: "#EXTM3U\n#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:2,\nhttp://x.test/1.m4s\n", status: http.StatusBadGateway},
	} {
		t.Run(name, func(t *testing.T) {
			f := newLiveTSFixture(t, func(*liveTSFixture, int) ([]byte, error) { return []byte(tc.playlist), tc.err })
			resp, body := f.get(t)
			if resp.StatusCode != tc.status || strings.Contains(body, "secret") {
				t.Fatalf("status=%d body=%s", resp.StatusCode, body)
			}
		})
	}
}

func TestLiveTSSuppressesRemuxAndStopsOnShutdown(t *testing.T) {
	f := newLiveTSFixture(t, func(f *liveTSFixture, call int) ([]byte, error) {
		return f.playlist("one", call, call+6, ""), nil
	})
	webhook := func() {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/api/jellyfin/webhook",
			strings.NewReader(`{"action":"start","channel":"alpha","sessionId":"viewer","playbackMode":"remux"}`))
		req.Header.Set("X-Jellych-Secret", "secret")
		rec := httptest.NewRecorder()
		f.api.Handler().ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("webhook = %d: %s", rec.Code, rec.Body.String())
		}
	}
	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(f.server.URL + "/api/live-proxy/alpha/stream.mpegts")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	webhook()
	if got := f.starts.Load(); got != 0 {
		t.Fatalf("remux starts during continuous playback = %d", got)
	}
	f.api.CloseLiveStreams()
	if _, err := io.Copy(io.Discard, resp.Body); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for f.api.liveTS.isActive("alpha") {
		if time.Now().After(deadline) {
			t.Fatal("stream still tracked after shutdown")
		}
		time.Sleep(time.Millisecond)
	}
	webhook()
	if got := f.starts.Load(); got != 1 {
		t.Fatalf("remux starts without continuous playback = %d", got)
	}
}
