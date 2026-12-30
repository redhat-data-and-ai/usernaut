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
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redhat-data-and-ai/usernaut/pkg/config"
)

func TestDispatcherRetriesPendingDeliveryIndependentlyOfMembershipChanges(t *testing.T) {
	cache, err := newTestCache()
	require.NoError(t, err)

	notifier := &recordingNotifier{err: errors.New("webhook unavailable")}
	policy := config.DefaultAlertRetryPolicy()
	policy.JitterPercent = 0
	dispatcher := NewDispatcher(cache, notifier, policy)
	now := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	dispatcher.now = func() time.Time { return now }
	event := Event{EventID: "event-1", EventType: membershipChangeEventType}

	require.NoError(t, dispatcher.Enqueue(context.Background(), event))
	require.Error(t, dispatcher.Deliver(context.Background(), event.EventID))
	record, found, err := dispatcher.get(context.Background(), deliveryKey(event.EventID))
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, uint64(1), record.Attempts)
	assert.Equal(t, "webhook unavailable", record.LastError)
	assert.Equal(t, now.Add(time.Minute), record.NextAttemptAt)

	notifier.err = nil
	now = now.Add(time.Minute)
	require.NoError(t, dispatcher.DeliverPending(context.Background()))
	_, found, err = dispatcher.get(context.Background(), deliveryKey(event.EventID))
	require.NoError(t, err)
	assert.False(t, found)
	assert.Len(t, notifier.events, 2)
}

type permanentNotifierError struct{}

func (permanentNotifierError) Error() string             { return "webhook rejected payload" }
func (permanentNotifierError) Retryable() bool           { return false }
func (permanentNotifierError) RetryAfter() time.Duration { return 0 }

type retryAfterNotifierError struct{ after time.Duration }

func (e retryAfterNotifierError) Error() string             { return "webhook rate limited" }
func (e retryAfterNotifierError) Retryable() bool           { return true }
func (e retryAfterNotifierError) RetryAfter() time.Duration { return e.after }

func TestDispatcherParksPermanentDeliveryFailure(t *testing.T) {
	cache, err := newTestCache()
	require.NoError(t, err)

	notifier := &recordingNotifier{err: permanentNotifierError{}}
	policy := config.DefaultAlertRetryPolicy()
	policy.JitterPercent = 0
	dispatcher := NewDispatcher(cache, notifier, policy)
	event := Event{EventID: "event-permanent", EventType: membershipChangeEventType}

	require.NoError(t, dispatcher.Enqueue(context.Background(), event))
	require.Error(t, dispatcher.Deliver(context.Background(), event.EventID))
	record, found, err := dispatcher.get(context.Background(), deliveryKey(event.EventID))
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, deliveryParked, record.Status)
	assert.Equal(t, uint64(1), record.Attempts)

	require.NoError(t, dispatcher.DeliverPending(context.Background()))
	assert.Len(t, notifier.events, 1)
}

func TestDispatcherParksEventAfterMaximumAttempts(t *testing.T) {
	cache, err := newTestCache()
	require.NoError(t, err)

	notifier := &recordingNotifier{err: errors.New("webhook unavailable")}
	policy := config.DefaultAlertRetryPolicy()
	policy.MaxAttempts = 1
	policy.JitterPercent = 0
	dispatcher := NewDispatcher(cache, notifier, policy)
	event := Event{EventID: "event-exhausted", EventType: membershipChangeEventType}

	require.NoError(t, dispatcher.Enqueue(context.Background(), event))
	require.Error(t, dispatcher.Deliver(context.Background(), event.EventID))
	record, found, err := dispatcher.get(context.Background(), deliveryKey(event.EventID))
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, deliveryParked, record.Status)
	assert.Equal(t, uint64(1), record.Attempts)
}

func TestDispatcherParksEventWhenNextRetryExceedsRetryWindow(t *testing.T) {
	cache, err := newTestCache()
	require.NoError(t, err)

	policy := config.DefaultAlertRetryPolicy()
	policy.MaxAge = time.Hour
	dispatcher := NewDispatcher(cache, &recordingNotifier{
		err: retryAfterNotifierError{after: 2 * time.Hour},
	}, policy)
	event := Event{EventID: "event-retry-window", EventType: membershipChangeEventType}

	require.NoError(t, dispatcher.Enqueue(context.Background(), event))
	require.Error(t, dispatcher.Deliver(context.Background(), event.EventID))
	record, found, err := dispatcher.get(context.Background(), deliveryKey(event.EventID))
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, deliveryParked, record.Status)
}

