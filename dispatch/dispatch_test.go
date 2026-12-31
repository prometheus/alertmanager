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

package dispatch

import (
	"context"
	"fmt"
	"log/slog"
	"net/url"
	"reflect"
	"runtime"
	"sort"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/config"
	"github.com/prometheus/alertmanager/eventrecorder"
	"github.com/prometheus/alertmanager/featurecontrol"
	"github.com/prometheus/alertmanager/labelset"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/provider/mem"
	"github.com/prometheus/alertmanager/template"
	"github.com/prometheus/alertmanager/timeinterval"
)

const testMaintenanceInterval = 30 * time.Second

// newTestSlot returns the slot of a route built by hand, binding the tree to
// its aggregations first as NewRoute and NewDispatcher do.
func newTestSlot(r *Route) *slot {
	if r.Aggregation == nil {
		assignAggregations(r)
	}
	return newSlot(r)
}

func TestAggrGroup(t *testing.T) {
	lset := model.LabelSet{
		"a": "v1",
		"b": "v2",
	}
	opts := &RouteOpts{
		Receiver: "n1",
		GroupBy: map[model.LabelName]struct{}{
			"a": {},
			"b": {},
		},
		GroupWait:      1 * time.Second,
		GroupInterval:  300 * time.Millisecond,
		RepeatInterval: 1 * time.Hour,
	}
	route := &Route{
		RouteOpts: *opts,
	}

	var (
		a1 = alert.New(model.Alert{
			Labels: model.LabelSet{
				"a": "v1",
				"b": "v2",
				"c": "v3",
			},
			StartsAt: time.Now().Add(time.Minute),
			EndsAt:   time.Now().Add(time.Hour),
		}, time.Now(), false)
		a2 = alert.New(model.Alert{
			Labels: model.LabelSet{
				"a": "v1",
				"b": "v2",
				"c": "v4",
			},
			StartsAt: time.Now().Add(-time.Hour),
			EndsAt:   time.Now().Add(2 * time.Hour),
		}, time.Now(), false)
		a3 = alert.New(model.Alert{
			Labels: model.LabelSet{
				"a": "v1",
				"b": "v2",
				"c": "v5",
			},
			StartsAt: time.Now().Add(time.Minute),
			EndsAt:   time.Now().Add(5 * time.Minute),
		}, time.Now(), false)
	)

	type batch struct {
		alerts alert.AlertSlice
		now    time.Time // timer fire time, propagated via notify.WithNow
	}
	batchCh := make(chan batch)

	ntfy := func(ctx context.Context, alerts ...*alert.Alert) bool {
		// Validate that the context is properly populated.
		now, ok := notify.Now(ctx)
		if !ok {
			t.Errorf("now missing")
		}
		if _, ok := notify.GroupKey(ctx); !ok {
			t.Errorf("group key missing")
		}
		if lbls, ok := notify.GroupLabels(ctx); !ok || !reflect.DeepEqual(lbls, lset) {
			t.Errorf("wrong group labels: %q", lbls)
		}
		if rcv, ok := notify.ReceiverName(ctx); !ok || rcv != opts.Receiver {
			t.Errorf("wrong receiver: %q", rcv)
		}
		if ri, ok := notify.RepeatInterval(ctx); !ok || ri != opts.RepeatInterval {
			t.Errorf("wrong repeat interval: %q", ri)
		}

		batchCh <- batch{alerts: alerts, now: now}
		return true
	}

	removeEndsAt := func(as alert.AlertSlice) alert.AlertSlice {
		for i, a := range as {
			_ = a.NotificationHash()
			ac := a.Clone()
			ac.EndsAt = time.Time{}
			as[i] = &ac
		}
		return as
	}

	// receiveBatch waits for the next flush, asserts it didn't fire earlier than
	// minWait after `since`, and returns the timer-reported fire time. We use
	// the timer's own `now` (propagated via notify.WithNow) instead of a
	// time.Now() snapshot inside ntfy — the latter accumulates scheduler jitter
	// between the timer firing and ntfy actually running, which made the
	// assertion flake under load.
	receiveBatch := func(t *testing.T, since time.Time, minWait time.Duration, want alert.AlertSlice) time.Time {
		t.Helper()
		select {
		case <-time.After(2 * minWait):
			t.Fatalf("expected new batch after %v but received none", minWait)
		case b := <-batchCh:
			if got := b.now.Sub(since); got < minWait {
				t.Fatalf("received batch too early after %v (want >= %v)", got, minWait)
			}
			sort.Sort(b.alerts)
			if !reflect.DeepEqual(b.alerts, want) {
				t.Fatalf("expected alerts %v but got %v", want, b.alerts)
			}
			return b.now
		}
		return time.Time{}
	}

	// Test regular situation where we wait for group_wait to send out alerts.
	createdAt := time.Now()
	ag := newAggrGroup(context.Background(), labelset.FromModel(lset), newTestSlot(route), nil, eventrecorder.NopRecorder(), promslog.NewNopLogger(), nil)
	go ag.run(ntfy)

	ctx := context.Background()
	ag.insert(ctx, a1)

	last := receiveBatch(t, createdAt, opts.GroupWait, removeEndsAt(alert.AlertSlice{a1}))

	for range 3 {
		// New alert should come in after group interval.
		ag.insert(ctx, a3)
		last = receiveBatch(t, last, opts.GroupInterval, removeEndsAt(alert.AlertSlice{a1, a3}))
	}

	ag.stop()

	// Finally, set all alerts to be resolved. After successful notify the aggregation group
	// should empty itself.
	createdAt = time.Now()
	ag = newAggrGroup(context.Background(), labelset.FromModel(lset), newTestSlot(route), nil, eventrecorder.NopRecorder(), promslog.NewNopLogger(), nil)
	go ag.run(ntfy)

	ag.insert(ctx, a1)
	ag.insert(ctx, a2)

	last = receiveBatch(t, createdAt, opts.GroupWait, removeEndsAt(alert.AlertSlice{a1, a2}))

	for range 3 {
		// New alert should come in after group interval.
		ag.insert(ctx, a3)
		last = receiveBatch(t, last, opts.GroupInterval, removeEndsAt(alert.AlertSlice{a1, a2, a3}))
	}

	// Resolve an alert, and it should be removed after the next batch was sent.
	a1r := *a1
	a1r.EndsAt = time.Now()
	ag.insert(ctx, &a1r)
	last = receiveBatch(t, last, opts.GroupInterval, append(alert.AlertSlice{&a1r}, removeEndsAt(alert.AlertSlice{a2, a3})...))

	// Resolve all remaining alerts, they should be removed after the next batch was sent.
	// Do not add a1r as it should have been deleted following the previous batch.
	a2r, a3r := *a2, *a3
	resolved := alert.AlertSlice{&a2r, &a3r}
	for _, a := range resolved {
		a.EndsAt = time.Now()
		ag.insert(ctx, a)
	}
	receiveBatch(t, last, opts.GroupInterval, resolved)
	// ntfy unblocks before flush() finishes deleting resolved alerts, so poll.
	require.Eventually(t, ag.empty, time.Second, 10*time.Millisecond,
		"Expected aggregation group to be empty after resolving alerts: %v", ag)

	ag.stop()
}

func TestGroupLabels(t *testing.T) {
	a := alert.New(model.Alert{
		Labels: model.LabelSet{
			"a": "v1",
			"b": "v2",
			"c": "v3",
		},
	}, time.Time{}, false)

	route := &Route{
		RouteOpts: RouteOpts{
			GroupBy: map[model.LabelName]struct{}{
				"a": {},
				"b": {},
			},
			GroupByAll: false,
		},
	}

	expLs := model.LabelSet{
		"a": "v1",
		"b": "v2",
	}

	s := newTestSlot(route)
	ls := getGroupLabels(a, s, s.groupFingerprint(a))

	if !reflect.DeepEqual(ls.LabelSet, expLs) {
		t.Fatalf("expected labels are %v, but got %v", expLs, ls)
	}
	require.Equal(t, expLs.Fingerprint(), ls.Fingerprint())
}

func TestGroupByAllLabels(t *testing.T) {
	a := alert.New(model.Alert{
		Labels: model.LabelSet{
			"a": "v1",
			"b": "v2",
			"c": "v3",
		},
	}, time.Time{}, false)

	route := &Route{
		RouteOpts: RouteOpts{
			GroupBy:    map[model.LabelName]struct{}{},
			GroupByAll: true,
		},
	}

	expLs := model.LabelSet{
		"a": "v1",
		"b": "v2",
		"c": "v3",
	}

	s := newTestSlot(route)
	ls := getGroupLabels(a, s, s.groupFingerprint(a))

	if !reflect.DeepEqual(ls.LabelSet, expLs) {
		t.Fatalf("expected labels are %v, but got %v", expLs, ls)
	}
	require.Equal(t, expLs.Fingerprint(), ls.Fingerprint())
}

func TestGroups(t *testing.T) {
	synctest.Test(t, testGroups)
}

func TestGroupsMutedBy(t *testing.T) {
	synctest.Test(t, testGroupsMutedBy)
}

