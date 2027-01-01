// Copyright The Prometheus Authors
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
// http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package test

import (
	"fmt"
	"testing"
	"time"

	. "github.com/prometheus/alertmanager/test/with_api_v2"
)

// TestNamedAggregationGroupsAcrossRoutes checks that alerts matched by
// different routes referencing the same named aggregation are grouped and
// notified together.
func TestNamedAggregationGroupsAcrossRoutes(t *testing.T) {
	t.Parallel()

	conf := `
aggregations:
- name: pages
  receiver: "default"
  group_by: [alertname]
  group_wait: 1s
  group_interval: 1s
  repeat_interval: 1h

route:
  receiver: "fallback"
  routes:
  - matchers: [service=api]
    aggregation: pages
  - matchers: [service=db]
    aggregation: pages

receivers:
- name: "fallback"
- name: "default"
  webhook_configs:
  - url: 'http://%s'
`

	at := NewAcceptanceTest(t, &AcceptanceOpts{
		Tolerance: 150 * time.Millisecond,
	})

	co := at.Collector("webhook")
	wh := NewWebhook(t, co)

	am := at.AlertmanagerCluster(fmt.Sprintf(conf, wh.Address()), 1)

	am.Push(At(1),
		Alert("alertname", "test", "service", "api").Active(1),
		Alert("alertname", "test", "service", "db").Active(1),
	)

	// One notification with both alerts, not one per route.
	co.Want(Between(2, 2.5),
		Alert("alertname", "test", "service", "api").Active(1),
		Alert("alertname", "test", "service", "db").Active(1),
	)

	at.Run()

	t.Log(co.Check())
}
