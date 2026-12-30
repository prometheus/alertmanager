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
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"runtime"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/prometheus/common/model"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/eventrecorder"
	"github.com/prometheus/alertmanager/labelset"
	"github.com/prometheus/alertmanager/marker"
	"github.com/prometheus/alertmanager/notify"
	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/alertmanager/provider"
	"github.com/prometheus/alertmanager/store"
	"github.com/prometheus/alertmanager/template"
	"github.com/prometheus/alertmanager/timeinterval"
	"github.com/prometheus/alertmanager/tracing"
)

const (
	DispatcherStateUnknown = iota
	DispatcherStateWaitingToStart
	DispatcherStateRunning
	DispatcherStateStopped
)

var tracer = tracing.NewTracer("github.com/prometheus/alertmanager/dispatch")

// Dispatcher sorts incoming alerts into aggregation groups and
// assigns the correct notifiers to each.
type Dispatcher struct {
	route  *Route
	alerts provider.Alerts
	stage  notify.Stage
	// timeMuter resolves the time intervals referenced by route. It comes from
	// the same configuration as route so that route names always resolve.
	timeMuter  notify.TimeMuter
	metrics    *DispatcherMetrics
	limits     Limits
	propagator propagation.TextMapPropagator

	timeout func(time.Duration) time.Duration

	loaded   chan struct{}
	finished sync.WaitGroup
	ctx      context.Context
	cancel   func()

	slots         []*slot
	aggrGroupsNum atomic.Int32

	maintenanceInterval time.Duration
	concurrency         int // Number of goroutines for alert ingestion

	logger   *slog.Logger
	recorder eventrecorder.Recorder
	tmpl     *template.Template

	startTimer *time.Timer
	state      atomic.Int32
}

// Limits describes limits used by Dispatcher.
type Limits interface {
	// MaxNumberOfAggregationGroups returns max number of aggregation groups that dispatcher can have.
	// 0 or negative value = unlimited.
	// If dispatcher hits this limit, it will not create additional groups, but will log an error instead.
	MaxNumberOfAggregationGroups() int
}

// A slot holds the aggregation groups of the routes of an aggregation that
// share all their routing options. An alert matched by several routes of one
// slot is grouped once. An aggregation has one slot unless its routes differ
// in their timings, time intervals or labels.
type slot struct {
	aggregation *Aggregation
	// opts are the routing options shared by the routes of the slot.
	opts RouteOpts
	// groupByNames are the keys of opts.GroupBy, sorted.
	groupByNames []model.LabelName
	// matchers are the matchers of the routes, the same for all of them.
	matchers labels.Matchers
	// routes are the routes feeding the slot, in Walk order.
	routes []*Route

	groups    sync.Map // map[model.Fingerprint]*aggrGroup
	groupsLen atomic.Int64
}

// groupFingerprint returns the fingerprint of the group for the alert in this slot.
func (s *slot) groupFingerprint(alrt *alert.Alert) model.Fingerprint {
	if s.opts.GroupByAll {
		return alrt.Fingerprint()
	}
	return alrt.Labels.FingerprintForLabels(s.groupByNames...)
}

// newSlot returns the slot of a route.
func newSlot(r *Route) *slot {
	return &slot{
		aggregation:  r.Aggregation,
		opts:         r.RouteOpts,
		groupByNames: slices.Sorted(maps.Keys(r.RouteOpts.GroupBy)),
		matchers:     r.Matchers,
		routes:       []*Route{r},
	}
}

// assignSlots binds every route of the tree to its slot, creating them as
// needed: routes of the same aggregation with equal options share one.
func (d *Dispatcher) assignSlots() {
	byAggregation := map[*Aggregation][]*slot{}
	d.route.Walk(func(r *Route) {
		agg := r.Aggregation
		i := slices.IndexFunc(byAggregation[agg], func(s *slot) bool { return s.opts.equal(&r.RouteOpts) })
		if i < 0 {
			s := newSlot(r)
			byAggregation[agg] = append(byAggregation[agg], s)
			d.slots = append(d.slots, s)
			r.slot = s
			return
		}
		s := byAggregation[agg][i]
		s.routes = append(s.routes, r)
		r.slot = s
	})
}