// testGroupsMutedBy checks that Groups computes the muting time intervals
// from the current time and the route's time intervals, without the
// notification pipeline having to run, and that it reports the active and
// the mute time intervals that mute a group separately.
func testGroupsMutedBy(t *testing.T) {
	// group_interval is long enough that no flush happens after the initial
	// one, so the changes in MutedBy below are purely query-time.
	confData := `receivers:
- name: 'prod'

route:
  group_by: ['alertname']
  group_wait: 10ms
  group_interval: 10000h
  receiver: 'prod'
  routes:
  - matchers: ['team=mute']
    mute_time_intervals: ['weekends']
  - matchers: ['team=active']
    active_time_intervals: ['weekdays']
  - matchers: ['team=both']
    active_time_intervals: ['weekdays']
    mute_time_intervals: ['weekends']
  - matchers: ['team=overlap']
    active_time_intervals: ['weekdays', 'weekends']
    mute_time_intervals: ['weekends']
  - matchers: ['team=none']

time_intervals:
- name: weekends
  time_intervals:
  - weekdays: ['saturday', 'sunday']
- name: weekdays
  time_intervals:
  - weekdays: ['monday:friday']`
	conf, err := config.Load(confData)
	require.NoError(t, err)

	timeIntervals := make(map[string][]timeinterval.TimeInterval, len(conf.TimeIntervals))
	for _, ti := range conf.TimeIntervals {
		timeIntervals[ti.Name] = ti.TimeIntervals
	}

	logger := promslog.NewNopLogger()
	route := NewRoute(conf.Route, nil)
	reg := prometheus.NewRegistry()
	alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
	require.NoError(t, err)
	defer alerts.Close()

	timeout := func(d time.Duration) time.Duration { return time.Duration(0) }
	recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
	dispatcher := NewDispatcher(alerts, route, recorder, timeinterval.NewIntervener(timeIntervals), timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), NewDispatcherMetrics(false, reg, nil), nil)
	dispatcher.Start(time.Now())
	defer dispatcher.Stop()

	// The synctest clock starts on Saturday 2000-01-01 00:00 UTC. Time
	// intervals are evaluated in UTC unless they set a location.
	require.Equal(t, time.Saturday, time.Now().UTC().Weekday())

	teams := []string{"mute", "active", "both", "overlap", "none"}
	inputAlerts := make([]*alert.Alert, 0, len(teams))
	for _, team := range teams {
		inputAlerts = append(inputAlerts, newAlert(model.LabelSet{"alertname": "Foo", "team": model.LabelValue(team)}))
	}
	require.NoError(t, alerts.Put(context.Background(), inputAlerts...))

	// Let the groups be created and flushed once.
	time.Sleep(50 * time.Millisecond)
	synctest.Wait()
	require.Len(t, recorder.Alerts(), len(teams))

	type kinds struct {
		active, mute []string
	}
	mutedBy := func(t *testing.T) map[string]kinds {
		t.Helper()
		alertGroups, _, err := dispatcher.Groups(
			func(*Route) bool { return true },
			func(*alert.Alert, time.Time) (alert.AlertStatus, bool) { return alert.AlertStatus{}, true },
		)
		require.NoError(t, err)
		require.Len(t, alertGroups, len(teams))
		res := make(map[string]kinds, len(alertGroups))
		for _, ag := range alertGroups {
			// Groups are keyed by alertname only, so tell them apart by
			// the team label of their single alert.
			require.Len(t, ag.Alerts, 1)
			res[string(ag.Alerts[0].Labels["team"])] = kinds{ag.MutedByActiveTimeIntervals, ag.MutedByMuteTimeIntervals}
		}
		return res
	}

	// Saturday: inside weekends, outside weekdays. The route with both kinds
	// of time intervals reports both, even though the pipeline would stop at
	// the TimeActiveStage. The overlapping route is active because one active
	// interval matches, but is still muted by weekends.
	require.Equal(t, map[string]kinds{
		"mute":    {mute: []string{"weekends"}},
		"active":  {active: []string{"weekdays"}},
		"both":    {active: []string{"weekdays"}, mute: []string{"weekends"}},
		"overlap": {mute: []string{"weekends"}},
		"none":    {},
	}, mutedBy(t))

	// Cross into Monday. Nothing is flushed, but the groups are not muted
	// anymore.
	time.Sleep(48 * time.Hour)
	synctest.Wait()
	require.Equal(t, time.Monday, time.Now().UTC().Weekday())
	require.Len(t, recorder.Alerts(), len(teams))
	require.Equal(t, map[string]kinds{
		"mute":    {},
		"active":  {},
		"both":    {},
		"overlap": {},
		"none":    {},
	}, mutedBy(t))

	// And back into the weekend.
	time.Sleep(5 * 24 * time.Hour)
	synctest.Wait()
	require.Equal(t, time.Saturday, time.Now().UTC().Weekday())
	require.Len(t, recorder.Alerts(), len(teams))
	require.Equal(t, map[string]kinds{
		"mute":    {mute: []string{"weekends"}},
		"active":  {active: []string{"weekdays"}},
		"both":    {active: []string{"weekdays"}, mute: []string{"weekends"}},
		"overlap": {mute: []string{"weekends"}},
		"none":    {},
	}, mutedBy(t))
}

func TestAlertGroupMutedBy(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name         string
		active, mute []string
		want         []string
	}{
		{name: "neither"},
		{name: "active only", active: []string{"weekdays"}, want: []string{"weekdays"}},
		{name: "mute only", mute: []string{"weekends"}, want: []string{"weekends"}},
		{name: "both", active: []string{"weekdays"}, mute: []string{"weekends", "holidays"}, want: []string{"weekdays", "weekends", "holidays"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// Give the active names spare capacity, like a route's slice may
			// have, to check that the result does not append into it.
			active := tc.active
			if len(active) > 0 {
				active = append(make([]string, 0, len(active)+8), active...)
			}
			ag := &AlertGroup{MutedByActiveTimeIntervals: active, MutedByMuteTimeIntervals: tc.mute}
			require.Equal(t, tc.want, ag.MutedBy())
			if len(active) > 0 {
				require.Empty(t, active[len(active):cap(active)][0])
			}
		})
	}
}

func testGroups(t *testing.T) {
	confData := `receivers:
- name: 'kafka'
- name: 'prod'
- name: 'testing'

route:
  group_by: ['alertname']
  group_wait: 10ms
  group_interval: 10ms
  receiver: 'prod'
  routes:
  - match:
      env: 'testing'
    receiver: 'testing'
    group_by: ['alertname', 'service']
  - match:
      env: 'prod'
    receiver: 'prod'
    group_by: ['alertname', 'service', 'cluster']
    continue: true
  - match:
      kafka: 'yes'
    receiver: 'kafka'
    group_by: ['alertname', 'service', 'cluster']`
	conf, err := config.Load(confData)
	if err != nil {
		t.Fatal(err)
	}

	logger := promslog.NewNopLogger()
	route := NewRoute(conf.Route, nil)
	// The aggregation of a group is the one of the route that created it.
	aggregationIDs := map[string]string{}
	route.Walk(func(r *Route) { aggregationIDs[r.ID()] = r.Aggregation.ID })
	reg := prometheus.NewRegistry()
	alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer alerts.Close()

	timeout := func(d time.Duration) time.Duration { return time.Duration(0) }
	recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
	dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), NewDispatcherMetrics(false, reg, nil), nil)
	dispatcher.Start(time.Now())
	defer dispatcher.Stop()

	// Create alerts. the dispatcher will automatically create the groups.
	inputAlerts := []*alert.Alert{
		// Matches the parent route.
		newAlert(model.LabelSet{"alertname": "OtherAlert", "cluster": "cc", "service": "dd"}),
		// Matches the first sub-route.
		newAlert(model.LabelSet{"env": "testing", "alertname": "TestingAlert", "service": "api", "instance": "inst1"}),
		// Matches the second sub-route.
		newAlert(model.LabelSet{"env": "prod", "alertname": "HighErrorRate", "cluster": "aa", "service": "api", "instance": "inst1"}),
		newAlert(model.LabelSet{"env": "prod", "alertname": "HighErrorRate", "cluster": "aa", "service": "api", "instance": "inst2"}),
		// Matches the second sub-route.
		newAlert(model.LabelSet{"env": "prod", "alertname": "HighErrorRate", "cluster": "bb", "service": "api", "instance": "inst1"}),
		// Matches the second and third sub-route.
		newAlert(model.LabelSet{"env": "prod", "alertname": "HighLatency", "cluster": "bb", "service": "db", "kafka": "yes", "instance": "inst3"}),
	}
	alerts.Put(context.Background(), inputAlerts...)

	// Let alerts get processed: the routes use a 10ms group_wait and time is
	// virtual inside the bubble, so this returns as soon as the groups flushed.
	time.Sleep(50 * time.Millisecond)
	synctest.Wait()
	require.Len(t, recorder.Alerts(), 7)

	alertGroups, receivers, _ := dispatcher.Groups(
		func(*Route) bool {
			return true
		}, func(*alert.Alert, time.Time) (alert.AlertStatus, bool) {
			return alert.AlertStatus{}, true
		},
	)

	// Each group should have pre-computed AlertStatuses. Verify and then
	// nil them out so the struct comparison below works. The routes in this
	// test define no labels, so RouteLabels is an empty set; nil it out too.
	for _, ag := range alertGroups {
		require.NotNil(t, ag.AlertStatuses)
		ag.AlertStatuses = nil
		require.Empty(t, ag.RouteLabels)
		ag.RouteLabels = nil
	}

	require.Equal(t, AlertGroups{
		&AlertGroup{
			Alerts: []*alert.Alert{inputAlerts[0]},
			Labels: model.LabelSet{
				"alertname": "OtherAlert",
			},
			Receiver:      "prod",
			GroupKey:      "{}:{alertname=\"OtherAlert\"}",
			AggregationID: aggregationIDs["{}"],
		},
		&AlertGroup{
			Alerts: []*alert.Alert{inputAlerts[1]},
			Labels: model.LabelSet{
				"alertname": "TestingAlert",
				"service":   "api",
			},
			Receiver:      "testing",
			GroupKey:      "{}/{env=\"testing\"}:{alertname=\"TestingAlert\", service=\"api\"}",
			AggregationID: aggregationIDs["{}/{env=\"testing\"}/0"],
		},
		&AlertGroup{
			Alerts: []*alert.Alert{inputAlerts[2], inputAlerts[3]},
			Labels: model.LabelSet{
				"alertname": "HighErrorRate",
				"service":   "api",
				"cluster":   "aa",
			},
			Receiver:      "prod",
			GroupKey:      "{}/{env=\"prod\"}:{alertname=\"HighErrorRate\", cluster=\"aa\", service=\"api\"}",
			AggregationID: aggregationIDs["{}/{env=\"prod\"}/1"],
		},
		&AlertGroup{
			Alerts: []*alert.Alert{inputAlerts[4]},
			Labels: model.LabelSet{
				"alertname": "HighErrorRate",
				"service":   "api",
				"cluster":   "bb",
			},
			Receiver:      "prod",
			GroupKey:      "{}/{env=\"prod\"}:{alertname=\"HighErrorRate\", cluster=\"bb\", service=\"api\"}",
			AggregationID: aggregationIDs["{}/{env=\"prod\"}/1"],
		},
		&AlertGroup{
			Alerts: []*alert.Alert{inputAlerts[5]},
			Labels: model.LabelSet{
				"alertname": "HighLatency",
				"service":   "db",
				"cluster":   "bb",
			},
			Receiver:      "kafka",
			GroupKey:      "{}/{kafka=\"yes\"}:{alertname=\"HighLatency\", cluster=\"bb\", service=\"db\"}",
			AggregationID: aggregationIDs["{}/{kafka=\"yes\"}/2"],
		},
		&AlertGroup{
			Alerts: []*alert.Alert{inputAlerts[5]},
			Labels: model.LabelSet{
				"alertname": "HighLatency",
				"service":   "db",
				"cluster":   "bb",
			},
			Receiver:      "prod",
			GroupKey:      "{}/{env=\"prod\"}:{alertname=\"HighLatency\", cluster=\"bb\", service=\"db\"}",
			AggregationID: aggregationIDs["{}/{env=\"prod\"}/1"],
		},
	}, alertGroups)
	require.Equal(t, map[model.Fingerprint][]string{
		inputAlerts[0].Fingerprint(): {"prod"},
		inputAlerts[1].Fingerprint(): {"testing"},
		inputAlerts[2].Fingerprint(): {"prod"},
		inputAlerts[3].Fingerprint(): {"prod"},
		inputAlerts[4].Fingerprint(): {"prod"},
		inputAlerts[5].Fingerprint(): {"kafka", "prod"},
	}, receivers)
}

