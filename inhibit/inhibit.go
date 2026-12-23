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

package inhibit

import (
	"context"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/oklog/run"
	"github.com/prometheus/common/model"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/prometheus/alertmanager/alert"
	amcommoncfg "github.com/prometheus/alertmanager/config/common"
	"github.com/prometheus/alertmanager/eventrecorder"
	"github.com/prometheus/alertmanager/labelset"
	"github.com/prometheus/alertmanager/marker"
	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/alertmanager/provider"
	"github.com/prometheus/alertmanager/tracing"
)

var tracer = tracing.NewTracer("github.com/prometheus/alertmanager/inhibit")

// An Inhibitor determines whether a given label set is muted based on the
// currently active alerts and a set of inhibition rules. It implements the
// Muter interface.
type Inhibitor struct {
	alerts     provider.Alerts
	rules      []*InhibitRule
	logger     *slog.Logger
	propagator propagation.TextMapPropagator
	recorder   eventrecorder.Recorder

	mtx             sync.RWMutex
	loadingFinished sync.WaitGroup
	cancel          func()
}

// NewInhibitor returns a new Inhibitor.
func NewInhibitor(ap provider.Alerts, rs []amcommoncfg.InhibitRule, logger *slog.Logger, recorder eventrecorder.Recorder) *Inhibitor {
	ih := &Inhibitor{
		alerts:     ap,
		logger:     logger,
		propagator: otel.GetTextMapPropagator(),
		recorder:   recorder,
	}

	ih.loadingFinished.Add(1)
	ruleNames := make(map[string]struct{})
	for i, cr := range rs {
		if _, ok := ruleNames[cr.Name]; ok {
			ih.logger.Debug("duplicate inhibition rule name", "index", i, "name", cr.Name)
		}

		r := NewInhibitRule(cr)
		ih.rules = append(ih.rules, r)

		if cr.Name != "" {
			ruleNames[cr.Name] = struct{}{}
		}
	}
	return ih
}

func (ih *Inhibitor) run(ctx context.Context) {
	initalAlerts, its := ih.alerts.SlurpAndSubscribe("inhibitor", 1)
	it := its[0]
	defer it.Close()

	for _, a := range initalAlerts {
		ih.processAlert(ctx, a)
	}

	ih.loadingFinished.Done()

	for {
		select {
		case <-ctx.Done():
			return
		case a := <-it.Next():
			if err := it.Err(); err != nil {
				ih.logger.Error("Error iterating alerts", "err", err)
				continue
			}
			traceCtx := context.Background()
			if a.Header != nil {
				traceCtx = ih.propagator.Extract(traceCtx, propagation.MapCarrier(a.Header))
			}
			ih.processAlert(traceCtx, a.Data)
		}
	}
}

func (ih *Inhibitor) processAlert(ctx context.Context, a *alert.Alert) {
	_, span := tracer.StartInhibitorProcessAlert(ctx, a)
	defer span.End()

	// Update the inhibition rules' cache.
	for _, r := range ih.rules {
		if r.SourceMatchers.Matches(a.Labels) {
			tracing.EventInhibitRuleSourceMatched(span, r.Name)
			r.cache.set(a)
		}
	}
}

func (ih *Inhibitor) WaitForLoading() {
	ih.loadingFinished.Wait()
}

// Run the Inhibitor's background processing.
func (ih *Inhibitor) Run() {
	var (
		g   run.Group
		ctx context.Context
	)

	ih.mtx.Lock()
	ctx, ih.cancel = context.WithCancel(context.Background())
	ih.mtx.Unlock()
	runCtx, runCancel := context.WithCancel(ctx)

	for _, rule := range ih.rules {
		go rule.cache.run(runCtx, 15*time.Minute)
	}

	g.Add(func() error {
		ih.run(runCtx)
		return nil
	}, func(err error) {
		runCancel()
	})

	if err := g.Run(); err != nil {
		ih.logger.Warn("error running inhibitor", "err", err)
	}
}

// Stop the Inhibitor's background processing.
func (ih *Inhibitor) Stop() {
	if ih == nil {
		return
	}

	ih.mtx.RLock()
	defer ih.mtx.RUnlock()
	if ih.cancel != nil {
		ih.cancel()
	}
}

// Mutes returns true iff the given label set is muted.  It implements the
// Muter interface. Receiver-scoped rules need a receiver; use ForReceiver.
func (ih *Inhibitor) Mutes(ctx context.Context, lset labelset.LabelSet) bool {
	return ih.mutes(ctx, lset, nil)
}

// ReceiverInhibitor is an Inhibitor bound to one receiver's labels; it implements Muter.
type ReceiverInhibitor struct {
	ih     *Inhibitor
	labels model.LabelSet
}

// ForReceiver returns a Muter that also applies rules whose receiver matchers match receiverLabels.
func (ih *Inhibitor) ForReceiver(receiverLabels map[string]string) *ReceiverInhibitor {
	ls := make(model.LabelSet, len(receiverLabels))
	for k, v := range receiverLabels {
		ls[model.LabelName(k)] = model.LabelValue(v)
	}
	return &ReceiverInhibitor{ih: ih, labels: ls}
}

// Mutes returns true iff the given label set is muted for the receiver.
func (ri *ReceiverInhibitor) Mutes(ctx context.Context, lset labelset.LabelSet) bool {
	return ri.ih.mutes(ctx, lset, ri.labels)
}

