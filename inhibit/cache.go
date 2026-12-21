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
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/prometheus/common/model"

	"github.com/prometheus/alertmanager/alert"
	amcommoncfg "github.com/prometheus/alertmanager/config/common"
)

// constraint is one equality requirement of a rule: label src on the source
// alert must equal label tgt on the target. Slot is the synthetic key name:
// identity constraints use the label name, pair constraints their source name
// with a numeric suffix on collision ("#2", "#3", and so on; internal; never
// surfaced in alerts or events). A label missing from an alert is skipped
// when building the key, as in #5809; alerts carry no empty values, so
// grouping is unchanged.
type constraint struct {
	slot model.LabelName
	src  model.LabelName
	tgt  model.LabelName
}

// constraintsFor builds the ordered constraint list: equal labels first
// (sorted), then pairs in config order.
func constraintsFor(equal []model.LabelName, pairs []amcommoncfg.LabelPair) []constraint {
	constraints := make([]constraint, 0, len(equal)+len(pairs))
	usedSlots := make(map[model.LabelName]struct{}, len(equal)+len(pairs))

	for _, name := range equal {
		// A duplicated equal entry re-uses its slot and cannot collide.
		constraints = append(constraints, constraint{slot: name, src: name, tgt: name})
		usedSlots[name] = struct{}{}
	}

	for _, p := range pairs {
		src := string(p.SourceLabel)
		slot := p.SourceLabel
		for n := 2; ; n++ {
			if _, used := usedSlots[slot]; !used {
				break
			}
			slot = model.LabelName(src + "#" + strconv.Itoa(n))
		}
		usedSlots[slot] = struct{}{}
		constraints = append(constraints, constraint{slot: slot, src: p.SourceLabel, tgt: p.TargetLabel})
	}

	return constraints
}

// FNV-1a hashing, replicating the unexported helpers of the prometheus/common
// model package (model/fnv.go) inline so pair-rule index keys can be computed
// without allocating an intermediate LabelSet. Only the pair path uses this;
// identity-only rules keep the standard FingerprintForLabels fast path, so the
// legacy byte-identical fingerprint does not depend on this replication.
const (
	fnvOffset64   = 14695981039346656037
	fnvPrime64    = 1099511628211
	separatorByte = byte(255) // model.SeparatorByte
)

func fnvAdd(h uint64, s string) uint64 {
	for i := 0; i < len(s); i++ {
		h ^= uint64(s[i])
		h *= fnvPrime64
	}
	return h
}

func fnvAddByte(h uint64, b byte) uint64 {
	h ^= uint64(b)
	h *= fnvPrime64
	return h
}

// cache holds the runtime state of an inhibit rule; all mutable state is
// guarded by the single RWMutex (never held across callbacks).
type cache struct {
	// Ordered constraint list (equal labels first, then pairs); see constraint.
	constraints []constraint
	// equalNames is the sorted, deduplicated identity names, for the
	// allocation-free FingerprintForLabels path used when the rule has no pairs.
	equalNames []model.LabelName
	// hasPairs reports whether the rule carries any equal_pairs entry.
	hasPairs bool

	mtx sync.RWMutex
	// alerts is the map of alerts that match the source matchers of the inhibit rule.
	alerts map[model.Fingerprint]*alert.Alert
	// Index-key fingerprint to the source alert fingerprints stored under
	// it (see fingerprintSource).
	index map[model.Fingerprint]model.FingerprintSet
}

func newCache(equal []model.LabelName, pairs []amcommoncfg.LabelPair) *cache {
	equalNames := slices.Compact(slices.Sorted(slices.Values(equal)))
	// The constraint list is only read by the pair fingerprint path; identity
	// -only rules use equalNames, so skip building it (and its slot map).
	hasPairs := len(pairs) > 0
	var constraints []constraint
	if hasPairs {
		constraints = constraintsFor(equalNames, pairs)
	}
	return &cache{
		constraints: constraints,
		equalNames:  equalNames,
		hasPairs:    hasPairs,
		alerts:      make(map[model.Fingerprint]*alert.Alert),
		index:       make(map[model.Fingerprint]model.FingerprintSet),
	}
}