// TestIdenticalRoutesShareGroups checks that routes with the same key and
// equal options feed one slot: an alert matched by both is grouped once.
func TestIdenticalRoutesShareGroups(t *testing.T) {
	confData := `receivers:
- name: 'default'
- name: 'team'

route:
  group_by: ['alertname']
  group_wait: 10ms
  group_interval: 10ms
  receiver: 'default'
  routes:
  - matchers: [service=api]
    receiver: 'team'
    continue: true
  - matchers: [service=api]
    receiver: 'team'`
	conf, err := config.Load(confData)
	require.NoError(t, err)

	logger := promslog.NewNopLogger()
	route := NewRoute(conf.Route, nil)
	reg := prometheus.NewRegistry()
	alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
	require.NoError(t, err)
	defer alerts.Close()

	timeout := func(d time.Duration) time.Duration { return time.Duration(0) }
	recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
	dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), NewDispatcherMetrics(false, reg, nil), nil)
	require.Len(t, route.Aggregations(), 2)
	require.Same(t, route.Routes[0].Aggregation, route.Routes[1].Aggregation)
	require.Len(t, dispatcher.slots, 2)
	require.Same(t, route.Routes[0].slot, route.Routes[1].slot)
	dispatcher.Start(time.Now())
	defer dispatcher.Stop()

	a := newAlert(model.LabelSet{"alertname": "HighErrorRate", "service": "api"})
	require.NoError(t, alerts.Put(context.Background(), a))
	require.Eventually(t, func() bool { return len(recorder.Alerts()) == 1 }, 5*time.Second, 10*time.Millisecond)

	// Both routes matched the alert, but it was grouped once.
	require.Equal(t, int32(1), dispatcher.aggrGroupsNum.Load())
	el, ok := route.Routes[0].slot.groups.Load(model.LabelSet{"alertname": "HighErrorRate"}.Fingerprint())
	require.True(t, ok)
	require.Equal(t, uint64(1), el.(*aggrGroup).routeLabelsGen.Load(), "the alert must be inserted once, not once per route")
	groups, receivers, err := dispatcher.Groups(
		func(*Route) bool { return true },
		func(*alert.Alert, time.Time) (alert.AlertStatus, bool) { return alert.AlertStatus{}, true },
	)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, "team", groups[0].Receiver)
	require.Equal(t, route.Routes[0].Aggregation.ID, groups[0].AggregationID)
	require.Equal(t, []string{"team"}, receivers[a.Fingerprint()])

	// Filtering by either route finds the shared group.
	for _, r := range route.Routes {
		groups, _, err := dispatcher.Groups(
			func(m *Route) bool { return m == r },
			func(*alert.Alert, time.Time) (alert.AlertStatus, bool) { return alert.AlertStatus{}, true },
		)
		require.NoError(t, err)
		require.Len(t, groups, 1)
	}
}

// TestAssignSlots checks that routes share a slot iff they have the same key
// and equal options.
func TestAssignSlots(t *testing.T) {
	confData := `receivers:
- name: 'default'
- name: 'team'
- name: 'other'

time_intervals:
- name: nights
  time_intervals: [{times: [{start_time: '00:00', end_time: '06:00'}]}]
- name: weekends
  time_intervals: [{weekdays: ['saturday', 'sunday']}]

route:
  group_by: ['alertname']
  receiver: 'default'
  routes:
  - matchers: [service=api]
    receiver: 'team'
    mute_time_intervals: [nights, weekends]
    continue: true
  - matchers: [service=api]
    receiver: 'team'
    mute_time_intervals: [weekends, nights]
    continue: true
  - matchers: [service=api]
    receiver: 'team'
    group_wait: 1m
    continue: true
  - matchers: [service=api]
    receiver: 'other'
    continue: true
  - matchers: [service=api]
    receiver: 'team'
    group_by: ['alertname', 'instance']
    continue: true
  - matchers: [service=api]
    receiver: 'team'
    mute_time_intervals: [nights, weekends]
    routes:
    - matchers: [service=api]
      receiver: 'team'
      mute_time_intervals: [nights, weekends]`
	conf, err := config.Load(confData)
	require.NoError(t, err)
	route := NewRoute(conf.Route, nil)
	d := &Dispatcher{route: route}
	d.assignSlots()

	var slots []*slot
	route.Walk(func(r *Route) { slots = append(slots, r.slot) })
	root, same, sameOrder, wait, other, groupBy, parent, child := slots[0], slots[1], slots[2], slots[3], slots[4], slots[5], slots[6], slots[7]

	require.Same(t, same, sameOrder, "the order of the time intervals does not matter")
	require.Same(t, same, parent, "the same options under the same key share a slot")
	for _, s := range []*slot{root, wait, other, groupBy, child} {
		require.NotSame(t, same, s)
	}
	require.NotSame(t, child, parent, "the child has a different key")
	require.Len(t, d.slots, 6)
	require.Equal(t, []*Route{route.Routes[0], route.Routes[1], route.Routes[5]}, same.routes)
	require.Equal(t, "team", same.opts.Receiver)
	require.Same(t, route.Routes[0].Aggregation, same.aggregation)
}

// TestMatchSlots checks that the dispatcher groups an alert once per matched
// slot, and that a route is still matched when another route of its slot is
// shadowed by a sibling: the deduplication must happen on the matches, not by
// picking one route per slot up front.
func TestMatchSlots(t *testing.T) {
	confData := `receivers:
- name: 'default'
- name: 'team'
- name: 'shadow'

route:
  group_by: ['alertname']
  receiver: 'default'
  routes:
  - matchers: [env=prod]
    continue: true
    routes:
    - matchers: [service=api]
      receiver: 'shadow'
    - matchers: [service=api]
      receiver: 'team'
  - matchers: [env=prod]
    routes:
    - matchers: [service=api]
      receiver: 'team'`
	conf, err := config.Load(confData)
	require.NoError(t, err)
	route := NewRoute(conf.Route, nil)
	d := &Dispatcher{route: route}
	d.assignSlots()

	shadow, team, twin := route.Routes[0].Routes[0], route.Routes[0].Routes[1], route.Routes[1].Routes[0]
	require.Same(t, team.slot, twin.slot)
	require.NotSame(t, shadow.slot, team.slot)

	slotsFor := func(lset model.LabelSet) []*slot {
		var slots []*slot
		d.matchSlots(lset, func(s *slot) { slots = append(slots, s) })
		return slots
	}
	// The first team route is shadowed by its sibling, the second one is not:
	// the alert is grouped in both slots, once each.
	require.Equal(t, []*slot{shadow.slot, twin.slot}, slotsFor(model.LabelSet{"env": "prod", "service": "api"}))
	// Nothing below the parents matches, so they are matched themselves. They
	// have the same key and inherit the same options, so they share a slot and
	// the alert is grouped once.
	require.Same(t, route.Routes[0].slot, route.Routes[1].slot)
	require.Equal(t, []*slot{route.Routes[0].slot}, slotsFor(model.LabelSet{"env": "prod"}))
	require.Equal(t, []*slot{route.slot}, slotsFor(model.LabelSet{"service": "api"}))
}

// TestNamedAggregationGroupsAcrossRoutes checks that routes referencing the
// same named aggregation share their groups: alerts matched by different
// routes with the same group labels land in one group.
func TestNamedAggregationGroupsAcrossRoutes(t *testing.T) {
	confData := `receivers:
- name: 'default'
- name: 'team'

aggregations:
- name: pages
  receiver: team
  group_by: [alertname]
  group_wait: 10ms
  group_interval: 10ms

route:
  receiver: 'default'
  routes:
  - matchers: [service=api]
    aggregation: pages
  - matchers: [service=db]
    aggregation: pages`
	conf, err := config.Load(confData)
	require.NoError(t, err)

	logger := promslog.NewNopLogger()
	route := NewRoute(conf.Route, conf.Aggregations)
	reg := prometheus.NewRegistry()
	alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
	require.NoError(t, err)
	defer alerts.Close()

	timeout := func(d time.Duration) time.Duration { return time.Duration(0) }
	recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
	dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), NewDispatcherMetrics(false, reg, nil), nil)
	dispatcher.Start(time.Now())
	defer dispatcher.Stop()

	api := newAlert(model.LabelSet{"alertname": "HighErrorRate", "service": "api"})
	db := newAlert(model.LabelSet{"alertname": "HighErrorRate", "service": "db"})
	require.NoError(t, alerts.Put(context.Background(), api, db))
	require.Eventually(t, func() bool { return len(recorder.Alerts()) == 2 }, 5*time.Second, 10*time.Millisecond)

	require.Equal(t, int32(1), dispatcher.aggrGroupsNum.Load())
	groups, receivers, err := dispatcher.Groups(
		func(*Route) bool { return true },
		func(*alert.Alert, time.Time) (alert.AlertStatus, bool) { return alert.AlertStatus{}, true },
	)
	require.NoError(t, err)
	require.Len(t, groups, 1)
	require.Equal(t, "pages", groups[0].AggregationID)
	require.Equal(t, `pages:{alertname="HighErrorRate"}`, groups[0].GroupKey)
	require.Len(t, groups[0].Alerts, 2)
	require.Equal(t, "team", groups[0].Receiver)
	require.Equal(t, []string{"team"}, receivers[api.Fingerprint()])
	require.Equal(t, []string{"team"}, receivers[db.Fingerprint()])
}

func TestGroupsWithLimits(t *testing.T) {
	synctest.Test(t, testGroupsWithLimits)
}

func testGroupsWithLimits(t *testing.T) {
	confData := `receivers:
- name: 'kafka'
- name: 'prod'
- name: 'testing'

route:
  group_by: ['alertname']
  group_wait: 10ms
  group_interval: 10ms
  receiver: 'prod'
  routes:
  - match:
      env: 'testing'
    receiver: 'testing'
    group_by: ['alertname', 'service']
  - match:
      env: 'prod'
    receiver: 'prod'
    group_by: ['alertname', 'service', 'cluster']
    continue: true
  - match:
      kafka: 'yes'
    receiver: 'kafka'
    group_by: ['alertname', 'service', 'cluster']`
	conf, err := config.Load(confData)
	if err != nil {
		t.Fatal(err)
	}

	logger := promslog.NewNopLogger()
	route := NewRoute(conf.Route, nil)
	reg := prometheus.NewRegistry()
	alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer alerts.Close()

	timeout := func(d time.Duration) time.Duration { return time.Duration(0) }
	recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
	lim := limits{groups: 6}
	m := NewDispatcherMetrics(true, reg, nil)
	dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, lim, logger, eventrecorder.NopRecorder(), m, nil)
	dispatcher.Start(time.Now())
	defer dispatcher.Stop()

	// Create alerts. the dispatcher will automatically create the groups.
	inputAlerts := []*alert.Alert{
		// Matches the parent route.
		newAlert(model.LabelSet{"alertname": "OtherAlert", "cluster": "cc", "service": "dd"}),
		// Matches the first sub-route.
		newAlert(model.LabelSet{"env": "testing", "alertname": "TestingAlert", "service": "api", "instance": "inst1"}),
		// Matches the second sub-route.
		newAlert(model.LabelSet{"env": "prod", "alertname": "HighErrorRate", "cluster": "aa", "service": "api", "instance": "inst1"}),
		newAlert(model.LabelSet{"env": "prod", "alertname": "HighErrorRate", "cluster": "aa", "service": "api", "instance": "inst2"}),
		// Matches the second sub-route.
		newAlert(model.LabelSet{"env": "prod", "alertname": "HighErrorRate", "cluster": "bb", "service": "api", "instance": "inst1"}),
		// Matches the second and third sub-route.
		newAlert(model.LabelSet{"env": "prod", "alertname": "HighLatency", "cluster": "bb", "service": "db", "kafka": "yes", "instance": "inst3"}),
	}
	err = alerts.Put(context.Background(), inputAlerts...)
	if err != nil {
		t.Fatal(err)
	}

	// Let alerts get processed: the routes use a 10ms group_wait and time is
	// virtual inside the bubble, so this returns as soon as the groups flushed.
	time.Sleep(50 * time.Millisecond)
	synctest.Wait()
	require.Len(t, recorder.Alerts(), 7)

	routeFilter := func(*Route) bool { return true }
	alertFilter := func(*alert.Alert, time.Time) (alert.AlertStatus, bool) { return alert.AlertStatus{}, true }

	alertGroups, _, _ := dispatcher.Groups(routeFilter, alertFilter)
	require.Len(t, alertGroups, 6)

	require.Equal(t, 0.0, testutil.ToFloat64(m.aggrGroupLimitReached))

	// Try to store new alert. This time, we will hit limit for number of groups.
	err = alerts.Put(context.Background(), newAlert(model.LabelSet{"env": "prod", "alertname": "NewAlert", "cluster": "new-cluster", "service": "db"}))
	if err != nil {
		t.Fatal(err)
	}

	// Let alert get processed.
	time.Sleep(50 * time.Millisecond)
	synctest.Wait()
	require.Equal(t, 1.0, testutil.ToFloat64(m.aggrGroupLimitReached))

	// Verify there are still only 6 groups.
	alertGroups, _, _ = dispatcher.Groups(routeFilter, alertFilter)
	require.Len(t, alertGroups, 6)
}

