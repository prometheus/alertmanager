// Copyright 2018 Prometheus Team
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
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/alertmanager/api/v2/models"
	"github.com/prometheus/alertmanager/config"
	"github.com/prometheus/alertmanager/dispatch"
)

type routingTestDefinition struct {
	alert             models.LabelSet
	expectedReceivers []string
	configFile        string
}

func checkResolvedReceivers(mainRoute *dispatch.Route, ls models.LabelSet, expectedReceivers []string) error {
	resolvedReceivers, err := resolveAlertReceivers(mainRoute, &ls)
	if err != nil {
		return err
	}
	if !reflect.DeepEqual(expectedReceivers, resolvedReceivers) {
		return fmt.Errorf("unexpected routing result want: `%s`, got: `%s`", strings.Join(expectedReceivers, ","), strings.Join(resolvedReceivers, ","))
	}
	return nil
}

func TestRoutingTest(t *testing.T) {
	tests := []*routingTestDefinition{
		{configFile: "testdata/conf.routing.yml", alert: models.LabelSet{"test": "1"}, expectedReceivers: []string{"test1"}},
		{configFile: "testdata/conf.routing.yml", alert: models.LabelSet{"test": "2"}, expectedReceivers: []string{"test1", "test2"}},
		{configFile: "testdata/conf.routing-reverted.yml", alert: models.LabelSet{"test": "2"}, expectedReceivers: []string{"test2", "test1"}},
		{configFile: "testdata/conf.routing.yml", alert: models.LabelSet{"test": "volovina"}, expectedReceivers: []string{"default"}},
	}

	for _, test := range tests {
		cfg, err := config.LoadFile(test.configFile)
		if err != nil {
			t.Fatalf("failed to load test configuration: %v", err)
		}
		mainRoute := dispatch.NewRoute(cfg.Route, nil)
		err = checkResolvedReceivers(mainRoute, test.alert, test.expectedReceivers)
		if err != nil {
			t.Fatalf("%v", err)
		}
		fmt.Println("  OK")
	}
}

func TestRoutingTestAt(t *testing.T) {
	cfg, err := config.LoadFile("testdata/conf.routing-time.yml")
	if err != nil {
		t.Fatalf("failed to load test configuration: %v", err)
	}
	mainRoute := dispatch.NewRoute(cfg.Route, nil)
	intervener := timeIntervalsFromConfig(cfg)

	tests := []struct {
		name          string
		at            string
		wantReceivers []string
		wantNotes     int
	}{
		{name: "weekday office hours", at: "2026-01-05T10:00:00Z", wantReceivers: []string{"db-pager", "db-office"}},
		{name: "weekday night", at: "2026-01-05T22:00:00Z", wantReceivers: []string{"db-pager"}, wantNotes: 1},
		{name: "saturday office hours", at: "2026-01-03T10:00:00Z", wantReceivers: nil, wantNotes: 2},
		{name: "friday early morning", at: "2026-01-02T08:00:00Z", wantReceivers: []string{"db-pager"}, wantNotes: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			at, err := time.Parse(time.RFC3339, test.at)
			if err != nil {
				t.Fatal(err)
			}
			ls := models.LabelSet{"team": "db"}
			got, notes, err := resolveAlertReceiversAt(mainRoute, &ls, intervener, at)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(test.wantReceivers, got) {
				t.Fatalf("unexpected receivers want: %v, got: %v", test.wantReceivers, got)
			}
			if len(notes) != test.wantNotes {
				t.Fatalf("unexpected notes want: %d, got: %v", test.wantNotes, notes)
			}
		})
	}
}

func TestRouteTreeSlugShowsAggregation(t *testing.T) {
	cfg, err := config.Load(`
receivers:
- name: default
- name: team
route:
  receiver: default
  routes:
  - matchers: [service=api]
    receiver: team
    group_by: [alertname]
`)
	if err != nil {
		t.Fatalf("failed to load test configuration: %v", err)
	}
	root := dispatch.NewRoute(cfg.Route, nil)
	if got, want := getRouteTreeSlug(root, true, true), "default-route  receiver: default  aggregation: "+root.Aggregation.ID; got != want {
		t.Fatalf("unexpected slug for the root route: got %q, want %q", got, want)
	}
	if got, want := getRouteTreeSlug(root.Routes[0], true, true), `{service="api"}  receiver: team  aggregation: `+root.Routes[0].Aggregation.ID; got != want {
		t.Fatalf("unexpected slug for the child route: got %q, want %q", got, want)
	}
}
