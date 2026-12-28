package server

import (
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

func TestStreamingResponsesOutlastWriteTimeout(t *testing.T) {
	for _, path := range []string{
		"/vod/test/file.mkv",
		"/vod/test/index.m3u8",
		"/live/test/index.m3u8",
		"/api/live-proxy/test/media/token",
		"/api/live-proxy/test/stream.mpegts",
		"/api/status",
	} {
		t.Run(path, func(t *testing.T) {
			slow := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				time.Sleep(100 * time.Millisecond)
				_, _ = io.WriteString(w, "complete response")
			})
			srv := httptest.NewUnstartedServer(newHandler(fstest.MapFS{}, Handlers{
				API: slow, Live: slow, LiveWrite: http.NotFoundHandler(),
			}))
			srv.Config.WriteTimeout = 25 * time.Millisecond
			srv.Start()
			t.Cleanup(srv.Close)
			client := srv.Client()
			client.Timeout = 5 * time.Second
			resp, err := client.Get(srv.URL + path)
			if path == "/api/status" {
				if err == nil {
					resp.Body.Close()
					t.Fatal("ordinary API response should retain its write timeout")
				}
				return
			}
			if err != nil {
				t.Fatalf("media response failed: %v", err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err != nil || string(body) != "complete response" {
				t.Fatalf("media response = %q, %v", body, err)
			}
		})
	}
}

func TestStartReturnsListenError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("failed to reserve test listener: %v", err)
	}
	defer ln.Close()

	srv, err := Start(ln.Addr().String(), testHandlers())
	if err == nil {
		if srv != nil {
			_ = srv.Close()
		}
		t.Fatal("expected Start to return listen error for an address already in use")
	}
	if srv != nil {
		t.Fatalf("expected nil server on listen error, got %#v", srv)
	}
}

func TestSecurityHeaders(t *testing.T) {
	handler := securityHeaders(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	rec := httptest.NewRecorder()

	handler.ServeHTTP(rec, req)

	csp := rec.Header().Get("Content-Security-Policy")
	for _, directive := range []string{
		"default-src 'self'",
		"script-src 'self'",
		"style-src 'self'",
		"connect-src 'self' wss://irc-ws.chat.twitch.tv:443",
		"media-src 'self' blob:",
		"worker-src 'self' blob:",
	} {
		if !strings.Contains(csp, directive) {
			t.Fatalf("Content-Security-Policy %q does not contain %q", csp, directive)
		}
	}
	if got := rec.Header().Get("Referrer-Policy"); got != "no-referrer" {
		t.Fatalf("Referrer-Policy = %q; want no-referrer", got)
	}
	if got := rec.Header().Get("X-Content-Type-Options"); got != "nosniff" {
		t.Fatalf("X-Content-Type-Options = %q; want nosniff", got)
	}
}

func TestHealth(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/health", nil)
	rec := httptest.NewRecorder()

	newHandler(fstest.MapFS{}, testHandlers()).ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; want %d", rec.Code, http.StatusOK)
	}
	if got := rec.Header().Get("Content-Type"); got != "text/plain; charset=utf-8" {
		t.Fatalf("Content-Type = %q; want text/plain", got)
	}
	if got := rec.Body.String(); got != "ok" {
		t.Fatalf("body = %q; want ok", got)
	}

	postReq := httptest.NewRequest(http.MethodPost, "/health", nil)
	postRec := httptest.NewRecorder()
	newHandler(fstest.MapFS{}, testHandlers()).ServeHTTP(postRec, postReq)
	if postRec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST status = %d; want %d", postRec.Code, http.StatusMethodNotAllowed)
	}
}

func TestStartConfiguresHTTPTimeouts(t *testing.T) {
	srv, err := Start("127.0.0.1:0", testHandlers())
	if err != nil {
		t.Fatalf("expected Start to succeed, got %v", err)
	}
	t.Cleanup(func() { _ = srv.Close() })

	if srv.ReadHeaderTimeout != 5*time.Second {
		t.Fatalf("expected ReadHeaderTimeout to be 5s, got %v", srv.ReadHeaderTimeout)
	}
	if srv.ReadTimeout != 30*time.Second {
		t.Fatalf("expected ReadTimeout to be 30s, got %v", srv.ReadTimeout)
	}
	if srv.WriteTimeout != 30*time.Second {
		t.Fatalf("expected WriteTimeout to be 30s, got %v", srv.WriteTimeout)
	}
	if srv.IdleTimeout != 2*time.Minute {
		t.Fatalf("expected IdleTimeout to be 2m, got %v", srv.IdleTimeout)
	}
}

func testHandlers() Handlers {
	notFound := http.NotFoundHandler()
	return Handlers{API: notFound, Live: notFound, LiveWrite: notFound}
}

func TestToolsRoutesServeToolsHTML(t *testing.T) {
	htmlFS := fstest.MapFS{
		"tools.html": &fstest.MapFile{Data: []byte("<!doctype html><title>Tools</title>")},
	}
	handler := newHandler(htmlFS, testHandlers())

	for _, path := range []string{"/tools", "/tools/"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d; want %d", path, rec.Code, http.StatusOK)
		}
		if !strings.Contains(rec.Body.String(), "<title>Tools</title>") {
			t.Fatalf("GET %s body = %q; want tools.html content", path, rec.Body.String())
		}
	}
}
