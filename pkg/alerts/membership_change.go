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

// Package alerts contains generic guardrail alert evaluation and delivery.
package alerts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/redhat-data-and-ai/usernaut/pkg/cache"
	"github.com/redhat-data-and-ai/usernaut/pkg/config"
	"github.com/redhat-data-and-ai/usernaut/pkg/logger"
	"github.com/sirupsen/logrus"
)

const (
	membershipBaselineKeyPrefix = "alert:membership-baseline:"
	membershipChangeEventType   = "group.membership_change.abnormal"
)

// Notifier delivers a generic alert event.
type Notifier interface {
	Notify(ctx context.Context, event Event) error
}

// Event is the versioned envelope delivered to a notification system.
// Details contains alert-specific JSON selected by EventType.
type Event struct {
	SchemaVersion string          `json:"schema_version"`
	EventID       string          `json:"event_id"`
	Source        string          `json:"source"`
	EventType     string          `json:"event_type"`
	Severity      string          `json:"severity"`
	OccurredAt    time.Time       `json:"occurred_at"`
	Group         Group           `json:"group"`
	Recipients    Recipients      `json:"recipients"`
	Details       json.RawMessage `json:"details"`
}

// Group identifies the Group CR and its configured group name.
type Group struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	GroupName string `json:"group_name"`
}

// Recipients carries the configured LDAP UIDs.
type Recipients struct {
	ToApproverUIDs []string `json:"to_approver_uids"`
}

// MembershipChangeDetails describes the member counts that crossed the threshold.
type MembershipChangeDetails struct {
	PreviousMemberCount int     `json:"previous_member_count"`
	CurrentMemberCount  int     `json:"current_member_count"`
	AddedCount          int     `json:"added_count"`
	RemovedCount        int     `json:"removed_count"`
	AddedPercent        float64 `json:"added_percent"`
	RemovedPercent      float64 `json:"removed_percent"`
	ThresholdPercent    float64 `json:"threshold_percent"`
}

type membershipBaseline struct {
	Members   []string  `json:"members"`
	Version   uint64    `json:"version"`
	UpdatedAt time.Time `json:"updated_at"`
}

// MembershipChangeInput supplies Group data, approvers, and effective membership
// after successful backend provisioning and cache index updates.
type MembershipChangeInput struct {
	Group     Group
	Approvers []string
	Members   []string
}

// Evaluator persists membership baselines and creates abnormal-change events.
type Evaluator struct {
	cache    cache.Cache
	config   config.AlertsConfig
	delivery *Dispatcher
	now      func() time.Time
}

// NewEvaluator creates an evaluator with cache, alert configuration, and delivery dispatcher.
func NewEvaluator(c cache.Cache, cfg config.AlertsConfig, delivery *Dispatcher) *Evaluator {
	return &Evaluator{cache: c, config: cfg, delivery: delivery, now: time.Now}
}

// EvaluateMembershipChange establishes a first baseline without alerting. On
// later successful reconciliations it records an event when additions or
// removals meet the configured percentage threshold. All errors are returned
// to the caller so reconciliation can log and continue without failing.
func (e *Evaluator) EvaluateMembershipChange(ctx context.Context, input MembershipChangeInput) error {
	if e == nil || e.cache == nil {
		return nil
	}

	currentMembers := uniqueSorted(input.Members)
	baselineKey := membershipBaselineKey(input.Group)
	previous, found, err := e.getBaseline(ctx, baselineKey)
	if err != nil {
		return err
	}

	if !found {
		return e.setBaseline(ctx, baselineKey, currentMembers, 1)
	}

	added, removed := membershipDifference(previous.Members, currentMembers)
	var event *Event
	if e.config.Enabled && exceedsThreshold(
		len(previous.Members), len(added), len(removed), e.config.MembershipChange.ThresholdPercent,
	) {
		createdEvent, err := e.newEvent(input, previous, currentMembers, added, removed)
		if err != nil {
			return err
		}
		event = &createdEvent
		if e.config.Delivery.Enabled {
			if e.delivery == nil {
				logger.Logger(ctx).WithFields(logrus.Fields{
					"event_id":   createdEvent.EventID,
					"event_type": createdEvent.EventType,
					"group":      createdEvent.Group.GroupName,
				}).Warn("alert delivery is enabled but no dispatcher is configured")
			} else if err := e.delivery.Enqueue(ctx, createdEvent); err != nil {
				return err
			}
		} else {
			logger.Logger(ctx).WithFields(logrus.Fields{
				"event_id":   createdEvent.EventID,
				"event_type": createdEvent.EventType,
				"group":      createdEvent.Group.GroupName,
			}).Warn("abnormal membership change detected but alert delivery is disabled")
		}
	}

	if err := e.setBaseline(ctx, baselineKey, currentMembers, previous.Version+1); err != nil {
		return err
	}
	if event != nil && e.config.Delivery.Enabled && e.delivery != nil {
		if err := e.delivery.Deliver(ctx, event.EventID); err != nil {
			return fmt.Errorf("alert event was persisted but immediate delivery failed: %w", err)
		}
	}
	return nil
}

