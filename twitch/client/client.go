package client

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	twitchapi "github.com/c2bw/jellych/twitch/api"
)

type TwitchClient struct {
	clientID     string
	clientSecret string
	accessToken  string
	expiresIn    int
	mu           sync.RWMutex
	cancel       context.CancelFunc
	done         chan struct{}
	ready        chan struct{} // closed once the first token is available
}

func NewClient(clientID, clientSecret string) (*TwitchClient, error) {
	return NewClientContext(context.Background(), clientID, clientSecret)
}

// NewClientContext creates a Twitch client whose token refresh loop is tied to
// the supplied application context. If Twitch is unavailable, the client is
// returned without a token and keeps retrying; see WaitReady. Rejected
// credentials are an error.
func NewClientContext(ctx context.Context, clientID, clientSecret string) (*TwitchClient, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	tr, err := twitchapi.GetAccessTokenContext(ctx, clientID, clientSecret, "")
	if err != nil {
		if ctx.Err() != nil || credentialsRejected(err) {
			return nil, err
		}
		slog.Warn("Twitch is unavailable; continuing without it and retrying", "error", err)
	}

	twc := &TwitchClient{
		clientID:     clientID,
		clientSecret: clientSecret,
		ready:        make(chan struct{}),
	}
	if err == nil {
		twc.accessToken = tr.AccessToken
		twc.expiresIn = tr.ExpiresIn
		close(twc.ready)
	}
	ctx, cancel := context.WithCancel(ctx)
	twc.cancel = cancel
	twc.done = make(chan struct{})
	go twc.autoRefreshToken(ctx)
	return twc, nil
}

// credentialsRejected reports whether retrying cannot help because Twitch
// refused the request itself.
func credentialsRejected(err error) bool {
	var status *twitchapi.TokenStatusError
	return errors.As(err, &status) && status.StatusCode >= 400 && status.StatusCode < 500 &&
		status.StatusCode != http.StatusRequestTimeout && status.StatusCode != http.StatusTooManyRequests
}

// WaitReady blocks until the client has an access token. It returns false if
// ctx ends first.
func (c *TwitchClient) WaitReady(ctx context.Context) bool {
	if c == nil || c.ready == nil {
		return true
	}
	select {
	case <-c.ready:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *TwitchClient) AccessToken() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.accessToken
}

func (c *TwitchClient) ClientID() string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.clientID
}

func (client *TwitchClient) Close() {
	client.mu.RLock()
	cancel := client.cancel
	done := client.done
	client.mu.RUnlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		<-done
	}
}

func (client *TwitchClient) autoRefreshToken(ctx context.Context) {
	defer close(client.done)
	client.mu.RLock()
	refreshBase := client.expiresIn
	client.mu.RUnlock()
	refreshInterval := refreshIntervalFor(refreshBase)
	ticker := time.NewTicker(refreshInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		tr, err := twitchapi.GetAccessTokenContext(ctx, client.clientID, client.clientSecret, "")
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			slog.Error("failed to refresh Twitch token", "error", err)
			// Retry after a short delay if refresh fails
			ticker.Reset(30 * time.Second)
			continue
		}
		client.mu.Lock()
		if client.accessToken == "" {
			close(client.ready)
		}
		client.accessToken = tr.AccessToken
		client.expiresIn = tr.ExpiresIn
		expiresIn := client.expiresIn
		client.mu.Unlock()
		ticker.Reset(refreshIntervalFor(expiresIn)) // Reset timer based on new expiration
		slog.Info("successfully refreshed Twitch token", "expires_in", expiresIn)
	}
}

func refreshIntervalFor(expiresIn int) time.Duration {
	// Refresh 1 minute before expiration; clamp to avoid non-positive intervals.
	refreshIntervalSec := expiresIn - 60
	if refreshIntervalSec < 1 {
		refreshIntervalSec = 1
	}
	return time.Duration(refreshIntervalSec) * time.Second
}