type recordStage struct {
	mtx    sync.RWMutex
	alerts map[string]map[model.Fingerprint]*alert.Alert
}

func (r *recordStage) Alerts() []*alert.Alert {
	r.mtx.RLock()
	defer r.mtx.RUnlock()
	alerts := make([]*alert.Alert, 0)
	for k := range r.alerts {
		for _, a := range r.alerts[k] {
			alerts = append(alerts, a)
		}
	}
	return alerts
}

func (r *recordStage) Exec(ctx context.Context, l *slog.Logger, alerts ...*alert.Alert) (context.Context, []*alert.Alert, error) {
	r.mtx.Lock()
	defer r.mtx.Unlock()
	gk, ok := notify.GroupKey(ctx)
	if !ok {
		panic("GroupKey not present!")
	}
	if _, ok := r.alerts[gk]; !ok {
		r.alerts[gk] = make(map[model.Fingerprint]*alert.Alert)
	}
	for _, a := range alerts {
		r.alerts[gk][a.Fingerprint()] = a
	}
	return ctx, nil, nil
}

// TestGroupsRecordsFilterStatus checks the Groups contract with its
// AlertFilter: the filter is called exactly once per alert per group, the
// status it returns is recorded per group under the alert's fingerprint, and
// alerts it rejects are left out together with their status.
func TestGroupsRecordsFilterStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		confData := `receivers:
- name: 'prod'

route:
  group_by: ['alertname']
  group_wait: 10ms
  group_interval: 10ms
  receiver: 'prod'`
		conf, err := config.Load(confData)
		require.NoError(t, err)

		logger := promslog.NewNopLogger()
		route := NewRoute(conf.Route, nil)
		reg := prometheus.NewRegistry()
		alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
		require.NoError(t, err)
		defer alerts.Close()

		timeout := func(d time.Duration) time.Duration { return 0 }
		recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
		dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), NewDispatcherMetrics(false, reg, nil), nil)
		dispatcher.Start(time.Now())
		defer dispatcher.Stop()

		// Two groups of two alerts; "Rejected" is dropped by the filter.
		inputAlerts := []*alert.Alert{
			newAlert(model.LabelSet{"alertname": "A", "instance": "1"}),
			newAlert(model.LabelSet{"alertname": "A", "instance": "2"}),
			newAlert(model.LabelSet{"alertname": "B", "instance": "1"}),
			newAlert(model.LabelSet{"alertname": "B", "instance": "2"}),
			newAlert(model.LabelSet{"alertname": "Rejected"}),
		}
		require.NoError(t, alerts.Put(context.Background(), inputAlerts...))
		time.Sleep(50 * time.Millisecond)
		synctest.Wait()
		require.Len(t, recorder.Alerts(), 5)

		// Every call reports a distinct silence ID so the recorded statuses can
		// be traced back to individual filter calls.
		calls := 0
		filter := func(a *alert.Alert, _ time.Time) (alert.AlertStatus, bool) {
			calls++
			if a.Labels["alertname"] == "Rejected" {
				return alert.AlertStatus{}, false
			}
			return alert.AlertStatus{State: alert.AlertStateSuppressed, SilencedBy: []string{fmt.Sprintf("sil-%d", calls)}}, true
		}
		groups, _, err := dispatcher.Groups(func(*Route) bool { return true }, filter)
		require.NoError(t, err)

		require.Equal(t, 5, calls, "filter must run once per alert per group")
		require.Len(t, groups, 2, "the rejected alert's group must be left out")

		var recorded []string
		for _, g := range groups {
			require.Len(t, g.Alerts, 2)
			require.Len(t, g.AlertStatuses, 2)
			for _, a := range g.Alerts {
				status, ok := g.AlertStatuses[a.Fingerprint()]
				require.True(t, ok, "every returned alert has a recorded status")
				require.Equal(t, alert.AlertStateSuppressed, status.State)
				recorded = append(recorded, status.SilencedBy...)
			}
		}
		// Four accepted calls, each recorded exactly once; the rejected call's
		// status is not recorded anywhere.
		require.Len(t, recorded, 4)
		require.Subset(t, []string{"sil-1", "sil-2", "sil-3", "sil-4", "sil-5"}, recorded)
		require.Len(t, map[string]struct{}{recorded[0]: {}, recorded[1]: {}, recorded[2]: {}, recorded[3]: {}}, 4)
	})
}

func newAlert(labels model.LabelSet) *alert.Alert {
	// Set the start time in the past to trigger a flush immediately and the
	// end time in the future to avoid deleting the alert. The times are taken
	// at call time so that tests inside a synctest bubble use its clock.
	t0 := time.Now().Add(-time.Minute)
	t1 := t0.Add(2 * time.Minute)
	return alert.New(model.Alert{
		Labels:       labels,
		Annotations:  model.LabelSet{"foo": "bar"},
		StartsAt:     t0,
		EndsAt:       t1,
		GeneratorURL: "http://example.com/prometheus",
	}, t0, false)
}

func TestDispatcherRace(t *testing.T) {
	logger := promslog.NewNopLogger()
	reg := prometheus.NewRegistry()
	alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer alerts.Close()

	timeout := func(d time.Duration) time.Duration { return time.Duration(0) }
	route := &Route{}
	dispatcher := NewDispatcher(alerts, route, nil, nil, timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), NewDispatcherMetrics(false, reg, nil), nil)
	dispatcher.Start(time.Now())
	dispatcher.Stop()
}

func TestDispatcherRaceOnFirstAlertNotDeliveredWhenGroupWaitIsZero(t *testing.T) {
	synctest.Test(t, testDispatcherRaceOnFirstAlertNotDeliveredWhenGroupWaitIsZero)
}

func testDispatcherRaceOnFirstAlertNotDeliveredWhenGroupWaitIsZero(t *testing.T) {
	const numAlerts = 5000

	logger := promslog.NewNopLogger()
	reg := prometheus.NewRegistry()
	alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer alerts.Close()

	route := &Route{
		RouteOpts: RouteOpts{
			Receiver:       "default",
			GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
			GroupWait:      0,
			GroupInterval:  1 * time.Hour, // Should never hit in this test.
			RepeatInterval: 1 * time.Hour, // Should never hit in this test.
		},
	}

	timeout := func(d time.Duration) time.Duration { return d }
	recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
	dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), NewDispatcherMetrics(false, reg, nil), nil)
	dispatcher.Start(time.Now())
	defer dispatcher.Stop()

	// Push all alerts.
	for i := range numAlerts {
		alrt := newAlert(model.LabelSet{"alertname": model.LabelValue(fmt.Sprintf("Alert_%d", i))})
		require.NoError(t, alerts.Put(context.Background(), alrt))
	}

	// Wait until every goroutine in the bubble is blocked, i.e. the
	// dispatcher has processed everything it was given.
	synctest.Wait()

	// We expect all alerts to be notified immediately, since they all belong to different groups.
	require.Len(t, recorder.Alerts(), numAlerts)
}

type limits struct {
	groups int
}

func (l limits) MaxNumberOfAggregationGroups() int {
	return l.groups
}

func TestDispatcher_DoMaintenance(t *testing.T) {
	r := prometheus.NewRegistry()

	alerts, err := mem.NewAlerts(context.Background(), time.Minute, 0, nil, promslog.NewNopLogger(), eventrecorder.NopRecorder(), r, nil)
	if err != nil {
		t.Fatal(err)
	}

	route := &Route{
		RouteOpts: RouteOpts{
			GroupBy:       map[model.LabelName]struct{}{"alertname": {}},
			GroupWait:     0,
			GroupInterval: 5 * time.Minute, // Should never hit in this test.
		},
		Idx: 0,
	}
	timeout := func(d time.Duration) time.Duration { return d }
	recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}

	ctx := context.Background()
	dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, nil, promslog.NewNopLogger(), eventrecorder.NopRecorder(), NewDispatcherMetrics(false, r, nil), nil)

	// Insert an aggregation group with one resolved alert.
	labels := model.LabelSet{"alertname": "1"}
	aggrGroup1 := newAggrGroup(ctx, labelset.FromModel(labels), route.slot, timeout, eventrecorder.NopRecorder(), promslog.NewNopLogger(), nil)
	route.slot.groups.Store(aggrGroup1.fingerprint(), aggrGroup1)

	// Add a resolved alert
	resolvedAlert := alert.New(model.Alert{
		Labels:   labels,
		StartsAt: time.Now().Add(-2 * time.Hour),
		EndsAt:   time.Now().Add(-1 * time.Hour), // Already resolved
	}, time.Now().Add(-1*time.Hour), false)
	aggrGroup1.alerts.Set(resolvedAlert)

	// Flush will detect the resolved alert and delete it via DeleteIfNotModified
	// This is the actual production code path
	notified := false
	aggrGroup1.flush(func(alerts ...*alert.Alert) bool {
		require.Len(t, alerts, 1)
		require.Equal(t, labels, alerts[0].Labels)
		notified = true
		return true // Simulate successful notification
	})
	require.True(t, notified, "flush should have called notify function")

	// Must run otherwise doMaintenance blocks on aggrGroup1.stop().
	go aggrGroup1.run(func(context.Context, ...*alert.Alert) bool { return true })

	_, ok := route.slot.groups.Load(aggrGroup1.fingerprint())
	require.True(t, ok)

	// Run the maintenance and the empty group should be removed.
	dispatcher.doMaintenance()
	_, ok = route.slot.groups.Load(aggrGroup1.fingerprint())
	require.False(t, ok, "the destroyed group must be removed")
}