// NewDispatcher returns a new Dispatcher.
func NewDispatcher(
	alerts provider.Alerts,
	route *Route,
	stage notify.Stage,
	timeMuter notify.TimeMuter,
	timeout func(time.Duration) time.Duration,
	maintenanceInterval time.Duration,
	limits Limits,
	logger *slog.Logger,
	recorder eventrecorder.Recorder,
	metrics *DispatcherMetrics,
	tmpl *template.Template,
) *Dispatcher {
	if limits == nil {
		limits = nilLimits{}
	}
	if metrics == nil {
		metrics = newNoopDispatcherMetrics()
	}
	if timeMuter == nil {
		timeMuter = timeinterval.NewIntervener(nil)
	}
	if route.Aggregations() == nil {
		assignAggregations(route)
	}

	// Calculate concurrency for ingestion.
	concurrency := min(max(runtime.GOMAXPROCS(0)/2, 2), 8)

	disp := &Dispatcher{
		alerts:              alerts,
		stage:               stage,
		timeMuter:           timeMuter,
		route:               route,
		timeout:             timeout,
		maintenanceInterval: maintenanceInterval,
		concurrency:         concurrency,
		logger:              logger.With("component", "dispatcher"),
		recorder:            recorder,
		metrics:             metrics,
		limits:              limits,
		tmpl:                tmpl,
		propagator:          otel.GetTextMapPropagator(),
	}
	disp.state.Store(DispatcherStateUnknown)
	disp.loaded = make(chan struct{})
	disp.ctx, disp.cancel = context.WithCancel(eventrecorder.WithEventRecording(context.Background()))

	if metrics != nil && metrics.alertsCollector != nil {
		metrics.alertsCollector.dispatcher.Store(disp)
	}

	disp.assignSlots()
	return disp
}

// Run starts dispatching alerts incoming via the updates channel.
func (d *Dispatcher) Run(dispatchStartTime time.Time) {
	if !d.state.CompareAndSwap(DispatcherStateUnknown, DispatcherStateWaitingToStart) {
		return
	}
	d.finished.Add(1)
	defer d.finished.Done()

	d.logger.Debug("preparing to start", "startTime", dispatchStartTime)
	d.startTimer = time.NewTimer(time.Until(dispatchStartTime))
	d.logger.Debug("setting state", "state", "waiting_to_start")
	d.aggrGroupsNum.Store(0)
	d.metrics.aggrGroups.Set(0)

	initalAlerts, its := d.alerts.SlurpAndSubscribe("dispatcher", d.concurrency)
	for _, alrt := range initalAlerts {
		d.routeAlert(d.ctx, alrt)
	}
	close(d.loaded)

	d.run(its)
}

func (d *Dispatcher) run(its []provider.AlertIterator) {
	defer func() {
		for _, it := range its {
			it.Close()
		}
	}()

	// Start maintenance goroutine
	d.finished.Go(func() {
		ticker := time.NewTicker(d.maintenanceInterval)
		defer ticker.Stop()

		for {
			select {
			case <-ticker.C:
				d.doMaintenance()
			case <-d.ctx.Done():
				return
			}
		}
	})

	// Start timer goroutine
	d.finished.Go(func() {
		select {
		case <-d.startTimer.C:
		case <-d.ctx.Done():
			// Stopped before the start time: Stop must not wait for it.
			d.startTimer.Stop()
			return
		}

		if d.state.CompareAndSwap(DispatcherStateWaitingToStart, DispatcherStateRunning) {
			d.logger.Debug("started", "state", "running")
			d.logger.Debug("Starting all existing aggregation groups")
			for _, s := range d.slots {
				s.groups.Range(func(_, ag any) bool {
					d.runAG(ag.(*aggrGroup))
					return true
				})
			}
		}
	})

	// One ingestion goroutine per shard: the provider delivers all updates to
	// an alert on the same shard, so they are routed in order.
	for workerID, it := range its {
		d.finished.Go(func() {
			d.logger.Debug("starting alert ingestion worker", "workerID", workerID)

			alertCh := it.Next()
			for {
				select {
				case alrt, ok := <-alertCh:
					if !ok {
						// Iterator exhausted for some reason.
						if err := it.Err(); err != nil {
							d.logger.Error("Error on alert update", "err", err, "workerID", workerID)
						}
						return
					}

					// Log errors but keep trying.
					if err := it.Err(); err != nil {
						d.logger.Error("Error on alert update", "err", err, "workerID", workerID)
						continue
					}

					ctx := d.ctx
					if alrt.Header != nil {
						ctx = d.propagator.Extract(ctx, propagation.MapCarrier(alrt.Header))
					}

					d.routeAlert(ctx, alrt.Data)

				case <-d.ctx.Done():
					return
				}
			}
		})
	}
	<-d.ctx.Done()
}

func (d *Dispatcher) routeAlert(ctx context.Context, alrt *alert.Alert) {
	d.logger.Debug("Received alert", "alert", alrt)

	ctx, span := tracer.StartRouteAlert(ctx, alrt)
	defer span.End()

	now := time.Now()
	d.matchSlots(alrt.Labels, func(s *slot) {
		tracing.EventRouteMatched(span, s.opts.Receiver)
		d.groupAlert(ctx, alrt, s)
	})
	d.metrics.processingDuration.Observe(time.Since(now).Seconds())
}

// matchSlots calls visit once for each slot the labels route to. Routes
// sharing a slot share their groups, so an alert is grouped once per slot.
func (d *Dispatcher) matchSlots(lset model.LabelSet, visit func(*slot)) {
	var buf [16]*slot
	seen := buf[:0]
	d.route.match(lset, func(r *Route) {
		if slices.Contains(seen, r.slot) {
			return
		}
		seen = append(seen, r.slot)
		visit(r.slot)
	})
}

