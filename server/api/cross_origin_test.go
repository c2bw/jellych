package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestCrossOriginMutationsAreRejected(t *testing.T) {
	for _, test := range []struct {
		name      string
		serverURL string
		headers   map[string]string
		want      int
	}{
		{name: "cross-site browser", headers: map[string]string{"Origin": "https://attacker.example", "Sec-Fetch-Site": "cross-site"}, want: http.StatusForbidden},
		// Browsers omit Sec-Fetch-Site for plain HTTP addresses on a LAN.
		{name: "cross-origin without fetch metadata", headers: map[string]string{"Origin": "https://attacker.example"}, want: http.StatusForbidden},
		{name: "same-origin browser", headers: map[string]string{"Origin": "http://jellych.lan", "Sec-Fetch-Site": "same-origin"}, want: http.StatusCreated},
		{name: "same-origin without fetch metadata", headers: map[string]string{"Origin": "http://jellych.lan"}, want: http.StatusCreated},
		{name: "non-browser client", want: http.StatusCreated},
		{name: "public URL behind a Host-rewriting proxy", serverURL: "https://jellych.example/base", headers: map[string]string{"Origin": "https://jellych.example"}, want: http.StatusCreated},
		{name: "public URL with explicit default port", serverURL: "https://Jellych.example:443", headers: map[string]string{"Origin": "https://jellych.example"}, want: http.StatusCreated},
	} {
		t.Run(test.name, func(t *testing.T) {
			state := &APIState{}
			state.SetPlaylistBaseURL(test.serverURL)
			request := httptest.NewRequest(http.MethodPost, "http://jellych.lan/api/channels/add", strings.NewReader(`{"name":"jankos"}`))
			request.Header.Set("Content-Type", "text/plain")
			for name, value := range test.headers {
				request.Header.Set(name, value)
			}
			response := httptest.NewRecorder()
			NewWithState(state).Handler().ServeHTTP(response, request)
			if response.Code != test.want {
				t.Fatalf("status = %d; want %d (%s)", response.Code, test.want, response.Body)
			}
			if added := len(state.GetChannels()) == 1; added != (test.want == http.StatusCreated) {
				t.Fatalf("channel added = %v with status %d", added, response.Code)
			}
		})
	}
}
