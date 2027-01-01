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
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/redhat-data-and-ai/usernaut/pkg/cache"
	"github.com/redhat-data-and-ai/usernaut/pkg/cache/inmemory"
	"github.com/redhat-data-and-ai/usernaut/pkg/config"
)

type recordingNotifier struct {
	events []Event
	err    error
}

func (n *recordingNotifier) Notify(_ context.Context, event Event) error {
	n.events = append(n.events, event)
	return n.err
}

func newTestEvaluator(t *testing.T, cfg config.AlertsConfig, notifier Notifier) (*Evaluator, *Dispatcher) {
	t.Helper()
	c, err := newTestCache()
	require.NoError(t, err)
	policy := config.DefaultAlertRetryPolicy()
	policy.JitterPercent = 0
	dispatcher := NewDispatcher(c, notifier, policy)
	evaluator := NewEvaluator(c, cfg, dispatcher)
	evaluator.now = func() time.Time { return time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC) }
	dispatcher.now = evaluator.now
	return evaluator, dispatcher
}

func newTestCache() (cache.Cache, error) {
	return cache.New(&cache.Config{
		Driver: cache.DriverMemory,
		InMemory: &inmemory.Config{
			DefaultExpiration: -1,
			CleanupInterval:   -1,
		},
	})
}

func membershipInput(members []string) MembershipChangeInput {
	return MembershipChangeInput{
		Group:     Group{Name: "engineering", Namespace: "usernaut", GroupName: "data-engineering"},
		Approvers: []string{"approver-b", "approver-a", "approver-a"},
		Members:   members,
	}
}

func membershipDetails(t *testing.T, event Event) MembershipChangeDetails {
	t.Helper()
	var details MembershipChangeDetails
	require.NoError(t, json.Unmarshal(event.Details, &details))
	return details
}

func TestEvaluateMembershipChange(t *testing.T) {
	tests := []struct {
		name        string
		enabled     bool
		threshold   float64
		baselineSet bool
		baseline    []string
		current     []string
		wantEvents  int
		wantAdded   int
		wantRemoved int
	}{
		{
			name:       "first successful reconciliation establishes baseline",
			enabled:    true,
			threshold:  50,
			current:    []string{"a@example.com", "b@example.com"},
			wantEvents: 0,
		},
		{
			name:        "addition at threshold creates event",
			enabled:     true,
			threshold:   50,
			baselineSet: true,
			baseline:    []string{"a@example.com", "b@example.com"},
			current:     []string{"a@example.com", "b@example.com", "c@example.com"},
			wantEvents:  1,
			wantAdded:   1,
			wantRemoved: 0,
		},
		{
			name:        "change below threshold does not create event",
			enabled:     true,
			threshold:   51,
			baselineSet: true,
			baseline:    []string{"a@example.com", "b@example.com"},
			current:     []string{"a@example.com", "b@example.com", "c@example.com"},
			wantEvents:  0,
		},
		{
			name:        "unchanged membership does not create event at zero threshold",
			enabled:     true,
			threshold:   0,
			baselineSet: true,
			baseline:    []string{"a@example.com"},
			current:     []string{"a@example.com"},
			wantEvents:  0,
		},
		{
			name:        "removal at threshold creates event",
			enabled:     true,
			threshold:   50,
			baselineSet: true,
			baseline:    []string{"a@example.com", "b@example.com"},
			current:     []string{"a@example.com"},
			wantEvents:  1,
			wantAdded:   0,
			wantRemoved: 1,
		},
		{
			name:        "disabled alerts update baseline without delivery",
			enabled:     false,
			threshold:   50,
			baselineSet: true,
			baseline:    []string{"a@example.com"},
			current:     []string{"a@example.com", "b@example.com"},
			wantEvents:  0,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			notifier := &recordingNotifier{}
			evaluator, _ := newTestEvaluator(t, config.AlertsConfig{
				Enabled: tt.enabled,
				MembershipChange: config.MembershipChangeAlertConfig{
					ThresholdPercent: tt.threshold,
				},
				Delivery: config.AlertDeliveryConfig{Enabled: true},
			}, notifier)

			if tt.baselineSet {
				require.NoError(t, evaluator.EvaluateMembershipChange(context.Background(), membershipInput(tt.baseline)))
			}
			require.NoError(t, evaluator.EvaluateMembershipChange(context.Background(), membershipInput(tt.current)))

			require.Len(t, notifier.events, tt.wantEvents)
			if tt.wantEvents == 1 {
				event := notifier.events[0]
				details := membershipDetails(t, event)
				assert.Equal(t, membershipChangeEventType, event.EventType)
				assert.Equal(t, []string{"approver-a", "approver-b"}, event.Recipients.ToApproverUIDs)
				assert.Equal(t, tt.wantAdded, details.AddedCount)
				assert.Equal(t, tt.wantRemoved, details.RemovedCount)
			}
		})
	}
}