func (d *Dispatcher) doMaintenance() {
	for _, s := range d.slots {
		s.groups.Range(func(key, el any) bool {
			ag := el.(*aggrGroup)
			if ag.destroyed() {
				ag.stop()
				deleted := s.groups.CompareAndDelete(key, ag)
				if deleted {
					s.groupsLen.Add(-1)
					d.aggrGroupsNum.Add(-1)
					d.metrics.aggrGroups.Set(float64(d.aggrGroupsNum.Load()))
				}
			}
			return true
		})
	}
}

func (d *Dispatcher) WaitForLoading() {
	<-d.loaded
}

func (d *Dispatcher) LoadingDone() <-chan struct{} {
	return d.loaded
}

// AlertFilter decides whether an alert belongs in a Groups result and returns
// the status to report for it. Groups calls the filter once per alert per
// aggregation group and records the returned status in
// AlertGroup.AlertStatuses, so the same alert may legitimately be reported
// with a different status in different groups.
type AlertFilter func(a *alert.Alert, now time.Time) (alert.AlertStatus, bool)

// AlertGroup represents how alerts exist within an aggrGroup.
type AlertGroup struct {
	Alerts      alert.AlertSlice
	Labels      model.LabelSet
	RouteLabels model.LabelSet
	Receiver    string
	GroupKey    string
	// AggregationID identifies the aggregation of the group. With Labels, it
	// identifies the group, unless routes with the same matchers and receiver
	// differ only in their timings, time intervals or labels.
	AggregationID string
	// AlertStatuses holds the status returned by the AlertFilter for each
	// alert in Alerts, keyed by fingerprint.
	AlertStatuses map[model.Fingerprint]alert.AlertStatus
	// MutedByActiveTimeIntervals and MutedByMuteTimeIntervals hold the names
	// of the time intervals of the group's route that mute it at the time of
	// the Groups call, one per kind. They are computed at query time, like
	// silences and inhibitions, and are both empty if the group is not muted.
	MutedByActiveTimeIntervals []string
	MutedByMuteTimeIntervals   []string
}

// MutedBy returns the names of all the time intervals that mute the group,
// the active ones first. The group is muted if the result is not empty.
func (ag *AlertGroup) MutedBy() []string {
	switch {
	case len(ag.MutedByActiveTimeIntervals) == 0:
		return ag.MutedByMuteTimeIntervals
	case len(ag.MutedByMuteTimeIntervals) == 0:
		return ag.MutedByActiveTimeIntervals
	}
	// The active names alias the route's own slice, so never append to them.
	return slices.Concat(ag.MutedByActiveTimeIntervals, ag.MutedByMuteTimeIntervals)
}

type AlertGroups []*AlertGroup

func (ag AlertGroups) Swap(i, j int) { ag[i], ag[j] = ag[j], ag[i] }
func (ag AlertGroups) Less(i, j int) bool {
	if !ag[i].Labels.Equal(ag[j].Labels) {
		return ag[i].Labels.Before(ag[j].Labels)
	}
	if ag[i].Receiver != ag[j].Receiver {
		return ag[i].Receiver < ag[j].Receiver
	}
	return ag[i].AggregationID < ag[j].AggregationID
}
func (ag AlertGroups) Len() int { return len(ag) }

