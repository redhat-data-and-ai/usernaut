/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package alerts

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redhat-data-and-ai/usernaut/pkg/config"
)

func TestWebhookNotifierNotify(t *testing.T) {
	var received Event
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.Equal(t, "test-token", r.Header.Get("Authorization"))
		require.NoError(t, json.NewDecoder(r.Body).Decode(&received))
		w.WriteHeader(http.StatusAccepted)
	}))
	defer server.Close()

	notifier, err := NewWebhookNotifier(config.AlertWebhookConfig{
		URL:     server.URL,
		Timeout: "1s",
		Headers: map[string]string{"Authorization": "test-token"},
	})
	require.NoError(t, err)
	require.NoError(t, notifier.Notify(context.Background(), Event{
		EventID: "event-1", EventType: membershipChangeEventType,
	}))
	assert.Equal(t, "event-1", received.EventID)
}

func TestNewWebhookNotifierWithoutURL(t *testing.T) {
	notifier, err := NewWebhookNotifier(config.AlertWebhookConfig{})
	require.NoError(t, err)
	assert.Nil(t, notifier)
}

func TestWebhookNotifierClassifiesHTTPFailures(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		retryAfter string
		retryable  bool
		wantAfter  time.Duration
	}{
		{name: "bad request is permanent", statusCode: http.StatusBadRequest},
		{name: "request timeout is retryable", statusCode: http.StatusRequestTimeout, retryable: true},
		{
			name:       "rate limit is retryable",
			statusCode: http.StatusTooManyRequests,
			retryAfter: "30",
			retryable:  true,
			wantAfter:  30 * time.Second,
		},
		{name: "server error is retryable", statusCode: http.StatusInternalServerError, retryable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.statusCode)
			}))
			defer server.Close()

			notifier, err := NewWebhookNotifier(config.AlertWebhookConfig{URL: server.URL})
			require.NoError(t, err)
			err = notifier.Notify(context.Background(), Event{EventID: "event-1"})
			require.Error(t, err)

			var webhookErr *WebhookError
			require.ErrorAs(t, err, &webhookErr)
			assert.Equal(t, tc.statusCode, webhookErr.StatusCode)
			assert.Equal(t, tc.retryable, webhookErr.Retryable())
			assert.Equal(t, tc.wantAfter, webhookErr.RetryAfter())
		})
	}
}

func TestWebhookNotifierConnectionErrorIsRetryable(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()

	notifier, err := NewWebhookNotifier(config.AlertWebhookConfig{URL: url, Timeout: "1s"})
	require.NoError(t, err)
	err = notifier.Notify(context.Background(), Event{EventID: "event-1"})
	require.Error(t, err)

	var webhookErr *WebhookError
	assert.False(t, errors.As(err, &webhookErr))
	assert.True(t, isRetryable(err))
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func TestWebhookNotifierSanitizesTransportErrors(t *testing.T) {
	const webhookURL = "https://user:secret@example.test/alerts?token=secret"
	notifier := &WebhookNotifier{
		url: webhookURL,
		client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			return nil, &url.Error{Op: "Post", URL: req.URL.String(), Err: errors.New("connection refused")}
		})},
	}

	err := notifier.Notify(context.Background(), Event{EventID: "event-1"})
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "secret")
	assert.NotContains(t, err.Error(), "example.test")
	var urlErr *url.Error
	assert.True(t, errors.As(err, &urlErr))
	assert.True(t, isRetryable(err))
}

func TestWebhookNotifierRejectsRedirects(t *testing.T) {
	redirectTargetCalled := false
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetCalled = true
		w.WriteHeader(http.StatusAccepted)
	}))
	defer target.Close()
	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", target.URL)
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	defer redirector.Close()

	notifier, err := NewWebhookNotifier(config.AlertWebhookConfig{URL: redirector.URL})
	require.NoError(t, err)
	err = notifier.Notify(context.Background(), Event{EventID: "event-1"})
	require.Error(t, err)
	var webhookErr *WebhookError
	require.ErrorAs(t, err, &webhookErr)
	assert.Equal(t, http.StatusTemporaryRedirect, webhookErr.StatusCode)
	assert.False(t, webhookErr.Retryable())
	assert.False(t, redirectTargetCalled)
}

func TestRetryAfterHeader(t *testing.T) {
	dateValue := time.Now().Add(time.Minute).Format(http.TimeFormat)
	for _, tc := range []struct {
		name  string
		value string
		want  time.Duration
	}{
		{name: "missing"},
		{name: "invalid", value: "tomorrow"},
		{name: "HTTP date", value: dateValue},
		{name: "seconds", value: "30", want: 30 * time.Second},
		{name: "oversized seconds", value: "9223372037", want: time.Duration(1<<63 - 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, retryAfterHeader(tc.value))
		})
	}
}