func TestDispatcherBlocksWithoutNotifierAndResumesAfterRestart(t *testing.T) {
	cache, err := newTestCache()
	require.NoError(t, err)

	policy := config.DefaultAlertRetryPolicy()
	baseTime := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	dispatcher := NewDispatcher(cache, nil, policy)
	dispatcher.now = func() time.Time { return baseTime }
	event := Event{EventID: "event-blocked", EventType: membershipChangeEventType}

	require.NoError(t, dispatcher.Enqueue(context.Background(), event))
	require.Error(t, dispatcher.Deliver(context.Background(), event.EventID))
	record, found, err := dispatcher.get(context.Background(), deliveryKey(event.EventID))
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, deliveryBlocked, record.Status)
	assert.Zero(t, record.Attempts)

	notifier := &recordingNotifier{}
	restartedDispatcher := NewDispatcher(cache, notifier, policy)
	restartedDispatcher.now = func() time.Time { return baseTime.Add(25 * time.Hour) }
	require.NoError(t, restartedDispatcher.DeliverPending(context.Background()))
	_, found, err = restartedDispatcher.get(context.Background(), deliveryKey(event.EventID))
	require.NoError(t, err)
	assert.False(t, found)
	assert.Len(t, notifier.events, 1)
}

func TestDispatcherBlocksOldPendingEventBeforeRetryLimits(t *testing.T) {
	cache, err := newTestCache()
	require.NoError(t, err)
	policy := config.DefaultAlertRetryPolicy()
	baseTime := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	event := Event{EventID: "event-old-pending", EventType: membershipChangeEventType}

	queuedDispatcher := NewDispatcher(cache, &recordingNotifier{}, policy)
	queuedDispatcher.now = func() time.Time { return baseTime }
	require.NoError(t, queuedDispatcher.Enqueue(context.Background(), event))

	blockedDispatcher := NewDispatcher(cache, nil, policy)
	blockedDispatcher.now = func() time.Time { return baseTime.Add(25 * time.Hour) }
	require.Error(t, blockedDispatcher.DeliverPending(context.Background()))
	record, found, err := blockedDispatcher.get(context.Background(), deliveryKey(event.EventID))
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, deliveryBlocked, record.Status)
	assert.Zero(t, record.Attempts)
}

type blockingNotifier struct {
	started chan struct{}
	release chan struct{}
	mu      sync.Mutex
	calls   int
}

func (n *blockingNotifier) Notify(_ context.Context, _ Event) error {
	n.mu.Lock()
	n.calls++
	n.mu.Unlock()
	select {
	case n.started <- struct{}{}:
	default:
	}
	<-n.release
	return nil
}

func TestDispatcherDoesNotBlockEnqueueDuringDelivery(t *testing.T) {
	cache, err := newTestCache()
	require.NoError(t, err)
	notifier := &blockingNotifier{started: make(chan struct{}, 1), release: make(chan struct{})}
	dispatcher := NewDispatcher(cache, notifier, config.DefaultAlertRetryPolicy())
	first := Event{EventID: "event-in-flight", EventType: membershipChangeEventType}
	second := Event{EventID: "event-enqueue", EventType: membershipChangeEventType}
	require.NoError(t, dispatcher.Enqueue(context.Background(), first))

	firstDone := make(chan error, 1)
	go func() { firstDone <- dispatcher.Deliver(context.Background(), first.EventID) }()
	select {
	case <-notifier.started:
	case <-time.After(time.Second):
		t.Fatal("delivery did not start")
	}
	require.NoError(t, dispatcher.Deliver(context.Background(), first.EventID))

	enqueued := make(chan error, 1)
	go func() { enqueued <- dispatcher.Enqueue(context.Background(), second) }()
	select {
	case err := <-enqueued:
		require.NoError(t, err)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("enqueue was blocked by webhook delivery")
	}

	close(notifier.release)
	require.NoError(t, <-firstDone)

	notifier.mu.Lock()
	defer notifier.mu.Unlock()
	assert.Equal(t, 1, notifier.calls)
}