// Groups returns a slice of AlertGroups from the dispatcher's internal state.
func (d *Dispatcher) Groups(ctx context.Context, routeFilter func(*Route) bool, alertFilter AlertFilter) (AlertGroups, map[model.Fingerprint][]string, error) {
	select {
	case <-ctx.Done():
		return nil, nil, ctx.Err()
	case <-d.LoadingDone():
	}
	groups := AlertGroups{}

	// Keep a list of receivers for an alert to prevent checking each alert
	// again against all routes. The alert has already matched against this
	// route on ingestion.
	receivers := map[model.Fingerprint][]string{}

	now := time.Now()
	for _, s := range d.slots {
		// Include the slot if any of its routes passes the filter.
		if !slices.ContainsFunc(s.routes, routeFilter) {
			continue
		}

		receiver := s.opts.Receiver
		var mutedByActive, mutedByMute []string
		mutedBySet := len(s.opts.ActiveTimeIntervals) == 0 && len(s.opts.MuteTimeIntervals) == 0

		// Make a snapshot of the aggregation groups in each slot to avoid
		// holding sync.Map locks while we process alerts or acquiring leaf locks
		// in the alert store.

		// Preallocate only for populated slots, allowing some room for new
		// groups. Still range when the count is zero: a group may have been
		// published before its count is incremented.
		var snapshot []*aggrGroup
		if n := s.groupsLen.Load(); n > 0 {
			snapshot = make([]*aggrGroup, 0, n+32)
		}
		s.groups.Range(func(_, el any) bool {
			snapshot = append(snapshot, el.(*aggrGroup))
			return true
		})

		// Process the snapshot without holding sync.Map locks
		for _, ag := range snapshot {
			alerts := ag.alerts.List()
			filteredAlerts := make([]*alert.Alert, 0, len(alerts))
			statuses := make(map[model.Fingerprint]alert.AlertStatus, len(alerts))
			for _, a := range alerts {
				status, ok := alertFilter(a, now)
				if !ok {
					continue
				}

				fp := a.Fingerprint()
				statuses[fp] = status
				if r, ok := receivers[fp]; ok {
					// Receivers slice already exists. Add
					// the current receiver to the slice.
					receivers[fp] = append(r, receiver)
				} else {
					// First time we've seen this alert fingerprint.
					// Initialize a new receivers slice.
					receivers[fp] = []string{receiver}
				}

				filteredAlerts = append(filteredAlerts, a)
			}
			if len(filteredAlerts) == 0 {
				continue
			}

			// All groups in a slot share its time intervals. Evaluate them
			// once, only when the slot contributes a group to the response.
			if !mutedBySet {
				var err error
				mutedByActive, mutedByMute, err = notify.MutedByTimeIntervals(d.timeMuter, s.opts.ActiveTimeIntervals, s.opts.MuteTimeIntervals, now)
				if err != nil {
					return nil, nil, fmt.Errorf("failed to compute time interval mutes for route %s: %w", s.aggregation.Key, err)
				}
				mutedBySet = true
			}

			// Compute RouteLabels() only now that the group will be returned:
			// it may render templates on a cache miss, which is wasted work for
			// groups filtered out above.
			alertGroup := &AlertGroup{
				Labels:        ag.labels.LabelSet,
				RouteLabels:   ag.RouteLabels(now),
				Receiver:      receiver,
				GroupKey:      ag.GroupKey(),
				AggregationID: s.aggregation.ID,

				MutedByActiveTimeIntervals: mutedByActive,
				MutedByMuteTimeIntervals:   mutedByMute,
			}
			alertGroup.Alerts = filteredAlerts
			alertGroup.AlertStatuses = statuses

			groups = append(groups, alertGroup)
		}
	}
	sort.Sort(groups)
	for i := range groups {
		sort.Sort(groups[i].Alerts)
	}
	for i := range receivers {
		sort.Strings(receivers[i])
	}

	return groups, receivers, nil
}

// Stop the dispatcher.
func (d *Dispatcher) Stop() {
	if d == nil {
		return
	}
	d.state.Store(DispatcherStateStopped)
	d.cancel()
	d.finished.Wait()
}

// notifyFunc is a function that performs notification for the alert
// with the given fingerprint. It aborts on context cancelation.
// Returns false if notifying failed.
type notifyFunc func(context.Context, ...*alert.Alert) bool

// groupAlert determines in which aggregation group of the slot the alert
// falls and inserts it.
func (d *Dispatcher) groupAlert(ctx context.Context, alrt *alert.Alert, s *slot) {
	_, span := tracer.StartGroupAlert(ctx, alrt, s.opts.Receiver)
	defer span.End()

	now := time.Now()
	fp := s.groupFingerprint(alrt)

	el, loaded := s.groups.Load(fp)
	if loaded {
		ag := el.(*aggrGroup)
		// Try to insert into the aggrgroup.
		// If it's destroyed insert will return false.
		if ag.insert(ctx, alrt) {
			return
		}
	}

	// If we couldn't insert, we need to create a new aggregation group.
	// Since multiple goroutines might be trying to create the same group concurrently
	// we will use the sync map swap to ensure only one of them creates it.

	// If the group does not exist, create it. But check the limit first.
	limit := d.limits.MaxNumberOfAggregationGroups()
	current := int(d.aggrGroupsNum.Load())
	if limit > 0 && current >= limit {
		d.metrics.aggrGroupLimitReached.Inc()
		err := errors.New("too many aggregation groups, cannot create new group for alert")
		message := "Failed to create aggregation group"
		d.logger.Error(message, "err", err.Error(), "groups", current, "limit", limit, "alert", alrt.Name())
		tracing.RecordAggregationGroupLimit(span, err, current, limit)
		return
	}

	ag := newAggrGroup(d.ctx, getGroupLabels(alrt, s, fp), s, d.timeout, d.recorder, d.logger, d.tmpl)
	// Insert the 1st alert in the group before starting the group's run()
	// function, to make sure that when the run() will be executed the 1st
	// alert is already there.
	ag.insert(ctx, alrt)

	retries := 0
	for {
		if loaded {
			// Try to store the new group in the map. If another goroutine has already created the same group, use the existing one.
			swapped := s.groups.CompareAndSwap(fp, el, ag)
			if swapped {
				// Since we swapped the new group in, we need to cancel the old one,
				// as doMaintenance will not be able to find it in the map anymore.
				el.(*aggrGroup).cancel()
				// We swapped the new group in, we can break and start it.
				break
			}
			loaded = false
		} else {
			el, loaded = s.groups.LoadOrStore(fp, ag)
			if !loaded {
				s.groupsLen.Add(1)
				d.aggrGroupsNum.Add(1)
				d.metrics.aggrGroups.Set(float64(d.aggrGroupsNum.Load()))
				// We stored the new group, we can break and start it.
				break
			}
			if el == nil {
				continue
			}
			// we found an existing group, try to insert the alert into it. If it's destroyed, we will retry the whole process with the updated el.
			agExisting := el.(*aggrGroup)
			if agExisting.insert(ctx, alrt) {
				return // if we inserted we return to avoid incrementing the aggrgroup count and starting the group.
			}
		}

		// If we failed to swap, it means another goroutine has created/modified the group
		retries++
		d.metrics.aggrGroupCreationRetries.Inc()
		if retries > 100 {
			// This shouldn't happen - indicates a bug or extreme contention
			d.metrics.aggrGroupCreationGivenUp.Inc()
			d.logger.Error("excessive retries creating aggregation group",
				"fingerprint", fp,
				"route", s.aggregation.Key,
				"alert", alrt.Name(),
				"retries", retries,
			)
			// Give up and accept potential alert loss rather than infinite loop
			return
		}
	}

	tracing.EventAggregationGroupCreated(span, ag.GroupKey(), int(d.aggrGroupsNum.Load()))

	if alrt.StartsAt.Add(ag.opts.GroupWait).Before(now) {
		message := "Alert is old enough for immediate flush, resetting timer to zero"
		ag.logger.Debug(message, "alert", alrt.Name(), "fingerprint", alrt.Fingerprint(), "startsAt", alrt.StartsAt)
		tracing.EventImmediateFlush(span, alrt.StartsAt)
		ag.resetTimer(0)
	}
	// Check dispatcher and alert state to determine if we should run the AG now.
	switch d.state.Load() {
	case DispatcherStateWaitingToStart:
		tracing.EventAggregationGroupWaiting(span)
		d.logger.Debug("Dispatcher still waiting to start")
	case DispatcherStateRunning:
		tracing.EventAggregationGroupStarted(span)
		d.runAG(ag)
	default:
		d.logger.Warn("unknown state detected", "state", "unknown")
	}
}

