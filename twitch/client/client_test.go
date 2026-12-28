package client

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func stubTwitch(t *testing.T, respond func(attempt int32) (int, string, error)) {
	t.Helper()
	original := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = original })
	var attempts atomic.Int32
	http.DefaultTransport = roundTripFunc(func(*http.Request) (*http.Response, error) {
		status, body, err := respond(attempts.Add(1))
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: status, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})
}

const validToken = `{"access_token":"token","expires_in":3600}`

func TestNewClientRecoversWhenTwitchIsUnavailableAtStartup(t *testing.T) {
	for name, failure := range map[string]func() (int, string, error){
		"network": func() (int, string, error) { return 0, "", errors.New("no route to host") },
		"outage":  func() (int, string, error) { return http.StatusServiceUnavailable, "down", nil },
	} {
		t.Run(name, func(t *testing.T) {
			stubTwitch(t, func(attempt int32) (int, string, error) {
				if attempt == 1 {
					return failure()
				}
				return http.StatusOK, validToken, nil
			})
			c, err := NewClientContext(context.Background(), "id", "secret")
			if err != nil {
				t.Fatalf("an unavailable Twitch must not prevent startup: %v", err)
			}
			defer c.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if !c.WaitReady(ctx) {
				t.Fatal("client did not obtain a token after Twitch recovered")
			}
			if got := c.AccessToken(); got != "token" {
				t.Fatalf("access token = %q", got)
			}
		})
	}
}

func TestNewClientRejectsInvalidCredentials(t *testing.T) {
	stubTwitch(t, func(int32) (int, string, error) {
		return http.StatusForbidden, `{"message":"invalid client secret"}`, nil
	})
	if c, err := NewClientContext(context.Background(), "id", "wrong"); err == nil {
		c.Close()
		t.Fatal("expected rejected credentials to fail startup")
	}
}

func TestWaitReadyStopsWithContext(t *testing.T) {
	stubTwitch(t, func(int32) (int, string, error) { return 0, "", errors.New("offline") })
	c, err := NewClientContext(context.Background(), "id", "secret")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if c.WaitReady(ctx) {
		t.Fatal("a client without a token must not report ready")
	}
}