// TestGroupAlert_RecoversWhenCASFails reproduces a bug where groupAlert would
// retry the same CompareAndSwap with a stale `el` reference after the slot at
// fp had been mutated by a competing goroutine (or removed by maintenance).
// Without the fix, CAS losers spin until the 100-retry give-up and lose their
// alert. With the fix, they fall back to LoadOrStore and insert into whichever
// live group now occupies the slot.
//
// Each round pre-stores a destroyed aggrGroup at fp and fires many concurrent
// groupAlert calls. We keep running rounds until we observe the contended CAS
// branch firing at least once (cap at maxRounds to avoid hangs on a pathologic
// scheduler) — a single round can be unlucky and serialize, taking the early
// Load+insert path on every goroutine.
func TestGroupAlert_RecoversWhenCASFails(t *testing.T) {
	const (
		alertsPerRound = 200
		maxRounds      = 50
	)

	logger := promslog.NewNopLogger()
	reg := prometheus.NewRegistry()
	alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
	require.NoError(t, err)
	defer alerts.Close()

	route := &Route{
		RouteOpts: RouteOpts{
			Receiver:       "test",
			GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
			GroupWait:      time.Hour, // never flush during this test
			GroupInterval:  time.Hour,
			RepeatInterval: time.Hour,
		},
		Idx: 0,
	}
	timeout := func(d time.Duration) time.Duration { return d }
	recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
	metrics := NewDispatcherMetrics(false, reg, featurecontrol.NoopFlags{})
	dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), metrics, nil)
	// Don't call Start — put the dispatcher manually in  the DispatcherStateWaitingToStart
	// state so groupAlert's final switch falls through the default branch and the
	// aggregation group's run goroutine is never started.
	dispatcher.state.Store(DispatcherStateWaitingToStart) // silences the warn that would happen in unknown mode.
	rounds := 0
	for rounds < maxRounds && testutil.ToFloat64(metrics.aggrGroupCreationRetries) == 0 {
		groupLabels := model.LabelSet{"alertname": model.LabelValue(fmt.Sprintf("shared-%d", rounds))}
		destroyedAg := newAggrGroup(context.Background(), labelset.FromModel(groupLabels), route.slot, timeout, eventrecorder.NopRecorder(), logger, nil)
		// Mark the store destroyed: empty store + destroyIfEmpty=true.
		require.NoError(t, destroyedAg.alerts.DeleteIfNotModified(alert.AlertSlice{}, true))
		require.True(t, destroyedAg.destroyed())
		fp := destroyedAg.fingerprint()
		route.slot.groups.Store(fp, destroyedAg)

		var ready, done sync.WaitGroup
		ready.Add(alertsPerRound)
		done.Add(alertsPerRound)
		start := make(chan struct{})
		for i := range alertsPerRound {
			go func() {
				defer done.Done()
				alrt := newAlert(model.LabelSet{
					"alertname": groupLabels["alertname"],
					"instance":  model.LabelValue(fmt.Sprintf("inst-%d", i)),
				})
				ready.Done()
				<-start
				dispatcher.groupAlert(context.Background(), alrt, route.slot)
			}()
		}
		ready.Wait()
		close(start)
		done.Wait()

		el, ok := route.slot.groups.Load(fp)
		require.True(t, ok, "round %d: a live group must occupy the fp after the race", rounds)
		finalAg := el.(*aggrGroup)
		require.False(t, finalAg.destroyed(), "round %d: the final group must not be destroyed", rounds)
		require.NotSame(t, destroyedAg, finalAg, "round %d: destroyed group must have been replaced", rounds)
		require.Len(t, finalAg.alerts.List(), alertsPerRound, "round %d: all alerts must land in the final group", rounds)
		rounds++
	}

	// Give-ups must stay 0: losers must recover via LoadOrStore, not spin to
	// the 100-retry limit.
	require.Zero(t, testutil.ToFloat64(metrics.aggrGroupCreationGivenUp), "no alert should be dropped to the give-up branch")

	// With GOMAXPROCS=1 the contention can't be fully exercised.
	// Skip the check that retries > 0.
	if runtime.GOMAXPROCS(0) == 1 {
		return
	}

	// Retries > 0 proves the test actually exercised the contended CAS-recovery
	// branch (rather than every goroutine taking the early Load+insert path).
	require.Positive(t, testutil.ToFloat64(metrics.aggrGroupCreationRetries), "contended CAS path was not exercised in %d rounds — scheduler is unusually serial", rounds)
}

// TestGroupAlert_DisplacedAggrGroupGoroutineExits is a regression test for a
// goroutine leak: when groupAlert CAS-replaces a destroyed aggrGroup in the
// map, the displaced group's run goroutine must be torn down. Otherwise it
// stays parked in its select forever (doMaintenance can no longer find it
// because it's been removed from the map), accumulating one stuck goroutine
// per replacement for the lifetime of the process.
func TestGroupAlert_DisplacedAggrGroupGoroutineExits(t *testing.T) {
	logger := promslog.NewNopLogger()
	reg := prometheus.NewRegistry()
	alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
	require.NoError(t, err)
	defer alerts.Close()

	route := &Route{
		RouteOpts: RouteOpts{
			Receiver:       "test",
			GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
			GroupWait:      time.Hour, // never auto-flush during the test
			GroupInterval:  time.Hour,
			RepeatInterval: time.Hour,
		},
		Idx: 0,
	}
	timeout := func(d time.Duration) time.Duration { return d }
	recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
	dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), NewDispatcherMetrics(false, reg, featurecontrol.NoopFlags{}), nil)
	// WaitingToStart so groupAlert won't auto-start the new ag — keeps the
	// test focused on the displaced group.
	dispatcher.state.Store(DispatcherStateWaitingToStart)

	groupLabels := model.LabelSet{"alertname": "displaced"}
	displaced := newAggrGroup(context.Background(), labelset.FromModel(groupLabels), route.slot, timeout, eventrecorder.NopRecorder(), logger, nil)
	// Mark destroyed so groupAlert can't insert into it and is forced down
	// the CAS-replace path.
	require.NoError(t, displaced.alerts.DeleteIfNotModified(alert.AlertSlice{}, true))
	require.True(t, displaced.destroyed())
	route.slot.groups.Store(displaced.fingerprint(), displaced)

	// Start the run goroutine on the displaced group — this is the orphan
	// candidate. Without the fix it would never exit.
	go displaced.run(func(context.Context, ...*alert.Alert) bool { return true })

	// Trigger the CAS replacement.
	dispatcher.groupAlert(context.Background(), newAlert(groupLabels), route.slot)

	// The displaced group should have been swapped out for a fresh one.
	el, ok := route.slot.groups.Load(displaced.fingerprint())
	require.True(t, ok)
	require.NotSame(t, displaced, el.(*aggrGroup), "destroyed group must have been replaced")

	// And its run goroutine must have exited.
	select {
	case <-displaced.done:
	case <-time.After(2 * time.Second):
		t.Fatal("displaced aggrGroup.run goroutine did not exit after CAS replacement")
	}
}

func TestDispatcher_DeleteResolvedAlertsFromMarker(t *testing.T) {
	t.Run("successful flush deletes markers for resolved alerts", func(t *testing.T) {
		ctx := context.Background()
		labels := model.LabelSet{"alertname": "TestAlert"}
		route := &Route{
			RouteOpts: RouteOpts{
				Receiver:       "test",
				GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
				GroupWait:      0,
				GroupInterval:  time.Minute,
				RepeatInterval: time.Hour,
			},
		}
		timeout := func(d time.Duration) time.Duration { return d }
		logger := promslog.NewNopLogger()

		// Create an aggregation group
		ag := newAggrGroup(ctx, labelset.FromModel(labels), newTestSlot(route), timeout, eventrecorder.NopRecorder(), logger, nil)

		// Create test alerts: one active and one resolved
		now := time.Now()
		activeAlert := alert.New(model.Alert{
			Labels: model.LabelSet{
				"alertname": "TestAlert",
				"instance":  "1",
			},
			StartsAt: now.Add(-time.Hour),
			EndsAt:   now.Add(time.Hour), // Active alert
		}, now, false)
		resolvedAlert := alert.New(model.Alert{
			Labels: model.LabelSet{
				"alertname": "TestAlert",
				"instance":  "2",
			},
			StartsAt: now.Add(-time.Hour),
			EndsAt:   now.Add(-time.Minute), // Resolved alert
		}, now, false)

		// Insert alerts into the aggregation group
		ag.insert(ctx, activeAlert)
		ag.insert(ctx, resolvedAlert)

		// Set markers for both alerts via the per-group marker
		ag.marker.SetSilenced(activeAlert.Fingerprint(), nil)
		ag.marker.SetSilenced(resolvedAlert.Fingerprint(), nil)

		// Verify markers exist before flush
		require.Equal(t, alert.AlertStateActive, ag.marker.Status(activeAlert.Fingerprint()).State)
		require.Equal(t, alert.AlertStateActive, ag.marker.Status(resolvedAlert.Fingerprint()).State)

		// Create a notify function that succeeds
		notifyFunc := func(alerts ...*alert.Alert) bool {
			return true
		}

		// Flush the alerts
		ag.flush(notifyFunc)

		// Verify that the resolved alert's marker was deleted (status becomes unprocessed)
		require.Equal(t, alert.AlertStateActive, ag.marker.Status(activeAlert.Fingerprint()).State, "active alert marker should still exist")
		require.Equal(t, alert.AlertStateUnprocessed, ag.marker.Status(resolvedAlert.Fingerprint()).State, "resolved alert marker should be deleted")
	})

	t.Run("failed flush does not delete markers", func(t *testing.T) {
		ctx := context.Background()
		labels := model.LabelSet{"alertname": "TestAlert"}
		route := &Route{
			RouteOpts: RouteOpts{
				Receiver:       "test",
				GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
				GroupWait:      0,
				GroupInterval:  time.Minute,
				RepeatInterval: time.Hour,
			},
		}
		timeout := func(d time.Duration) time.Duration { return d }
		logger := promslog.NewNopLogger()

		// Create an aggregation group
		ag := newAggrGroup(ctx, labelset.FromModel(labels), newTestSlot(route), timeout, eventrecorder.NopRecorder(), logger, nil)

		// Create a resolved alert
		now := time.Now()
		resolvedAlert := alert.New(model.Alert{
			Labels: model.LabelSet{
				"alertname": "TestAlert",
				"instance":  "1",
			},
			StartsAt: now.Add(-time.Hour),
			EndsAt:   now.Add(-time.Minute), // Resolved alert
		}, now, false)

		// Insert alert into the aggregation group
		ag.insert(ctx, resolvedAlert)

		// Set marker for the alert via the per-group marker
		ag.marker.SetSilenced(resolvedAlert.Fingerprint(), nil)

		// Verify marker exists before flush
		require.Equal(t, alert.AlertStateActive, ag.marker.Status(resolvedAlert.Fingerprint()).State)

		// Create a notify function that fails
		notifyFunc := func(alerts ...*alert.Alert) bool {
			return false
		}

		// Flush the alerts (notify will fail)
		ag.flush(notifyFunc)

		// Verify that the marker was NOT deleted due to failed notification
		require.Equal(t, alert.AlertStateActive, ag.marker.Status(resolvedAlert.Fingerprint()).State, "marker should not be deleted when notify fails")
	})

	t.Run("markers not deleted when alert is modified during flush", func(t *testing.T) {
		ctx := context.Background()
		labels := model.LabelSet{"alertname": "TestAlert"}
		route := &Route{
			RouteOpts: RouteOpts{
				Receiver:       "test",
				GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
				GroupWait:      0,
				GroupInterval:  time.Minute,
				RepeatInterval: time.Hour,
			},
		}
		timeout := func(d time.Duration) time.Duration { return d }
		logger := promslog.NewNopLogger()

		// Create an aggregation group
		ag := newAggrGroup(ctx, labelset.FromModel(labels), newTestSlot(route), timeout, eventrecorder.NopRecorder(), logger, nil)

		// Create a resolved alert
		now := time.Now()
		resolvedAlert := alert.New(model.Alert{
			Labels: model.LabelSet{
				"alertname": "TestAlert",
				"instance":  "1",
			},
			StartsAt: now.Add(-time.Hour),
			EndsAt:   now.Add(-time.Minute), // Resolved alert
		}, now, false)

		// Insert alert into the aggregation group
		ag.insert(ctx, resolvedAlert)

		// Set marker for the alert via the per-group marker
		ag.marker.SetSilenced(resolvedAlert.Fingerprint(), nil)

		// Verify marker exists before flush
		require.Equal(t, alert.AlertStateActive, ag.marker.Status(resolvedAlert.Fingerprint()).State)

		// Create a notify function that modifies the alert before returning
		notifyFunc := func(alerts ...*alert.Alert) bool {
			// Simulate the alert being modified (e.g., firing again) during flush
			modifiedAlert := alert.New(model.Alert{
				Labels: model.LabelSet{
					"alertname": "TestAlert",
					"instance":  "1",
				},
				StartsAt: now.Add(-time.Hour),
				EndsAt:   now.Add(time.Hour), // Active again
			}, now.Add(time.Second), false)
			// Update the alert in the store
			ag.alerts.Set(modifiedAlert)
			return true
		}

		// Flush the alerts
		ag.flush(notifyFunc)

		// Verify that the marker was NOT deleted because the alert was modified
		// during the flush (DeleteIfNotModified should have failed)
		require.Equal(t, alert.AlertStateActive, ag.marker.Status(resolvedAlert.Fingerprint()).State, "marker should not be deleted when alert is modified during flush")
	})
}

