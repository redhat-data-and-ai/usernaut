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

package periodicjobs

import (
	"context"
	"time"

	"github.com/redhat-data-and-ai/usernaut/pkg/alerts"
)

const alertDeliveryJobName = "alert_delivery"

// AlertDeliveryJob retries durable alert notifications independently of Group
// reconciliation. It is shared by all current and future alert types.
type AlertDeliveryJob struct {
	dispatcher *alerts.Dispatcher
	interval   time.Duration
}

// NewAlertDeliveryJob creates a periodic delivery retry job.
func NewAlertDeliveryJob(dispatcher *alerts.Dispatcher, interval time.Duration) *AlertDeliveryJob {
	return &AlertDeliveryJob{dispatcher: dispatcher, interval: interval}
}

// AddToPeriodicTaskManager registers the job when alert delivery is enabled.
func (j *AlertDeliveryJob) AddToPeriodicTaskManager(mgr *PeriodicTaskManager) {
	if j != nil && j.dispatcher != nil && j.interval > 0 {
		mgr.AddTask(j)
	}
}

// GetInterval returns the retry cadence.
func (j *AlertDeliveryJob) GetInterval() time.Duration {
	return j.interval
}

// GetName returns the periodic-job identifier.
func (*AlertDeliveryJob) GetName() string {
	return alertDeliveryJobName
}

// Run retries all pending alert deliveries.
func (j *AlertDeliveryJob) Run(ctx context.Context) error {
	return j.dispatcher.DeliverPending(ctx)
}