// mutes skips receiver-scoped rules when receiverLabels is nil, as no receiver is known.
func (ih *Inhibitor) mutes(ctx context.Context, lset labelset.LabelSet, receiverLabels model.LabelSet) bool {
	fp := lset.Fingerprint()

	_, span := tracer.StartInhibitorMutes(ctx, fp)
	defer span.End()

	var inhibitedBy []string
	defer func() {
		// Get the marker from context and set the inhibited alerts on it if any.
		m, ok := marker.FromContext(ctx)
		if ok {
			m.SetInhibited(fp, inhibitedBy)
		}
	}()

	now := time.Now()
	for _, r := range ih.rules {
		if len(r.ReceiverMatchers) > 0 && (receiverLabels == nil || !r.ReceiverMatchers.Matches(receiverLabels)) {
			continue
		}
		if !r.TargetMatchers.Matches(lset.LabelSet) {
			// If target side of rule doesn't match, we don't need to look any further.
			continue
		}
		tracing.EventInhibitRuleTargetMatched(span, r.Name)
		// If we are here, the target side matches. If the source side matches, too, we
		// need to exclude inhibiting alerts for which the same is true.
		if inhibitedByFP, eq := r.hasEqual(lset.LabelSet, r.SourceMatchers.Matches(lset.LabelSet), now); eq {
			inhibitedBy = append(inhibitedBy, inhibitedByFP.String())
			tracing.EventInhibited(span, inhibitedByFP)
			ih.recorder.RecordEvent(ctx, func() eventrecorder.EventData {
				return eventrecorder.NewInhibitionMutedAlertEvent(
					r.event,
					fp, lset.LabelSet,
					[]model.Fingerprint{inhibitedByFP},
					string(receiverLabels["name"]),
				)
			})
			return true
		}
	}
	tracing.EventNotInhibited(span)

	return false
}

// An InhibitRule specifies that a class of (source) alerts should inhibit
// notifications for another class of (target) alerts if all specified matching
// labels are equal between the two alerts. This may be used to inhibit alerts
// from sending notifications if their meaning is logically a subset of a
// higher-level alert.
type InhibitRule struct {
	// Name is an optional name for the inhibition rule.
	Name string
	// The set of Filters which define the group of source alerts (which inhibit
	// the target alerts).
	SourceMatchers labels.Matchers
	// The set of Filters which define the group of target alerts (which are
	// inhibited by the source alerts).
	TargetMatchers labels.Matchers
	// The label names whose values need to be identical in source and target
	// alerts in order for the inhibition to take effect, sorted.
	Equal []model.LabelName
	// Filters on receiver labels that limit the rule to some receivers; empty means all.
	ReceiverMatchers labels.Matchers

	// Cache of alerts matching source labels.
	cache *cache
	// Snapshot of the rule for the event recorder.
	event []eventrecorder.InhibitRule
}

// NewInhibitRule returns a new InhibitRule based on a configuration definition.
func NewInhibitRule(cr amcommoncfg.InhibitRule) *InhibitRule {
	var (
		sourcem labels.Matchers
		targetm labels.Matchers
	)

	// cr.SourceMatch will be deprecated. This for loop appends regex matchers.
	for ln, lv := range cr.SourceMatch {
		matcher, err := labels.NewMatcher(labels.MatchEqual, ln, lv)
		if err != nil {
			// This error must not happen because the config already validates the yaml.
			panic(err)
		}
		sourcem = append(sourcem, matcher)
	}
	// cr.SourceMatchRE will be deprecated. This for loop appends regex matchers.
	for ln, lv := range cr.SourceMatchRE {
		matcher, err := labels.NewMatcher(labels.MatchRegexp, ln, lv.String())
		if err != nil {
			// This error must not happen because the config already validates the yaml.
			panic(err)
		}
		sourcem = append(sourcem, matcher)
	}
	// We append the new-style matchers. This can be simplified once the deprecated matcher syntax is removed.
	sourcem = append(sourcem, cr.SourceMatchers...)

	// cr.TargetMatch will be deprecated. This for loop appends regex matchers.
	for ln, lv := range cr.TargetMatch {
		matcher, err := labels.NewMatcher(labels.MatchEqual, ln, lv)
		if err != nil {
			// This error must not happen because the config already validates the yaml.
			panic(err)
		}
		targetm = append(targetm, matcher)
	}
	// cr.TargetMatchRE will be deprecated. This for loop appends regex matchers.
	for ln, lv := range cr.TargetMatchRE {
		matcher, err := labels.NewMatcher(labels.MatchRegexp, ln, lv.String())
		if err != nil {
			// This error must not happen because the config already validates the yaml.
			panic(err)
		}
		targetm = append(targetm, matcher)
	}
	// We append the new-style matchers. This can be simplified once the deprecated matcher syntax is removed.
	targetm = append(targetm, cr.TargetMatchers...)

	equal := make([]model.LabelName, len(cr.Equal))
	for i, ln := range cr.Equal {
		equal[i] = model.LabelName(ln)
	}
	slices.Sort(equal)
	equal = slices.Compact(equal)

	return &InhibitRule{
		Name:             cr.Name,
		SourceMatchers:   sourcem,
		TargetMatchers:   targetm,
		Equal:            equal,
		ReceiverMatchers: labels.Matchers(cr.ReceiverMatchers),
		cache:            newCache(equal),
		event:            []eventrecorder.InhibitRule{eventrecorder.NewInhibitRule(cr.Name, sourcem, targetm, equal)},
	}
}

// hasEqual checks whether the source cache contains alerts matching the equal
// labels for the given label set. If so, the fingerprint of one of those alerts
// is returned. If excludeTwoSidedMatch is true, alerts that match both the
// source and the target side of the rule are disregarded.
func (r *InhibitRule) hasEqual(lset model.LabelSet, excludeTwoSidedMatch bool, now time.Time) (model.Fingerprint, bool) {
	return r.cache.find(lset, now, func(a *alert.Alert) bool {
		return !excludeTwoSidedMatch || !r.TargetMatchers.Matches(a.Labels)
	})
}