func TestDispatchOnStartup(t *testing.T) {
	logger := promslog.NewNopLogger()
	reg := prometheus.NewRegistry()
	alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer alerts.Close()

	// Set up a route with GroupBy to separate alerts into different aggregation groups.
	route := &Route{
		RouteOpts: RouteOpts{
			Receiver:       "default",
			GroupBy:        map[model.LabelName]struct{}{"instance": {}},
			GroupWait:      1 * time.Second,
			GroupInterval:  3 * time.Minute,
			RepeatInterval: 1 * time.Hour,
		},
	}

	recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
	timeout := func(d time.Duration) time.Duration { return d }

	// Set start time to 3 seconds in the future
	now := time.Now()
	startDelay := 2 * time.Second
	startTime := time.Now().Add(startDelay)
	dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), NewDispatcherMetrics(false, reg, nil), nil)
	dispatcher.Start(startTime)
	defer dispatcher.Stop()

	// Create 2 similar alerts with start times in the past
	alert1 := alert.New(model.Alert{
		Labels:       model.LabelSet{"alertname": "TestAlert1", "instance": "1"},
		Annotations:  model.LabelSet{"foo": "bar"},
		StartsAt:     now.Add(-1 * time.Hour),
		EndsAt:       now.Add(time.Hour),
		GeneratorURL: "http://example.com/prometheus",
	}, now, false)

	alert2 := alert.New(model.Alert{
		Labels:       model.LabelSet{"alertname": "TestAlert2", "instance": "2"},
		Annotations:  model.LabelSet{"foo": "bar"},
		StartsAt:     now.Add(-1 * time.Hour),
		EndsAt:       now.Add(time.Hour),
		GeneratorURL: "http://example.com/prometheus",
	}, now, false)

	// Send alert1
	require.NoError(t, alerts.Put(context.Background(), alert1))

	var recordedAlerts []*alert.Alert
	// Expect a recorded alert after startTime + GroupWait which is in future
	require.Eventually(t, func() bool {
		recordedAlerts = recorder.Alerts()
		return len(recordedAlerts) == 1
	}, startDelay+route.RouteOpts.GroupWait, 500*time.Millisecond)

	require.Equal(t, alert1.Fingerprint(), recordedAlerts[0].Fingerprint(), "expected alert1 to be dispatched after GroupWait")

	// Send alert2
	require.NoError(t, alerts.Put(context.Background(), alert2))

	// Expect a recorded alert after GroupInterval
	require.Eventually(t, func() bool {
		recordedAlerts = recorder.Alerts()
		return len(recordedAlerts) == 2
	}, route.RouteOpts.GroupInterval, 100*time.Millisecond)

	// Sort alerts by fingerprint for deterministic ordering
	sort.Slice(recordedAlerts, func(i, j int) bool {
		return recordedAlerts[i].Fingerprint() < recordedAlerts[j].Fingerprint()
	})
	require.Equal(t, alert2.Fingerprint(), recordedAlerts[1].Fingerprint(), "expected alert2 to be dispatched after GroupInterval")

	// Verify both alerts are present
	fingerprints := make(map[model.Fingerprint]bool)
	for _, a := range recordedAlerts {
		fingerprints[a.Fingerprint()] = true
	}
	require.True(t, fingerprints[alert1.Fingerprint()], "expected alert1 to be present")
	require.True(t, fingerprints[alert2.Fingerprint()], "expected alert2 to be present")
}

func TestGetGroupLabels(t *testing.T) {
	alrt := alert.New(model.Alert{
		Labels: model.LabelSet{
			"alertname": "TestAlert",
			"job":       "prometheus",
			"instance":  "localhost:9090",
			"severity":  "critical",
		},
	}, time.Time{}, false)

	t.Run("specific labels", func(t *testing.T) {
		route := &Route{
			RouteOpts: RouteOpts{
				GroupBy: map[model.LabelName]struct{}{
					"alertname": {},
					"job":       {},
				},
			},
		}
		s := newTestSlot(route)
		labels := getGroupLabels(alrt, s, s.groupFingerprint(alrt))
		require.Len(t, labels.LabelSet, 2)
		require.Equal(t, model.LabelValue("TestAlert"), labels.LabelSet["alertname"])
		require.Equal(t, model.LabelValue("prometheus"), labels.LabelSet["job"])
		require.Equal(t, labels.LabelSet.Fingerprint(), labels.Fingerprint())
	})

	t.Run("group by all", func(t *testing.T) {
		route := &Route{
			RouteOpts: RouteOpts{
				GroupByAll: true,
			},
		}
		s := newTestSlot(route)
		labels := getGroupLabels(alrt, s, s.groupFingerprint(alrt))
		require.Len(t, labels.LabelSet, 4)
		require.Equal(t, alrt.Labels, labels.LabelSet)
		require.Equal(t, alrt.Fingerprint(), labels.Fingerprint())
	})
}

func BenchmarkGetGroupLabels(b *testing.B) {
	now := time.Now()

	// Alert with many labels (typical production alert)
	alrt := alert.New(model.Alert{
		Labels: model.LabelSet{
			"alertname":  "TestAlert",
			"severity":   "critical",
			"job":        "prometheus",
			"instance":   "localhost:9090",
			"namespace":  "monitoring",
			"cluster":    "prod-us-east-1",
			"datacenter": "dc1",
			"env":        "production",
			"team":       "platform",
			"service":    "alertmanager",
		},
		StartsAt: now.Add(-time.Hour),
		EndsAt:   now.Add(time.Hour),
	}, time.Time{}, false)

	b.Run("specific_labels", func(b *testing.B) {
		route := &Route{
			RouteOpts: RouteOpts{
				GroupBy: map[model.LabelName]struct{}{
					"alertname": {},
					"job":       {},
					"severity":  {},
				},
			},
		}

		s := newTestSlot(route)
		fp := s.groupFingerprint(alrt)

		b.ResetTimer()
		b.ReportAllocs()

		for i := 0; i < b.N; i++ {
			_ = getGroupLabels(alrt, s, fp)
		}
	})

	b.Run("group_by_all", func(b *testing.B) {
		route := &Route{
			RouteOpts: RouteOpts{
				GroupByAll: true,
			},
		}

		s := newTestSlot(route)
		fp := s.groupFingerprint(alrt)

		b.ResetTimer()
		b.ReportAllocs()

		for i := 0; i < b.N; i++ {
			_ = getGroupLabels(alrt, s, fp)
		}
	})
}

// TestRouteLabelsAfterAllAlertsResolved verifies that calling RouteLabels()
// after all alerts have been resolved and deleted does not panic. This
// exercises the cache invalidation in flush() racing RouteLabels() re-rendering
// against a now-empty alerts store.
func TestRouteLabelsAfterAllAlertsResolved(t *testing.T) {
	lset := model.LabelSet{"alertname": "test"}
	opts := &RouteOpts{
		Receiver:       "test-receiver",
		GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
		GroupWait:      10 * time.Millisecond,
		GroupInterval:  10 * time.Millisecond,
		RepeatInterval: 1 * time.Hour,
		Labels: model.LabelSet{
			"description": "{{ (index .Alerts 0).Labels.alertname }}",
		},
	}
	route := &Route{RouteOpts: *opts}

	tmpl, err := template.FromGlobs([]string{})
	require.NoError(t, err)
	tmpl.ExternalURL = &url.URL{Scheme: "http", Host: "example.com"}

	ag := newAggrGroup(context.Background(), labelset.FromModel(lset), newTestSlot(route), nil,
		eventrecorder.NopRecorder(), promslog.NewNopLogger(), tmpl)

	alertsCh := make(chan alert.AlertSlice)
	ntfy := func(ctx context.Context, alerts ...*alert.Alert) bool {
		alertsCh <- alert.AlertSlice(alerts)
		return true
	}
	go ag.run(ntfy)
	defer ag.stop()

	ctx := context.Background()

	// Insert a firing alert and wait for the first flush.
	a1 := alert.New(model.Alert{
		Labels:   model.LabelSet{"alertname": "test", "instance": "a"},
		StartsAt: time.Now().Add(-time.Hour),
		EndsAt:   time.Now().Add(time.Hour),
	}, time.Now(), false)
	ag.insert(ctx, a1)

	select {
	case <-alertsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first flush")
	}

	// Route labels should be rendered from the alert.
	rl := ag.RouteLabels(time.Now())
	require.Equal(t, model.LabelValue("test"), rl["description"],
		"route label should be rendered from alert")

	// Now resolve the alert and wait for the flush that deletes it.
	a1r := *a1
	a1r.EndsAt = time.Now()
	ag.insert(ctx, &a1r)

	select {
	case <-alertsCh:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for resolved flush")
	}

	// After flush deletes resolved alerts, RouteLabels() must not panic when it
	// re-renders against the now-empty group. The template references
	// .Alerts[0], so with no alerts it renders to an empty value rather than
	// erroring out the caller.
	//
	// The deletion happens on the flush goroutine after the notify function
	// returns, so it races the channel receive above. Poll until the empty
	// render is observable; require.Eventually also fails the test if any call
	// panics.
	require.Eventually(t, func() bool {
		rl = ag.RouteLabels(time.Now())
		return rl["description"] == ""
	}, 2*time.Second, 10*time.Millisecond,
		"route label should render empty once the group has no alerts")
}