func (d *Dispatcher) runAG(ag *aggrGroup) {
	if !ag.running.CompareAndSwap(false, true) {
		return // already running
	}
	go ag.run(func(ctx context.Context, alerts ...*alert.Alert) bool {
		_, _, err := d.stage.Exec(ctx, d.logger, alerts...)
		if err != nil {
			logger := d.logger.With("aggrGroup", ag.GroupKey(), "num_alerts", len(alerts), "receiver", ag.opts.Receiver, "err", err)
			if errors.Is(ctx.Err(), context.Canceled) {
				// It is expected for the context to be canceled on
				// configuration reload or shutdown. In this case, the
				// message should only be logged at the debug level.
				logger.Debug("Notify for alerts failed")
			} else {
				logger.Error("Notify for alerts failed")
			}
		}
		return err == nil
	})
}

// getGroupLabels returns a labelset.LabelSet for the group of the alrt inside slot s,
// including a pre-calculated fingerprint.
func getGroupLabels(alrt *alert.Alert, s *slot, fp model.Fingerprint) labelset.LabelSet {
	if s.opts.GroupByAll {
		return labelset.New(alrt.Labels, fp)
	}
	groupLabels := make(model.LabelSet, len(s.groupByNames))
	for _, ln := range s.groupByNames {
		if lv, ok := alrt.Labels[ln]; ok {
			groupLabels[ln] = lv
		}
	}
	return labelset.New(groupLabels, fp)
}

// aggrGroup aggregates alert fingerprints into groups to which a
// common set of routing options applies.
// It emits notifications in the specified intervals.
type aggrGroup struct {
	labels      labelset.LabelSet
	aggregation *Aggregation
	opts        *RouteOpts
	logger      *slog.Logger
	groupKey    string
	matchers    labels.Matchers

	alerts   *store.Alerts
	marker   marker.AlertMarker
	recorder eventrecorder.Recorder
	tmpl     *template.Template
	ctx      context.Context
	cancel   func()
	done     chan struct{}
	next     *time.Timer
	timeout  func(time.Duration) time.Duration
	running  atomic.Bool
	flushIdx uint64

	// routeLabels caches the route labels rendered against the group's current
	// alerts, for the /api/v2/alerts/groups read path. It is rendered lazily and
	// kept up to date with a generation counter rather than a lock, so that
	// invalidation on the hot alert-ingestion path is a single atomic add.
	//
	// routeLabelsGen is bumped by invalidateRouteLabels when an alert is added,
	// deleted, or re-sent with a change templates can observe (see
	// templateInputsChanged). A render is tagged with the generation it saw and
	// is only served while that still matches, so a render that raced an
	// invalidation may be stored but is never served.
	//
	// A render also expires at the earliest EndsAt of the alerts it saw
	// (validUntil), since an alert resolving changes .Status without an insert.
	// If nothing has actually resolved by then (re-sends pushed EndsAt out),
	// RouteLabels keeps the labels and only advances validUntil.
	routeLabels    atomic.Pointer[renderedRouteLabels]
	routeLabelsGen atomic.Uint64

	// groupInfo caches the group snapshot for the event recorder, built on the
	// first recorded event.
	groupInfo atomic.Pointer[eventrecorder.AlertGroup]
}