func TestEvaluateMembershipChangeRetriesUndeliveredEvent(t *testing.T) {
	notifier := &recordingNotifier{err: errors.New("webhook unavailable")}
	evaluator, dispatcher := newTestEvaluator(t, config.AlertsConfig{
		Enabled:          true,
		MembershipChange: config.MembershipChangeAlertConfig{ThresholdPercent: 50},
		Delivery:         config.AlertDeliveryConfig{Enabled: true},
	}, notifier)

	ctx := context.Background()
	require.NoError(t, evaluator.EvaluateMembershipChange(ctx, membershipInput([]string{"a@example.com"})))
	err := evaluator.EvaluateMembershipChange(ctx, membershipInput([]string{"a@example.com", "b@example.com"}))
	require.Error(t, err)
	require.Len(t, notifier.events, 1)

	notifier.err = nil
	dispatcher.now = func() time.Time { return evaluator.now().Add(time.Minute) }
	require.NoError(t, dispatcher.DeliverPending(ctx))
	assert.Len(t, notifier.events, 2)
}

func TestDeleteMembershipBaselineMakesRecreatedGroupNew(t *testing.T) {
	notifier := &recordingNotifier{}
	evaluator, _ := newTestEvaluator(t, config.AlertsConfig{
		Enabled:          true,
		MembershipChange: config.MembershipChangeAlertConfig{ThresholdPercent: 50},
		Delivery:         config.AlertDeliveryConfig{Enabled: true},
	}, notifier)

	ctx := context.Background()
	input := membershipInput([]string{"a@example.com"})
	require.NoError(t, evaluator.EvaluateMembershipChange(ctx, input))
	require.NoError(t, evaluator.DeleteMembershipBaseline(ctx, input.Group))
	require.NoError(t, evaluator.EvaluateMembershipChange(
		ctx,
		membershipInput([]string{"a@example.com", "b@example.com"}),
	))
	assert.Empty(t, notifier.events)
}

func TestEvaluateMembershipChangeAlertsOnRepeatedTransition(t *testing.T) {
	notifier := &recordingNotifier{}
	evaluator, _ := newTestEvaluator(t, config.AlertsConfig{
		Enabled:          true,
		MembershipChange: config.MembershipChangeAlertConfig{ThresholdPercent: 0},
		Delivery:         config.AlertDeliveryConfig{Enabled: true},
	}, notifier)

	ctx := context.Background()
	require.NoError(t, evaluator.EvaluateMembershipChange(ctx, membershipInput([]string{"a@example.com"})))
	require.NoError(t, evaluator.EvaluateMembershipChange(ctx, membershipInput([]string{"b@example.com"})))
	require.NoError(t, evaluator.EvaluateMembershipChange(ctx, membershipInput([]string{"a@example.com"})))
	require.NoError(t, evaluator.EvaluateMembershipChange(ctx, membershipInput([]string{"b@example.com"})))

	require.Len(t, notifier.events, 3)
	assert.NotEqual(t, notifier.events[0].EventID, notifier.events[2].EventID)
}