// TestRouteLabelsInNotifyContext verifies that the flush path puts the rendered
// route labels on the notification context, so notify.RouteLabels(ctx) inside
// the notify function returns them rendered against the flushed batch.
func TestRouteLabelsInNotifyContext(t *testing.T) {
	lset := model.LabelSet{"alertname": "test"}
	opts := &RouteOpts{
		Receiver:       "test-receiver",
		GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
		GroupWait:      10 * time.Millisecond,
		GroupInterval:  10 * time.Millisecond,
		RepeatInterval: 1 * time.Hour,
		Labels: model.LabelSet{
			"team": "ops",
			"name": "{{ (index .Alerts 0).Labels.alertname }}",
		},
	}
	route := &Route{RouteOpts: *opts}

	tmpl, err := template.FromGlobs([]string{})
	require.NoError(t, err)
	tmpl.ExternalURL = &url.URL{Scheme: "http", Host: "example.com"}

	ag := newAggrGroup(context.Background(), labelset.FromModel(lset), newTestSlot(route), nil,
		eventrecorder.NopRecorder(), promslog.NewNopLogger(), tmpl)

	type result struct {
		labels model.LabelSet
		ok     bool
	}
	resultCh := make(chan result, 1)
	ntfy := func(ctx context.Context, alerts ...*alert.Alert) bool {
		rl, ok := notify.RouteLabels(ctx)
		select {
		case resultCh <- result{labels: rl, ok: ok}:
		default:
		}
		return true
	}
	go ag.run(ntfy)
	defer ag.stop()

	ag.insert(context.Background(), alert.New(model.Alert{
		Labels:   model.LabelSet{"alertname": "test", "instance": "a"},
		StartsAt: time.Now().Add(-time.Hour),
		EndsAt:   time.Now().Add(time.Hour),
	}, time.Now(), false))

	select {
	case got := <-resultCh:
		require.True(t, got.ok, "route labels missing from notify context")
		require.Equal(t, model.LabelValue("ops"), got.labels["team"], "static route label")
		require.Equal(t, model.LabelValue("test"), got.labels["name"], "templated route label rendered against the batch")
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for flush")
	}
}

// TestRouteLabelsInsertConcurrentWithRouteLabels verifies that concurrent
// insert() and RouteLabels() calls don't have race conditions. Run with -race.
func TestRouteLabelsInsertConcurrentWithRouteLabels(t *testing.T) {
	lset := model.LabelSet{"alertname": "test"}
	opts := &RouteOpts{
		Receiver:       "test-receiver",
		GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
		GroupWait:      1 * time.Hour, // don't flush
		GroupInterval:  1 * time.Hour,
		RepeatInterval: 1 * time.Hour,
		Labels: model.LabelSet{
			"info": "static-value",
		},
	}
	route := &Route{RouteOpts: *opts}

	tmpl, err := template.FromGlobs([]string{})
	require.NoError(t, err)
	tmpl.ExternalURL = &url.URL{Scheme: "http", Host: "example.com"}

	ag := newAggrGroup(context.Background(), labelset.FromModel(lset), newTestSlot(route), nil,
		eventrecorder.NopRecorder(), promslog.NewNopLogger(), tmpl)

	ctx := context.Background()

	// Hammer insert() and RouteLabels() concurrently. Under -race this will
	// flag any data race on the routeLabels cache or its generation counter.
	var wg sync.WaitGroup
	const goroutines = 10
	const iterations = 100

	for range goroutines {
		wg.Go(func() {
			for i := range iterations {
				a := alert.New(model.Alert{
					Labels: model.LabelSet{
						"alertname": "test",
						"i":         model.LabelValue(fmt.Sprintf("%d", i)),
					},
					StartsAt: time.Now(),
					EndsAt:   time.Now().Add(time.Hour),
				}, time.Now(), false)
				ag.insert(ctx, a)
			}
		})
	}

	for range goroutines {
		wg.Go(func() {
			for range iterations {
				ag.RouteLabels(time.Now())
			}
		})
	}

	wg.Wait()
}

// TestRouteLabelsPerGroupOverride verifies that route label rendering is scoped
// to a single aggregation group: a label that references another label via
// routeLabels resolves against that group's own (possibly overridden) label
// set, with no memoization leaking between groups.
func TestRouteLabelsPerGroupOverride(t *testing.T) {
	tmpl, err := template.FromGlobs([]string{})
	require.NoError(t, err)
	tmpl.ExternalURL = &url.URL{Scheme: "http", Host: "example.com"}

	// "description" references "team" via routeLabels. The two groups differ
	// only in the merged value of "team", as a parent route and a child route
	// that overrides it would.
	newGroup := func(team string) *aggrGroup {
		route := &Route{RouteOpts: RouteOpts{
			Receiver: "r",
			GroupBy:  map[model.LabelName]struct{}{"alertname": {}},
			Labels: model.LabelSet{
				"team":        model.LabelValue(team),
				"description": `team is {{ routeLabels "team" }}`,
			},
		}}
		ag := newAggrGroup(context.Background(), labelset.FromModel(model.LabelSet{"alertname": "x"}),
			newTestSlot(route), nil, eventrecorder.NopRecorder(), promslog.NewNopLogger(), tmpl)
		ag.insert(context.Background(), alert.New(model.Alert{
			Labels:   model.LabelSet{"alertname": "x"},
			StartsAt: time.Now(),
			EndsAt:   time.Now().Add(time.Hour),
		}, time.Now(), false))
		return ag
	}

	parent := newGroup("A")
	child := newGroup("B")

	// Render the child first, then the parent, to make sure neither group's
	// resolution is influenced by the other's.
	childLabels := child.RouteLabels(time.Now())
	parentLabels := parent.RouteLabels(time.Now())

	require.Equal(t, model.LabelValue("B"), childLabels["team"])
	require.Equal(t, model.LabelValue("team is B"), childLabels["description"])
	require.Equal(t, model.LabelValue("A"), parentLabels["team"])
	require.Equal(t, model.LabelValue("team is A"), parentLabels["description"])
}

func TestRouteLabelsReinsertDoesNotInvalidate(t *testing.T) {
	t.Parallel()

	route := &Route{RouteOpts: RouteOpts{
		Receiver:       "test-receiver",
		GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
		GroupWait:      1 * time.Hour, // don't flush
		GroupInterval:  1 * time.Hour,
		RepeatInterval: 1 * time.Hour,
		Labels:         model.LabelSet{"count": "{{ len .Alerts }}"},
	}}
	tmpl, err := template.FromGlobs([]string{})
	require.NoError(t, err)
	tmpl.ExternalURL = &url.URL{Scheme: "http", Host: "example.com"}
	ag := newAggrGroup(context.Background(), labelset.FromModel(model.LabelSet{"alertname": "test"}),
		newTestSlot(route), nil, eventrecorder.NopRecorder(), promslog.NewNopLogger(), tmpl)

	ctx := context.Background()
	now := time.Now()
	mk := func(instance string) *alert.Alert {
		return alert.New(model.Alert{
			Labels:   model.LabelSet{"alertname": "test", "instance": model.LabelValue(instance)},
			StartsAt: now.Add(-time.Hour),
			EndsAt:   now.Add(time.Hour),
		}, now, false)
	}

	ag.insert(ctx, mk("a"))
	require.Equal(t, uint64(1), ag.routeLabelsGen.Load(), "a new alert invalidates")
	require.Equal(t, model.LabelSet{"count": "1"}, ag.RouteLabels(time.Now()))
	cached := ag.routeLabels.Load()

	// A re-send of an alert the group already holds (fresh pointer, later
	// UpdatedAt and EndsAt) is the steady state while an alert keeps firing
	// and must reuse the cached render.
	resent := mk("a")
	resent.UpdatedAt = now.Add(time.Minute)
	resent.EndsAt = now.Add(2 * time.Hour)
	ag.insert(ctx, resent)
	require.Equal(t, uint64(1), ag.routeLabelsGen.Load(), "a re-insert must not invalidate")
	require.Same(t, cached, ag.routeLabels.Load(), "cached render must be reused after a re-insert")

	ag.insert(ctx, mk("b"))
	require.Equal(t, uint64(2), ag.routeLabelsGen.Load(), "a second new alert invalidates")
	require.Equal(t, model.LabelSet{"count": "2"}, ag.RouteLabels(time.Now()))

	// Changes a template can observe do invalidate, even for a known fingerprint.
	annotated := mk("b")
	annotated.Annotations = model.LabelSet{"summary": "changed"}
	ag.insert(ctx, annotated)
	require.Equal(t, uint64(3), ag.routeLabelsGen.Load(), "changed annotations invalidate")

	resolved := mk("b")
	resolved.Annotations = annotated.Annotations
	resolved.EndsAt = now.Add(-time.Minute)
	ag.insert(ctx, resolved)
	require.Equal(t, uint64(4), ag.routeLabelsGen.Load(), "a firing alert re-sent as resolved invalidates")

	again := *resolved
	ag.insert(ctx, &again)
	require.Equal(t, uint64(4), ag.routeLabelsGen.Load(), "a resolved alert re-sent unchanged must not invalidate")

	backdated := *resolved
	backdated.EndsAt = now.Add(-2 * time.Minute)
	ag.insert(ctx, &backdated)
	require.Equal(t, uint64(5), ag.routeLabelsGen.Load(), "a resolved alert re-sent with another EndsAt invalidates")
}

func TestRouteLabelsExpireWhenAlertResolves(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := &Route{RouteOpts: RouteOpts{
			Receiver:       "test-receiver",
			GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
			GroupWait:      1 * time.Hour, // don't flush
			GroupInterval:  1 * time.Hour,
			RepeatInterval: 1 * time.Hour,
			Labels: model.LabelSet{
				"status": "{{ .Status }}",
				"firing": "{{ len .Alerts.Firing }}",
			},
		}}
		tmpl, err := template.FromGlobs([]string{})
		require.NoError(t, err)
		tmpl.ExternalURL = &url.URL{Scheme: "http", Host: "example.com"}
		ag := newAggrGroup(context.Background(), labelset.FromModel(model.LabelSet{"alertname": "test"}),
			newTestSlot(route), nil, eventrecorder.NopRecorder(), promslog.NewNopLogger(), tmpl)

		now := time.Now()
		endsAt := now.Add(30 * time.Minute)
		ag.insert(context.Background(), alert.New(model.Alert{
			Labels:   model.LabelSet{"alertname": "test"},
			StartsAt: now.Add(-time.Hour),
			EndsAt:   endsAt,
		}, now, false))

		require.Equal(t, model.LabelSet{"status": "firing", "firing": "1"}, ag.RouteLabels(time.Now()))
		cached := ag.routeLabels.Load()
		require.NotNil(t, cached)
		require.True(t, endsAt.Equal(cached.validUntil), "render must be valid exactly until the alert resolves")

		// Still firing a bit later: the cached render is reused as is.
		time.Sleep(10 * time.Minute)
		require.Equal(t, model.LabelSet{"status": "firing", "firing": "1"}, ag.RouteLabels(time.Now()))
		require.Same(t, cached, ag.routeLabels.Load(), "render must be served from cache while nothing changed")

		// Past EndsAt the alert is resolved: the cache must miss and re-render
		// although the generation did not move.
		time.Sleep(30 * time.Minute)
		gen := ag.routeLabelsGen.Load()
		require.Equal(t, model.LabelSet{"status": "resolved", "firing": "0"}, ag.RouteLabels(time.Now()))
		require.Equal(t, gen, ag.routeLabelsGen.Load())

		// Nothing left to resolve: the new render is valid indefinitely.
		require.True(t, ag.routeLabels.Load().validUntil.IsZero())
	})
}