// fingerprintSource projects a source alert onto the index key. Identity-only
// rules use FingerprintForLabels (byte-identical to the equal-label
// fingerprint); pair rules hash each constraint's source value into its slot
// with the inline FNV, allocating nothing.
func (c *cache) fingerprintSource(lset model.LabelSet) model.Fingerprint {
	if !c.hasPairs {
		return lset.FingerprintForLabels(c.equalNames...)
	}
	sum := uint64(fnvOffset64)
	for _, ct := range c.constraints {
		v, ok := lset[ct.src]
		if !ok {
			continue
		}
		sum = fnvAdd(sum, string(ct.slot))
		sum = fnvAddByte(sum, separatorByte)
		sum = fnvAdd(sum, string(v))
		sum = fnvAddByte(sum, separatorByte)
	}
	return model.Fingerprint(sum)
}

// fingerprintTarget projects a target label set onto the index key for
// probing, mirroring fingerprintSource with each constraint's target label.
func (c *cache) fingerprintTarget(lset model.LabelSet) model.Fingerprint {
	if !c.hasPairs {
		return lset.FingerprintForLabels(c.equalNames...)
	}
	sum := uint64(fnvOffset64)
	for _, ct := range c.constraints {
		v, ok := lset[ct.tgt]
		if !ok {
			continue
		}
		sum = fnvAdd(sum, string(ct.slot))
		sum = fnvAddByte(sum, separatorByte)
		sum = fnvAdd(sum, string(v))
		sum = fnvAddByte(sum, separatorByte)
	}
	return model.Fingerprint(sum)
}

// set adds or replaces the given source alert.
func (c *cache) set(a *alert.Alert) {
	fp := a.Fingerprint()
	// The identity branch is inlined here (as in find and gc) so the
	// no-pairs hot path keeps the same call graph as the FingerprintForLabels
	// fast path it mirrors; fingerprintSource/Target stay as the named
	// entry points for tests.
	var key model.Fingerprint
	if !c.hasPairs {
		key = a.Labels.FingerprintForLabels(c.equalNames...)
	} else {
		key = c.fingerprintSource(a.Labels)
	}

	c.mtx.Lock()
	defer c.mtx.Unlock()

	c.alerts[fp] = a
	set, ok := c.index[key]
	if !ok {
		set = model.FingerprintSet{}
		c.index[key] = set
	}
	set[fp] = struct{}{}
}

// find returns a cached source alert whose projected key matches the target
// label set, is active at now, and satisfies match. Projected keys are equal
// iff every constraint holds.
func (c *cache) find(lset model.LabelSet, now time.Time, match func(*alert.Alert) bool) (model.Fingerprint, bool) {
	var key model.Fingerprint
	if !c.hasPairs {
		key = lset.FingerprintForLabels(c.equalNames...)
	} else {
		key = c.fingerprintTarget(lset)
	}

	c.mtx.RLock()
	defer c.mtx.RUnlock()

	for fp := range c.index[key] {
		a := c.alerts[fp]
		if a.ResolvedAt(now) {
			continue
		}
		if !match(a) {
			continue
		}
		return fp, true
	}

	return model.Fingerprint(0), false
}

func (c *cache) run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			c.gc()
		}
	}
}

func (c *cache) gc() {
	c.mtx.Lock()
	defer c.mtx.Unlock()

	for fp, a := range c.alerts {
		if !a.Resolved() {
			continue
		}
		delete(c.alerts, fp)

		// Re-derive the key the way set does, or entries get orphaned.
		var key model.Fingerprint
		if !c.hasPairs {
			key = a.Labels.FingerprintForLabels(c.equalNames...)
		} else {
			key = c.fingerprintSource(a.Labels)
		}
		set := c.index[key]
		delete(set, fp)
		if len(set) == 0 {
			delete(c.index, key)
		}
	}
}