// DeleteMembershipBaseline removes state for a deleted Group so a later Group
// with the same namespace and name establishes a fresh baseline.
func (e *Evaluator) DeleteMembershipBaseline(ctx context.Context, group Group) error {
	if e == nil || e.cache == nil {
		return nil
	}
	if err := e.cache.Delete(ctx, membershipBaselineKey(group)); err != nil {
		return fmt.Errorf("delete membership baseline: %w", err)
	}
	return nil
}

func (e *Evaluator) newEvent(
	input MembershipChangeInput,
	previous membershipBaseline,
	current, added, removed []string,
) (Event, error) {
	previousCount := len(previous.Members)
	addedPercent, removedPercent := percentages(previousCount, len(added), len(removed))
	details, err := json.Marshal(MembershipChangeDetails{
		PreviousMemberCount: previousCount,
		CurrentMemberCount:  len(current),
		AddedCount:          len(added),
		RemovedCount:        len(removed),
		AddedPercent:        addedPercent,
		RemovedPercent:      removedPercent,
		ThresholdPercent:    e.config.MembershipChange.ThresholdPercent,
	})
	if err != nil {
		return Event{}, fmt.Errorf("encode membership-change alert details: %w", err)
	}

	return Event{
		SchemaVersion: "v1",
		EventID:       membershipEventID(input.Group, previous.Version, previous.Members, current),
		Source:        "usernaut",
		EventType:     membershipChangeEventType,
		Severity:      "warning",
		OccurredAt:    e.now().UTC(),
		Group:         input.Group,
		Recipients: Recipients{
			ToApproverUIDs: uniqueSorted(input.Approvers),
		},
		Details: details,
	}, nil
}

func (e *Evaluator) getBaseline(ctx context.Context, key string) (membershipBaseline, bool, error) {
	value, err := e.cache.Get(ctx, key)
	if err != nil {
		if isCacheMiss(err) {
			return membershipBaseline{}, false, nil
		}
		return membershipBaseline{}, false, fmt.Errorf("read membership baseline: %w", err)
	}
	text, ok := value.(string)
	if !ok {
		return membershipBaseline{}, false, errors.New("membership baseline has unexpected cache value type")
	}
	var baseline membershipBaseline
	if err := json.Unmarshal([]byte(text), &baseline); err != nil {
		return membershipBaseline{}, false, fmt.Errorf("decode membership baseline: %w", err)
	}
	return baseline, true, nil
}

func (e *Evaluator) setBaseline(ctx context.Context, key string, members []string, version uint64) error {
	payload, err := json.Marshal(membershipBaseline{
		Members: members, Version: version, UpdatedAt: e.now().UTC(),
	})
	if err != nil {
		return fmt.Errorf("encode membership baseline: %w", err)
	}
	if err := e.cache.Set(ctx, key, string(payload), cache.NoExpiration); err != nil {
		return fmt.Errorf("store membership baseline: %w", err)
	}
	return nil
}

func membershipBaselineKey(group Group) string {
	return membershipBaselineKeyPrefix + group.Namespace + ":" + group.Name
}

func membershipEventID(group Group, baselineVersion uint64, previous, current []string) string {
	source := strings.Join([]string{
		group.Namespace,
		group.Name,
		group.GroupName,
		fmt.Sprintf("%d", baselineVersion),
		strings.Join(previous, ","),
		strings.Join(current, ","),
	}, "\x00")
	sum := sha256.Sum256([]byte(source))
	return "membership-change-" + hex.EncodeToString(sum[:])
}

func membershipDifference(previous, current []string) ([]string, []string) {
	previousSet := make(map[string]struct{}, len(previous))
	for _, member := range previous {
		previousSet[member] = struct{}{}
	}
	currentSet := make(map[string]struct{}, len(current))
	for _, member := range current {
		currentSet[member] = struct{}{}
	}

	added := make([]string, 0)
	for member := range currentSet {
		if _, exists := previousSet[member]; !exists {
			added = append(added, member)
		}
	}
	removed := make([]string, 0)
	for member := range previousSet {
		if _, exists := currentSet[member]; !exists {
			removed = append(removed, member)
		}
	}
	sort.Strings(added)
	sort.Strings(removed)
	return added, removed
}

func exceedsThreshold(previousCount, addedCount, removedCount int, threshold float64) bool {
	if addedCount == 0 && removedCount == 0 {
		return false
	}
	if previousCount == 0 {
		// An increase from an empty baseline has no meaningful percentage
		// denominator. Treat it as a new baseline rather than an alert.
		return false
	}
	addedPercent, removedPercent := percentages(previousCount, addedCount, removedCount)
	return addedPercent >= threshold || removedPercent >= threshold
}

func percentages(previousCount, addedCount, removedCount int) (float64, float64) {
	if previousCount == 0 {
		return 0, 0
	}
	return float64(addedCount) / float64(previousCount) * 100,
		float64(removedCount) / float64(previousCount) * 100
}

func uniqueSorted(values []string) []string {
	set := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value != "" {
			set[value] = struct{}{}
		}
	}
	result := make([]string, 0, len(set))
	for value := range set {
		result = append(result, value)
	}
	sort.Strings(result)
	return result
}
