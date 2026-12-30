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
	"fmt"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/redhat-data-and-ai/usernaut/pkg/cache"
	"github.com/redhat-data-and-ai/usernaut/pkg/config"
	"github.com/redis/go-redis/v9"
)

const deliveryKeyPrefix = "alert:delivery:"

// DeliveryRecord stores durable state for an outbound alert notification.
type DeliveryRecord struct {
	Event            Event     `json:"event"`
	Status           string    `json:"status"`
	Attempts         uint64    `json:"attempts"`
	LastError        string    `json:"last_error,omitempty"`
	NextAttemptAt    time.Time `json:"next_attempt_at,omitempty"`
	RetryWindowStart time.Time `json:"retry_window_start"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

const (
	deliveryPending = "pending"
	deliveryParked  = "parked"
	deliveryBlocked = "blocked"
)

// RetryableError describes whether a notifier failure can be retried.
type RetryableError interface {
	error
	Retryable() bool
	RetryAfter() time.Duration
}

// Dispatcher persists alert events before attempting delivery. Retryable
// failures remain pending and are retried by the periodic delivery job.
type Dispatcher struct {
	cache    cache.Cache
	notifier Notifier
	policy   config.AlertRetryPolicy
	now      func() time.Time
	jitter   func(time.Duration, float64) time.Duration
	mu       sync.Mutex
	inFlight map[string]struct{}
}

// NewDispatcher creates the shared outbound-delivery dispatcher. A nil notifier
// is permitted so events can be retained while delivery is temporarily unconfigured.
func NewDispatcher(c cache.Cache, notifier Notifier, policy config.AlertRetryPolicy) *Dispatcher {
	return &Dispatcher{
		cache: c, notifier: notifier, policy: policy, now: time.Now, jitter: applyJitter,
		inFlight: make(map[string]struct{}),
	}
}

// Enqueue stores an event for delivery without overwriting an existing record.
func (d *Dispatcher) Enqueue(ctx context.Context, event Event) error {
	if d == nil || d.cache == nil {
		return errors.New("alert delivery dispatcher is not configured")
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	key := deliveryKey(event.EventID)
	if _, err := d.cache.Get(ctx, key); err == nil {
		return nil
	} else if !isCacheMiss(err) {
		return fmt.Errorf("read pending alert delivery: %w", err)
	}

	now := d.now().UTC()
	return d.set(ctx, key, DeliveryRecord{
		Event:            event,
		Status:           deliveryPending,
		NextAttemptAt:    now,
		RetryWindowStart: now,
		CreatedAt:        now,
		UpdatedAt:        now,
	})
}

// Deliver immediately attempts one alert event. A successful delivery removes
// the record; a failed delivery remains durable for retry or investigation.
func (d *Dispatcher) Deliver(ctx context.Context, eventID string) error {
	return d.deliverIfClaimed(ctx, eventID, false)
}

func (d *Dispatcher) deliverIfClaimed(ctx context.Context, eventID string, dueOnly bool) error {
	if d == nil || d.cache == nil {
		return errors.New("alert delivery dispatcher is not configured")
	}
	if !d.claim(eventID) {
		return nil
	}
	defer d.release(eventID)
	return d.deliverRecord(ctx, eventID, dueOnly)
}

func (d *Dispatcher) deliverRecord(ctx context.Context, eventID string, dueOnly bool) error {
	key := deliveryKey(eventID)
	record, found, err := d.get(ctx, key)
	if err != nil {
		return err
	}
	if !found {
		return nil
	}
	if record.Status == deliveryParked {
		return nil
	}
	now := d.now().UTC()
	if d.notifier == nil {
		if record.Status == deliveryBlocked {
			return nil
		}
		return d.block(ctx, key, record, "alert delivery is enabled but no notifier is configured")
	}
	if record.Status == deliveryBlocked {
		record.Status = deliveryPending
		record.LastError = ""
		record.NextAttemptAt = now
		record.RetryWindowStart = now
	}
	if dueOnly && now.Before(record.NextAttemptAt) {
		return nil
	}
	retryWindowStart := record.RetryWindowStart
	if retryWindowStart.IsZero() {
		retryWindowStart = record.CreatedAt
	}
	if now.Sub(retryWindowStart) >= d.policy.MaxAge || record.Attempts >= uint64(d.policy.MaxAttempts) {
		return d.park(ctx, key, record, "delivery retry limit reached")
	}

	record.Attempts++
	record.UpdatedAt = now
	if err := d.notifier.Notify(ctx, record.Event); err != nil {
		record.LastError = err.Error()
		if !isRetryable(err) {
			return d.park(ctx, key, record, record.LastError)
		}
		if record.Attempts >= uint64(d.policy.MaxAttempts) || now.Sub(retryWindowStart) >= d.policy.MaxAge {
			return d.park(ctx, key, record, record.LastError)
		}
		retryDelay := d.nextBackoff(record.Attempts, retryAfterFromError(err))
		if retryDelay >= d.policy.MaxAge-now.Sub(retryWindowStart) {
			return d.park(ctx, key, record, "next retry would exceed delivery retry window")
		}
		record.NextAttemptAt = now.Add(retryDelay)
		return d.storeFailure(ctx, key, record, fmt.Errorf("deliver alert: %w", err))
	}
	if err := d.cache.Delete(ctx, key); err != nil {
		return fmt.Errorf("remove delivered alert: %w", err)
	}
	return nil
}

// DeliverPending scans durable delivery records and attempts events that are due.
// Individual failures do not stop other alerts from being attempted.
func (d *Dispatcher) DeliverPending(ctx context.Context) error {
	if d == nil || d.cache == nil {
		return nil
	}
	values, err := d.cache.GetByPattern(ctx, deliveryKeyPrefix+"*")
	if err != nil {
		return fmt.Errorf("list pending alert deliveries: %w", err)
	}
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	var failures []error
	for _, key := range keys {
		eventID := strings.TrimPrefix(key, deliveryKeyPrefix)
		if err := d.deliverIfClaimed(ctx, eventID, true); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// claim prevents the inline reconcile path and periodic job from delivering
// the same event concurrently. It deliberately covers only in-process state;
// leader election ensures this controller has one active delivery process.
func (d *Dispatcher) claim(eventID string) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inFlight == nil {
		d.inFlight = make(map[string]struct{})
	}
	if _, exists := d.inFlight[eventID]; exists {
		return false
	}
	d.inFlight[eventID] = struct{}{}
	return true
}

func (d *Dispatcher) release(eventID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.inFlight, eventID)
}

func (d *Dispatcher) nextBackoff(attempt uint64, minimum time.Duration) time.Duration {
	backoff := d.policy.InitialBackoff
	for i := uint64(1); i < attempt && backoff < d.policy.MaxBackoff; i++ {
		backoff *= 2
		if backoff > d.policy.MaxBackoff {
			backoff = d.policy.MaxBackoff
		}
	}
	// Retry-After is a server-directed minimum. Do not reduce it with jitter.
	if minimum > backoff {
		return minimum
	}
	return d.jitter(backoff, d.policy.JitterPercent)
}

func (d *Dispatcher) park(ctx context.Context, key string, record DeliveryRecord, reason string) error {
	record.Status = deliveryParked
	record.LastError = reason
	record.NextAttemptAt = time.Time{}
	record.UpdatedAt = d.now().UTC()
	if err := d.setWithExpiration(ctx, key, record, d.policy.ParkedRetention); err != nil {
		return fmt.Errorf("park alert delivery: %w", err)
	}
	return fmt.Errorf("alert delivery parked: %s", reason)
}

// block retains an event without consuming attempts when delivery cannot be
// configured. A restart with a valid notifier resumes delivery within the
// configured parked-record retention period.
func (d *Dispatcher) block(ctx context.Context, key string, record DeliveryRecord, reason string) error {
	record.Status = deliveryBlocked
	record.LastError = reason
	record.NextAttemptAt = time.Time{}
	record.UpdatedAt = d.now().UTC()
	if err := d.setWithExpiration(ctx, key, record, d.policy.ParkedRetention); err != nil {
		return fmt.Errorf("block alert delivery: %w", err)
	}
	return fmt.Errorf("alert delivery blocked: %s", reason)
}

func applyJitter(backoff time.Duration, percent float64) time.Duration {
	if percent == 0 {
		return backoff
	}
	factor := 1 + ((rand.Float64()*2 - 1) * percent / 100)
	return time.Duration(float64(backoff) * factor)
}

func isRetryable(err error) bool {
	var retryable RetryableError
	return !errors.As(err, &retryable) || retryable.Retryable()
}

func retryAfterFromError(err error) time.Duration {
	var retryable RetryableError
	if errors.As(err, &retryable) {
		return retryable.RetryAfter()
	}
	return 0
}

func (d *Dispatcher) get(ctx context.Context, key string) (DeliveryRecord, bool, error) {
	value, err := d.cache.Get(ctx, key)
	if err != nil {
		if isCacheMiss(err) {
			return DeliveryRecord{}, false, nil
		}
		return DeliveryRecord{}, false, fmt.Errorf("read pending alert delivery: %w", err)
	}
	text, ok := value.(string)
	if !ok {
		return DeliveryRecord{}, false, errors.New("pending alert delivery has unexpected cache value type")
	}
	var record DeliveryRecord
	if err := json.Unmarshal([]byte(text), &record); err != nil {
		return DeliveryRecord{}, false, fmt.Errorf("decode pending alert delivery: %w", err)
	}
	return record, true, nil
}

func (d *Dispatcher) set(ctx context.Context, key string, record DeliveryRecord) error {
	return d.setWithExpiration(ctx, key, record, cache.NoExpiration)
}

func (d *Dispatcher) setWithExpiration(
	ctx context.Context,
	key string,
	record DeliveryRecord,
	expiration time.Duration,
) error {
	payload, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode pending alert delivery: %w", err)
	}
	if err := d.cache.Set(ctx, key, string(payload), expiration); err != nil {
		return fmt.Errorf("store pending alert delivery: %w", err)
	}
	return nil
}

func (d *Dispatcher) storeFailure(ctx context.Context, key string, record DeliveryRecord, deliveryErr error) error {
	if err := d.set(ctx, key, record); err != nil {
		return fmt.Errorf("%w; record delivery error: %v", deliveryErr, err)
	}
	return deliveryErr
}

func deliveryKey(eventID string) string {
	return deliveryKeyPrefix + eventID
}

func isCacheMiss(err error) bool {
	return errors.Is(err, redis.Nil) || strings.Contains(err.Error(), "key not found")
}