func TestRouteLabelsExtendedAlertsRefreshWithoutRender(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		route := &Route{RouteOpts: RouteOpts{
			Receiver:       "test-receiver",
			GroupBy:        map[model.LabelName]struct{}{"alertname": {}},
			GroupWait:      1 * time.Hour, // don't flush
			GroupInterval:  1 * time.Hour,
			RepeatInterval: 1 * time.Hour,
			Labels:         model.LabelSet{"status": "{{ .Status }}"},
		}}
		tmpl, err := template.FromGlobs([]string{})
		require.NoError(t, err)
		tmpl.ExternalURL = &url.URL{Scheme: "http", Host: "example.com"}
		ag := newAggrGroup(context.Background(), labelset.FromModel(model.LabelSet{"alertname": "test"}),
			newTestSlot(route), nil, eventrecorder.NopRecorder(), promslog.NewNopLogger(), tmpl)

		startsAt := time.Now().Add(-time.Hour)
		mk := func(endsAt time.Time) *alert.Alert {
			return alert.New(model.Alert{
				Labels:   model.LabelSet{"alertname": "test"},
				StartsAt: startsAt,
				EndsAt:   endsAt,
			}, time.Now(), false)
		}
		ctx := context.Background()

		renderedAt := time.Now()
		ag.insert(ctx, mk(renderedAt.Add(4*time.Minute)))
		require.Equal(t, model.LabelSet{"status": "firing"}, ag.RouteLabels(time.Now()))
		first := ag.routeLabels.Load()
		require.True(t, renderedAt.Equal(first.renderedAt))

		// The alert is re-sent while firing, as clients do, extending its EndsAt
		// past the horizon the render recorded. That is not an invalidation.
		time.Sleep(time.Minute)
		ag.insert(ctx, mk(time.Now().Add(10*time.Minute)))
		require.Equal(t, first.gen, ag.routeLabelsGen.Load())

		// Past the recorded horizon the entry has expired, but nothing resolved:
		// the labels are kept and only the horizon moves, with no new render.
		time.Sleep(4 * time.Minute)
		require.Equal(t, model.LabelSet{"status": "firing"}, ag.RouteLabels(time.Now()))
		refreshed := ag.routeLabels.Load()
		require.NotSame(t, first, refreshed)
		require.True(t, renderedAt.Equal(refreshed.renderedAt), "a refresh must keep the original render time")
		require.True(t, refreshed.validUntil.After(time.Now()), "the refreshed entry must be valid until the new EndsAt")

		// Once the alert really resolves, the next read renders again.
		time.Sleep(7 * time.Minute)
		require.Equal(t, model.LabelSet{"status": "resolved"}, ag.RouteLabels(time.Now()))
		rerendered := ag.routeLabels.Load()
		require.True(t, time.Now().Equal(rerendered.renderedAt), "a status flip must render again")
		require.True(t, rerendered.validUntil.IsZero())
	})
}

// TestConcurrentIngestionPreservesUpdateOrder sends bursts of updates per
// fingerprint, interleaved across many fingerprints, and checks that no
// aggregation group ends up holding an older update than the last one sent.
func TestConcurrentIngestionPreservesUpdateOrder(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		confData := `receivers:
- name: 'prod'

route:
  group_by: ['alertname']
  group_wait: 1h
  group_interval: 1h
  receiver: 'prod'`
		conf, err := config.Load(confData)
		require.NoError(t, err)

		logger := promslog.NewNopLogger()
		route := NewRoute(conf.Route, nil)
		reg := prometheus.NewRegistry()
		alerts, err := mem.NewAlerts(context.Background(), time.Hour, 0, nil, logger, eventrecorder.NopRecorder(), reg, nil)
		require.NoError(t, err)
		defer alerts.Close()

		timeout := func(time.Duration) time.Duration { return 0 }
		recorder := &recordStage{alerts: make(map[string]map[model.Fingerprint]*alert.Alert)}
		dispatcher := NewDispatcher(alerts, route, recorder, nil, timeout, testMaintenanceInterval, nil, logger, eventrecorder.NopRecorder(), NewDispatcherMetrics(false, reg, nil), nil)
		dispatcher.Start(time.Now())
		defer dispatcher.Stop()

		const (
			nAlerts = 64 // distinct fingerprints
			nRounds = 10 // passes over all fingerprints
			nBurst  = 5  // consecutive updates per fingerprint per round
		)
		base := time.Now()
		seq := 0
		for round := range nRounds {
			for i := range nAlerts {
				for b := range nBurst {
					seq++
					version := round*nBurst + b
					a := alert.New(model.Alert{
						Labels:      model.LabelSet{"alertname": "Ordered", "instance": model.LabelValue(fmt.Sprint(i))},
						Annotations: model.LabelSet{"version": model.LabelValue(fmt.Sprint(version))},
						StartsAt:    base.Add(-time.Minute),
						EndsAt:      base.Add(time.Duration(version+1) * time.Minute),
					}, base.Add(time.Duration(seq)*time.Millisecond), false)
					require.NoError(t, alerts.Put(context.Background(), a))
				}
			}
		}
		// Wait until the ingestion goroutines have drained the provider.
		synctest.Wait()

		groups, _, err := dispatcher.Groups(
			func(*Route) bool { return true },
			func(*alert.Alert, time.Time) (alert.AlertStatus, bool) { return alert.AlertStatus{}, true },
		)
		require.NoError(t, err)

		want := fmt.Sprint(nRounds*nBurst - 1)
		seen := 0
		for _, g := range groups {
			for _, a := range g.Alerts {
				seen++
				require.Equal(t, want, string(a.Annotations["version"]),
					"alert %s holds a stale version", a.Labels["instance"])
			}
		}
		require.Equal(t, nAlerts, seen)
	})
}

// TestRoutingAllocations checks that matching routes and finding the group of
// an alert do not allocate, as both run for every alert update.
func TestRoutingAllocations(t *testing.T) {
	// AllocsPerRun changes GOMAXPROCS, so keep allocation tests sequential.
	route := NewRoute(&config.Route{
		Receiver: "team",
		GroupBy:  []model.LabelName{"alertname", "cluster"},
		Routes:   []*config.Route{{Receiver: "team", Match: map[string]string{"env": "prod"}}},
	}, nil)
	d, _, _ := setupDispatcher(t, route)
	d.state.Store(DispatcherStateWaitingToStart)
	a := newAlert(model.LabelSet{"alertname": "A", "cluster": "c1", "env": "prod"})

	require.Zero(t, testing.AllocsPerRun(100, func() {
		n := 0
		d.matchSlots(a.Labels, func(*slot) { n++ })
		if n != 1 {
			t.Fatal("expected one slot")
		}
	}))
	ctx := context.Background()
	d.routeAlert(ctx, a) // Creates the group.
	require.Zero(t, testing.AllocsPerRun(100, func() {
		d.routeAlert(ctx, a)
	}))
}

func TestAlertGroupInfo(t *testing.T) {
	route := NewRoute(&config.Route{
		Receiver: "team-X",
		GroupBy:  []model.LabelName{"alertname", "cluster"},
		Match:    map[string]string{"env": "production"},
	}, nil)
	lset := labelset.FromModel(model.LabelSet{
		"alertname": "TestAlert",
		"cluster":   "prod-us-east-1",
	})
	ag := newAggrGroup(context.Background(), lset, newSlot(route), nil, eventrecorder.NopRecorder(), promslog.NewNopLogger(), nil)
	t.Cleanup(func() { ag.next.Stop() })

	// Snapshot is built lazily on first access.
	require.Nil(t, ag.groupInfo.Load())

	fromCtx, ok := notify.GroupInfo(ag.ctx)
	require.True(t, ok)
	require.NotNil(t, ag.groupInfo.Load())
	require.Equal(t, fromCtx, ag.alertGroupInfo())
}

func BenchmarkAlertGroupInfo(b *testing.B) {
	route := NewRoute(&config.Route{
		Receiver: "team-X",
		GroupBy:  []model.LabelName{"alertname", "cluster", "service"},
		Match:    map[string]string{"env": "production"},
	}, nil)
	s := newSlot(route)
	lset := labelset.FromModel(model.LabelSet{
		"alertname": "TestAlert",
		"cluster":   "prod-us-east-1",
		"service":   "alertmanager",
	})
	logger := promslog.NewNopLogger()
	recorder := eventrecorder.NopRecorder()

	b.Run("newAggrGroup", func(b *testing.B) {
		ctx := context.Background()
		b.ReportAllocs()
		for b.Loop() {
			ag := newAggrGroup(ctx, lset, s, nil, recorder, logger, nil)
			ag.next.Stop()
		}
	})

	b.Run("alertGroupInfo", func(b *testing.B) {
		ag := newAggrGroup(context.Background(), lset, s, nil, recorder, logger, nil)
		b.Cleanup(func() { ag.next.Stop() })

		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			_ = ag.alertGroupInfo()
		}
	})
}

// TestGroupKeyInRouteLabels checks that route label templates see the group
// key, as notification templates do.
func TestGroupKeyInRouteLabels(t *testing.T) {
	t.Parallel()
	tree := NewRoute(&config.Route{
		Receiver: "r",
		GroupBy:  []model.LabelName{"alertname"},
		Labels:   model.LabelSet{"key": "{{ .GroupKey }}", "aggregation": "{{ .Aggregation }}"},
	}, nil)
	tmpl, err := template.FromGlobs(nil)
	require.NoError(t, err)
	tmpl.ExternalURL = &url.URL{Scheme: "http", Host: "example.com"}
	ag := newAggrGroup(context.Background(), labelset.FromModel(model.LabelSet{"alertname": "A"}), newSlot(tree), nil, eventrecorder.NopRecorder(), promslog.NewNopLogger(), tmpl)
	t.Cleanup(func() { ag.cancel(); ag.next.Stop() })

	got := ag.renderRouteLabels(alert.New(model.Alert{Labels: model.LabelSet{"alertname": "A"}}, time.Time{}, false))
	require.Equal(t, `{}:{alertname="A"}`, string(got["key"]))
	require.Equal(t, tree.Aggregation.ID, string(got["aggregation"]))
}