// renderedRouteLabels is a cached route-label render. See aggrGroup.routeLabels.
type renderedRouteLabels struct {
	gen        uint64 // routeLabelsGen at render time
	renderedAt time.Time
	validUntil time.Time // zero means indefinitely
	labels     model.LabelSet
}

// newAggrGroup returns a new aggregation group.
func newAggrGroup(
	ctx context.Context,
	labels labelset.LabelSet,
	s *slot,
	to func(time.Duration) time.Duration,
	recorder eventrecorder.Recorder,
	logger *slog.Logger,
	tmpl *template.Template,
) *aggrGroup {
	if to == nil {
		to = func(d time.Duration) time.Duration { return d }
	}
	ag := &aggrGroup{
		labels:      labels,
		aggregation: s.aggregation,
		groupKey:    fmt.Sprintf("%s:%s", s.aggregation.Key, labels),
		matchers:    s.matchers,
		opts:        &s.opts,
		timeout:     to,
		alerts:      store.NewAlerts(),
		marker:      marker.NewAlertMarker(),
		recorder:    recorder,
		tmpl:        tmpl,
		done:        make(chan struct{}),
		flushIdx:    1,
	}
	ag.ctx, ag.cancel = context.WithCancel(ctx)
	ag.ctx = notify.WithGroupInfo(ag.ctx, ag.alertGroupInfo)

	ag.logger = logger.With("aggrGroup", ag.GroupKey())

	// Set an initial one-time wait before flushing
	// the first batch of notifications.
	ag.next = time.NewTimer(ag.opts.GroupWait)

	return ag
}

func (ag *aggrGroup) fingerprint() model.Fingerprint {
	return ag.labels.Fingerprint()
}

// GroupKey returns the key built from the route and immutable group labels.
// Note that multiple aggregation groups can have the same key.
func (ag *aggrGroup) GroupKey() string {
	return ag.groupKey
}

func (ag *aggrGroup) String() string {
	return ag.GroupKey()
}

// renderRouteLabels renders the route's labels as templates against the given
// alerts and the group's data. A route label value may be a template, so this
// allows it to reference group labels, other route labels, etc.
func (ag *aggrGroup) renderRouteLabels(alerts ...*alert.Alert) model.LabelSet {
	// Nothing to render when the route has no labels (the common case) or there
	// is no template engine. Skip building template data, which is O(n_alerts).
	if len(ag.opts.Labels) == 0 || ag.tmpl == nil {
		return model.LabelSet{}
	}

	renderedRouteLabels := make(model.LabelSet, len(ag.opts.Labels))

	// The notification reason is not available to route labels and is passed as ReasonUnknown.
	data := ag.tmpl.Data(ag.opts.Receiver, ag.labels.LabelSet, ag.opts.Labels, notify.ReasonUnknown.String(), alerts...)
	data.GroupKey = ag.groupKey
	data.Aggregation = ag.aggregation.ID

	logger := ag.logger.With("data", data)

	// Render every label through a single shared resolver so a label that
	// cross-references another (via {{ routeLabels "x" }}) reuses the rendered
	// value instead of re-rendering it per loop iteration.
	render := ag.tmpl.RouteLabelRenderer(data)
	for label, value := range ag.opts.Labels {
		if rendered, err := render(string(label)); err == nil {
			renderedRouteLabels[label] = model.LabelValue(rendered)
			logger.Debug("rendered route label", "label", label, "value", rendered)
		} else {
			logger.Error("failed to render route label", "label", label, "value", string(value), "err", err)
		}
	}

	return renderedRouteLabels
}

// RouteLabels returns the route labels rendered against the group's alerts as
// of now, caching the result. Reads and cache updates are lock-free. The cache
// is invalidated by invalidateRouteLabels and expires when one of the alerts it
// was rendered against resolves.
//
// Concurrent callers that all miss may render redundantly; that is acceptable
// because the only caller is the (cold) /alerts/groups API path. What must not
// happen — serving a render that predates an invalidation — is prevented by the
// generation tag.
func (ag *aggrGroup) RouteLabels(now time.Time) model.LabelSet {
	// Load the cached value before the generation: if an invalidation happens
	// between these two loads, we read the newer generation and treat the cache
	// as a miss, which is safe. (Loading gen first could let us pair an old gen
	// with a value cached for that gen and wrongly accept a stale render.)
	cached := ag.routeLabels.Load()
	gen := ag.routeLabelsGen.Load()
	current := cached != nil && cached.gen == gen
	if current && (cached.validUntil.IsZero() || now.Before(cached.validUntil)) {
		return cached.labels
	}

	alerts := ag.alerts.List()

	if current && !resolvedBetween(alerts, cached.renderedAt, now) {
		// Expired, but nothing resolved since the render (re-sends extended
		// EndsAt): keep the labels, only advance validUntil. renderedAt stays
		// so the next expiry checks the whole window since the render.
		ag.routeLabels.Store(&renderedRouteLabels{
			gen:        gen,
			renderedAt: cached.renderedAt,
			validUntil: nextResolution(alerts, now),
			labels:     cached.labels,
		})
		return cached.labels
	}

	var labels model.LabelSet
	if len(alerts) == 0 {
		// Nothing to render against: e.g. all alerts resolved and deleted and
		// the group is awaiting GC. Rendering route-label templates that
		// reference .Alerts against an empty set would only log errors, and
		// empty groups are excluded from the API response anyway.
		labels = model.LabelSet{}
	} else {
		labels = ag.renderRouteLabels(alerts...)
	}

	// Tag the render with the generation we observed before reading the alerts.
	// If an invalidation raced this render, gen is already stale, so the next
	// reader will see the mismatch and re-render rather than serve stale labels.
	ag.routeLabels.Store(&renderedRouteLabels{
		gen:        gen,
		renderedAt: now,
		validUntil: nextResolution(alerts, now),
		labels:     labels,
	})
	return labels
}

