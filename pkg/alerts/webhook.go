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
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/redhat-data-and-ai/usernaut/pkg/config"
)

// WebhookError classifies a webhook response for bounded retry handling.
type WebhookError struct {
	StatusCode int
	Status     string
	After      time.Duration
}

func (e *WebhookError) Error() string {
	return fmt.Sprintf("alert webhook returned status %s", e.Status)
}
func (e *WebhookError) Retryable() bool {
	return e.StatusCode == http.StatusRequestTimeout ||
		e.StatusCode == http.StatusTooManyRequests ||
		e.StatusCode >= http.StatusInternalServerError
}
func (e *WebhookError) RetryAfter() time.Duration { return e.After }

type transportError struct {
	cause error
}

func (e *transportError) Error() string { return "send alert webhook request failed" }
func (e *transportError) Unwrap() error { return e.cause }

// WebhookNotifier delivers alert events using an HTTP POST request.
type WebhookNotifier struct {
	url     string
	headers map[string]string
	client  *http.Client
}

// NewWebhookNotifier returns a generic webhook notifier. An empty URL disables
// construction so callers can safely leave delivery unconfigured.
func NewWebhookNotifier(cfg config.AlertWebhookConfig) (*WebhookNotifier, error) {
	if strings.TrimSpace(cfg.URL) == "" {
		return nil, nil
	}
	parsedURL, err := url.ParseRequestURI(cfg.URL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("alert webhook URL must be an absolute http or https URL")
	}
	timeout := 10 * time.Second
	if cfg.Timeout != "" {
		parsed, err := time.ParseDuration(cfg.Timeout)
		if err != nil {
			return nil, fmt.Errorf("parse alert webhook timeout: %w", err)
		}
		if parsed <= 0 {
			return nil, fmt.Errorf("alert webhook timeout must be positive")
		}
		timeout = parsed
	}
	return &WebhookNotifier{
		url:     cfg.URL,
		headers: cfg.Headers,
		client: &http.Client{
			Timeout:       timeout,
			CheckRedirect: stopRedirects,
		},
	}, nil
}

func stopRedirects(_ *http.Request, _ []*http.Request) error {
	return http.ErrUseLastResponse
}

// Notify posts one event to the configured webhook endpoint.
func (n *WebhookNotifier) Notify(ctx context.Context, event Event) error {
	payload, err := json.Marshal(event)
	if err != nil {
		return fmt.Errorf("encode alert webhook payload: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, n.url, bytes.NewReader(payload))
	if err != nil {
		return fmt.Errorf("create alert webhook request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	for name, value := range n.headers {
		req.Header.Set(name, value)
	}
	response, err := n.client.Do(req)
	if err != nil {
		return &transportError{cause: err}
	}
	defer func() { _ = response.Body.Close() }()
	_, _ = io.Copy(io.Discard, response.Body)
	if response.StatusCode < http.StatusOK || response.StatusCode >= http.StatusMultipleChoices {
		return &WebhookError{
			StatusCode: response.StatusCode,
			Status:     response.Status,
			After:      retryAfterHeader(response.Header.Get("Retry-After")),
		}
	}
	return nil
}

func retryAfterHeader(value string) time.Duration {
	seconds, err := strconv.ParseUint(strings.TrimSpace(value), 10, 64)
	if err != nil || seconds == 0 {
		return 0
	}
	const maxDuration = time.Duration(1<<63 - 1)
	if seconds > uint64(maxDuration/time.Second) {
		return maxDuration
	}
	return time.Duration(seconds) * time.Second
}
