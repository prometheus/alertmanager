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

package cli

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"sort"
	"time"

	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"golang.org/x/sync/errgroup"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/config"
	"github.com/prometheus/alertmanager/config/receiver"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/template"
)

const (
	maxTestReceiversWorkers = 10
)

var ErrNoReceivers = errors.New("no receivers with configuration set")

type TestReceiversParams struct {
	Alert     *TestReceiversAlertParams
	Receivers []config.Receiver
}

type TestReceiversAlertParams struct {
	Annotations model.LabelSet `yaml:"annotations,omitempty" json:"annotations,omitempty"`
	Labels      model.LabelSet `yaml:"labels,omitempty" json:"labels,omitempty"`
}

type TestReceiversResult struct {
	Alert     *alert.Alert
	Receivers []TestReceiverResult
	NotifedAt time.Time
}

type TestReceiverResult struct {
	Name          string
	ConfigResults []TestReceiverConfigResult
}

type TestReceiverConfigResult struct {
	Name   string
	Status string
	Error  error
}

func TestReceivers(ctx context.Context, c TestReceiversParams, tmpl *template.Template) (*TestReceiversResult, error) {
	// now represents the start time of the test
	now := time.Now()
	testAlert := newTestAlert(c, now, now)

	// we must set a group key that is unique per test as some receivers use this key to deduplicate alerts
	ctx = notify.WithGroupKey(ctx, testAlert.Labels.String()+now.String())
	// we must set group labels to avoid issues with templating
	ctx = notify.WithGroupLabels(ctx, testAlert.Labels)
	// a test alert is always the first notification of its (unique) group
	ctx = notify.WithNotificationReason(ctx, notify.ReasonFirstNotification)
	ctx = notify.WithNow(ctx, now)

	logger := promslog.New(&promslog.Config{})

	// job contains all metadata required to test a receiver
	type job struct {
		Receiver    config.Receiver
		Integration *notify.Integration
	}

	// result contains the receiver that was tested and an error that is non-nil if the test failed
	type result struct {
		Receiver    config.Receiver
		Integration *notify.Integration
		Error       error
	}

	newTestReceiversResult := func(a *alert.Alert, results []result, notifiedAt time.Time) *TestReceiversResult {
		m := make(map[string]TestReceiverResult)
		for _, receiver := range c.Receivers {
			// set up the result for this receiver
			m[receiver.Name] = TestReceiverResult{
				Name:          receiver.Name,
				ConfigResults: []TestReceiverConfigResult{},
			}
		}
		// Integrations finish in any order, so sort them to keep the output
		// stable between runs.
		slices.SortStableFunc(results, func(a, b result) int {
			return cmp.Or(
				cmp.Compare(a.Integration.Name(), b.Integration.Name()),
				cmp.Compare(a.Integration.Index(), b.Integration.Index()),
			)
		})
		for _, result := range results {
			tmp := m[result.Receiver.Name]
			status := "ok"
			if result.Error != nil {
				status = "failed"
			}
			tmp.ConfigResults = append(tmp.ConfigResults, TestReceiverConfigResult{
				Name:   result.Integration.Name(),
				Status: status,
				Error:  result.Error,
			})
			m[result.Receiver.Name] = tmp
		}
		v := new(TestReceiversResult)
		v.Alert = a
		v.Receivers = make([]TestReceiverResult, 0, len(c.Receivers))
		v.NotifedAt = notifiedAt
		for _, result := range m {
			v.Receivers = append(v.Receivers, result)
		}

		// Make sure the return order is deterministic.
		sort.Slice(v.Receivers, func(i, j int) bool {
			return v.Receivers[i].Name < v.Receivers[j].Name
		})

		return v
	}

	// invalid keeps track of all invalid receiver configurations
	var invalid []result
	// jobs keeps track of all receivers that need to be sent test notifications
	var jobs []job

	for _, rcv := range c.Receivers {
		for _, integration := range receiver.BuildReceiverIntegrationResults(rcv, tmpl, logger) {
			if integration.Err != nil {
				invalid = append(invalid, result{
					Receiver:    rcv,
					Integration: &integration.Integration,
					Error:       integration.Err,
				})
			} else {
				jobs = append(jobs, job{
					Receiver:    rcv,
					Integration: &integration.Integration,
				})
			}
		}
	}

	if len(invalid)+len(jobs) == 0 {
		return nil, ErrNoReceivers
	}

	if len(jobs) == 0 {
		return newTestReceiversResult(testAlert, invalid, now), nil
	}

	numWorkers := min(maxTestReceiversWorkers, len(jobs))

	resultCh := make(chan result, len(jobs))
	jobCh := make(chan job, len(jobs))
	for _, job := range jobs {
		jobCh <- job
	}
	close(jobCh)

	g, ctx := errgroup.WithContext(ctx)
	for range numWorkers {
		g.Go(func() error {
			for job := range jobCh {
				v := result{
					Receiver:    job.Receiver,
					Integration: job.Integration,
				}
				verdict := job.Integration.Notify(notify.WithReceiverName(ctx, job.Receiver.Name), testAlert)
				if err := verdict.Err(); err != nil {
					v.Error = err
				}
				resultCh <- v
			}
			return nil
		})
	}
	g.Wait() // nolint
	close(resultCh)

	results := make([]result, 0, len(jobs))
	for next := range resultCh {
		results = append(results, next)
	}

	return newTestReceiversResult(testAlert, append(invalid, results...), now), nil
}

func newTestAlert(c TestReceiversParams, startsAt, updatedAt time.Time) *alert.Alert {
	annotations := model.LabelSet{
		"summary":          "Notification test",
		"__value_string__": "[ metric='foo' labels={instance=bar} value=10 ]",
	}
	labels := model.LabelSet{
		"alertname": "TestAlert",
		"instance":  "Alertmanager",
	}

	if c.Alert != nil {
		maps.Copy(annotations, c.Alert.Annotations)
		maps.Copy(labels, c.Alert.Labels)
	}

	// The labels must be final before the alert is constructed, as alert.New
	// computes the fingerprint from them.
	return alert.New(model.Alert{
		Labels:      labels,
		Annotations: annotations,
		StartsAt:    startsAt,
	}, updatedAt, false)
}