// resolvedBetween reports whether any alert has an EndsAt in (since, now], i.e.
// may have resolved in that window without an insert. A re-send that changes
// the status, or the EndsAt of a resolved alert, bumps the generation (see
// templateInputsChanged), so under an unchanged generation this is exact.
func resolvedBetween(alerts []*alert.Alert, since, now time.Time) bool {
	for _, a := range alerts {
		if a.EndsAt.After(since) && !a.EndsAt.After(now) {
			return true
		}
	}
	return false
}

// nextResolution returns the earliest EndsAt after now, or the zero time if
// there is none. Until then no alert status can change without an insert or
// a delete.
func nextResolution(alerts []*alert.Alert, now time.Time) time.Time {
	var next time.Time
	for _, a := range alerts {
		if a.EndsAt.IsZero() || !a.EndsAt.After(now) {
			continue
		}
		if next.IsZero() || a.EndsAt.Before(next) {
			next = a.EndsAt
		}
	}
	return next
}

// templateInputsChanged reports whether cur, replacing prev for the same
// fingerprint, differs in something route label templates can observe:
// annotations, StartsAt, GeneratorURL, resolved status at now and, once
// resolved, EndsAt. The EndsAt of a firing alert is not compared: clients
// extend it on every re-send and templates cannot see it.
func templateInputsChanged(prev, cur *alert.Alert, now time.Time) bool {
	if resolved := cur.ResolvedAt(now); resolved != prev.ResolvedAt(now) || (resolved && !prev.EndsAt.Equal(cur.EndsAt)) {
		return true
	}
	return !prev.StartsAt.Equal(cur.StartsAt) ||
		prev.GeneratorURL != cur.GeneratorURL ||
		!prev.Annotations.Equal(cur.Annotations)
}

// invalidateRouteLabels marks the cached route labels stale. It must be called
// after the group's alert set has changed and the change is visible via
// ag.alerts, so that any render still in flight is tagged with a generation
// older than this one and will not be served.
func (ag *aggrGroup) invalidateRouteLabels() {
	ag.routeLabelsGen.Add(1)
}

func (ag *aggrGroup) run(nf notifyFunc) {
	defer close(ag.done)
	defer ag.next.Stop()

	for {
		select {
		case now := <-ag.next.C:
			// Give the notifications time until the next flush to
			// finish before terminating them.
			ctx, cancel := context.WithTimeout(ag.ctx, ag.timeout(ag.opts.GroupInterval))

			// The now time we retrieve from the ticker is the only reliable
			// point of time reference for the subsequent notification pipeline.
			// Calculating the current time directly is prone to flaky behavior,
			// which usually only becomes apparent in tests.
			ctx = notify.WithNow(ctx, now)

			// Populate context with information needed along the pipeline.
			ctx = notify.WithGroupKey(ctx, ag.GroupKey())
			ctx = notify.WithGroupLabels(ctx, ag.labels.LabelSet)
			ctx = notify.WithRouteLabels(ctx, ag.opts.Labels)
			ctx = notify.WithReceiverName(ctx, ag.opts.Receiver)
			ctx = notify.WithRepeatInterval(ctx, ag.opts.RepeatInterval)
			ctx = notify.WithMuteTimeIntervals(ctx, ag.opts.MuteTimeIntervals)
			ctx = notify.WithActiveTimeIntervals(ctx, ag.opts.ActiveTimeIntervals)
			ctx = notify.WithAggregationID(ctx, ag.aggregation.ID)
			ctx = notify.WithFlushID(ctx, ag.flushIdx)
			ctx = marker.WithContext(ctx, ag.marker)

			ag.flushIdx++

			// Wait the configured interval before calling flush again.
			ag.resetTimer(ag.opts.GroupInterval)

			ag.flush(func(alerts ...*alert.Alert) bool {
				ctx, span := tracer.StartAggregationGroupFlush(ctx, ag.GroupKey(), len(alerts))
				defer span.End()

				// Render route labels against the batch of alerts that we are
				// about to notify about.
				ctx = notify.WithRouteLabels(ctx, ag.renderRouteLabels(alerts...))

				success := nf(ctx, alerts...)
				if !success {
					tracing.SetErrorStatus(span, "notification failed")
				}
				return success
			})

			cancel()

			// If destroyed, exit: this particular alert group won't be used anymore.
			if ag.destroyed() {
				return
			}

		case <-ag.ctx.Done():
			return
		}
	}
}

func (ag *aggrGroup) stop() {
	// Calling cancel will terminate all in-process notifications
	// and the run() loop.
	ag.cancel()
	<-ag.done
}

// resetTimer resets the timer for the AG.
func (ag *aggrGroup) resetTimer(t time.Duration) {
	ag.next.Reset(t)
}

// insert inserts the alert into the aggregation group.
// Returns false if the aggregation group has been destroyed.
func (ag *aggrGroup) insert(ctx context.Context, alrt *alert.Alert) bool {
	_, span := tracer.StartAggregationGroupInsert(ctx, alrt, ag.GroupKey())
	defer span.End()
	prev, err := ag.alerts.Swap(alrt)
	if err != nil {
		if errors.Is(err, store.ErrDestroyed) {
			return false
		}
		message := "error on set alert"
		tracing.RecordErrorWithStatus(span, message, err)
		ag.logger.Error(message, "err", err)
	} else {
		ag.recorder.RecordEvent(ctx, func() eventrecorder.EventData {
			return eventrecorder.NewAlertGroupedEvent(ag.alertGroupInfo(), eventrecorder.NewGroupedAlert(alrt))
		})
		// The alert is already visible via ag.alerts. A re-send of a known
		// fingerprint (the common case while an alert keeps firing) only
		// invalidates if something templates can observe changed.
		if prev == nil || templateInputsChanged(prev, alrt, time.Now()) {
			ag.invalidateRouteLabels()
		}
	}
	return true
}

func (ag *aggrGroup) empty() bool {
	return ag.alerts.Empty()
}

func (ag *aggrGroup) destroyed() bool {
	return ag.alerts.Destroyed()
}

// flush sends notifications for all new alerts.
func (ag *aggrGroup) flush(notify func(...*alert.Alert) bool) {
	if ag.empty() {
		return
	}

	var (
		alerts        = ag.alerts.List()
		alertsSlice   = make(alert.AlertSlice, 0, len(alerts))
		resolvedSlice = make(alert.AlertSlice, 0, len(alerts))
		now           = time.Now()
	)
	for _, alrt := range alerts {
		_ = alrt.NotificationHash()
		a := alrt.Clone()
		// Ensure that alerts don't resolve as time move forwards.
		if a.ResolvedAt(now) {
			resolvedSlice = append(resolvedSlice, &a)
		} else {
			a.EndsAt = time.Time{}
		}
		alertsSlice = append(alertsSlice, &a)
	}
	sort.Stable(alertsSlice)

	ag.logger.Debug("flushing", "numAlerts", len(alertsSlice), "alerts", alertsSlice)

	if notify(alertsSlice...) {
		ag.recordResolvedEvents(resolvedSlice)

		// Delete all resolved alerts as we just sent a notification for them,
		// and we don't want to send another one. However, we need to make sure
		// that each resolved alert has not fired again during the flush as then
		// we would delete an active alert thinking it was resolved.
		// Since we are passing DestroyIfEmpty=true the group will be marked as
		// destroyed if there are no more alerts after the deletion.
		if err := ag.alerts.DeleteIfNotModified(resolvedSlice, true); err != nil {
			ag.logger.Error("error on delete alerts", "err", err)
		} else {
			if len(resolvedSlice) > 0 {
				// The alert set changed; the deletion is already visible via
				// ag.alerts.
				ag.invalidateRouteLabels()
			}
			// Delete markers for resolved alerts that are not in the store.
			for _, alrt := range resolvedSlice {
				_, err := ag.alerts.Get(alrt.Fingerprint())
				if errors.Is(err, store.ErrNotFound) {
					ag.marker.Delete(alrt.Fingerprint())
				}
			}
		}
	}
}

func (ag *aggrGroup) recordResolvedEvents(resolved alert.AlertSlice) {
	if len(resolved) == 0 {
		return
	}
	for _, a := range resolved {
		ag.recorder.RecordEvent(ag.ctx, func() eventrecorder.EventData {
			return eventrecorder.NewAlertResolvedEvent(ag.alertGroupInfo(), eventrecorder.NewGroupedAlert(a))
		})
	}
}

func (ag *aggrGroup) alertGroupInfo() eventrecorder.AlertGroup {
	if info := ag.groupInfo.Load(); info != nil {
		return *info
	}
	var id string
	if u, err := uuid.NewRandom(); err == nil {
		id = u.String()
	}
	info := eventrecorder.NewAlertGroup(
		ag.GroupKey(), ag.labels.LabelSet, notify.Key(ag.GroupKey()).Hash(), ag.opts.Receiver, ag.matchers, id, ag.aggregation.ID,
	)
	if ag.groupInfo.CompareAndSwap(nil, &info) {
		return info
	}
	return *ag.groupInfo.Load()
}

type nilLimits struct{}

func (n nilLimits) MaxNumberOfAggregationGroups() int { return 0 }
