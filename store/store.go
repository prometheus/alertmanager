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

package store

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/prometheus/common/model"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/limit"
)

// ErrLimited is returned if a Store has reached the per-alert limit.
var ErrLimited = errors.New("alert limited")

// ErrNotFound is returned if a Store cannot find the Alert.
var ErrNotFound = errors.New("alert not found")

// ErrDestroyed is returned if a Store has been destroyed.
var ErrDestroyed = errors.New("alert store destroyed")

// Alerts provides lock-coordinated to an in-memory map of alerts, keyed by
// their fingerprint. Resolved alerts are removed from the map based on
// gcInterval. An optional callback can be set which receives a slice of all
// resolved alerts that have been removed.
type Alerts struct {
	sync.Mutex
	alerts        map[model.Fingerprint]*alert.Alert
	gcCallback    func([]*alert.Alert)
	limits        map[string]*limit.Bucket[model.Fingerprint]
	perAlertLimit int
	destroyed     bool
}

// NewAlerts returns a new Alerts struct.
func NewAlerts() *Alerts {
	a := &Alerts{
		alerts:        make(map[model.Fingerprint]*alert.Alert),
		gcCallback:    func(_ []*alert.Alert) {},
		perAlertLimit: 0,
	}

	return a
}

// WithPerAlertLimit sets the per-alert limit for the Alerts struct.
func (a *Alerts) WithPerAlertLimit(lim int) *Alerts {
	a.Lock()
	defer a.Unlock()

	a.limits = make(map[string]*limit.Bucket[model.Fingerprint])
	a.perAlertLimit = lim

	return a
}

// SetGCCallback sets a GC callback to be executed after each GC.
func (a *Alerts) SetGCCallback(cb func([]*alert.Alert)) {
	a.Lock()
	defer a.Unlock()

	a.gcCallback = cb
}

// Run starts the GC loop. The interval must be greater than zero; if not, the function will panic.
// Note: This is only used by inhibitor currently and potentially can be removed later.
func (a *Alerts) Run(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.GC()
		}
	}
}

// GC deletes resolved alerts and returns them.
func (a *Alerts) GC() (deleted []*alert.Alert) {
	// Remove stale alert limit buckets.
	a.gcLimitBuckets()

	// Delete resolved alerts.
	deleted = a.gcAlerts()

	// Execute GC callback if needed.
	if len(deleted) > 0 {
		a.gcCallback(deleted)
	}

	return deleted
}

// gcAlerts deletes resolved alerts and returns a copy of them.
func (a *Alerts) gcAlerts() (deleted []*alert.Alert) {
	a.Lock()
	defer a.Unlock()
	for fp, alrt := range a.alerts {
		if alrt.Resolved() {
			deleted = append(deleted, alrt)
			delete(a.alerts, fp)
		}
	}
	return deleted
}

// gcLimitBuckets removes stale alert limit buckets.
func (a *Alerts) gcLimitBuckets() {
	a.Lock()
	defer a.Unlock()

	for alertName, bucket := range a.limits {
		if bucket.IsStale() {
			delete(a.limits, alertName)
		}
	}
}

// BatchTx provides locked access to Alerts across multiple operations within a
// single Batch call. It must not be used concurrently or after Batch returns.
type BatchTx struct {
	alerts *Alerts
}

// Batch executes fn while holding the store mutex once for the entire batch.
func (a *Alerts) Batch(fn func(tx *BatchTx)) {
	a.Lock()
	defer a.Unlock()

	fn(&BatchTx{alerts: a})
}

// Get returns the Alert with the matching fingerprint, or ErrNotFound.
func (tx *BatchTx) Get(fp model.Fingerprint) (*alert.Alert, error) {
	return tx.alerts.get(fp)
}

// Set unconditionally sets the alert in memory.
func (tx *BatchTx) Set(alrt *alert.Alert) error {
	_, err := tx.Swap(alrt)
	return err
}

// Swap unconditionally sets the alert in memory, like Set, and returns the
// alert it replaced, or nil if no alert with the same fingerprint was stored.
func (tx *BatchTx) Swap(alrt *alert.Alert) (*alert.Alert, error) {
	return tx.alerts.swap(alrt)
}

// Get returns the Alert with the matching fingerprint, or an error if it is
// not found.
func (a *Alerts) Get(fp model.Fingerprint) (*alert.Alert, error) {
	a.Lock()
	defer a.Unlock()

	return a.get(fp)
}

func (a *Alerts) get(fp model.Fingerprint) (*alert.Alert, error) {
	alrt, prs := a.alerts[fp]
	if !prs {
		return nil, ErrNotFound
	}
	return alrt, nil
}

// Set unconditionally sets the alert in memory.
func (a *Alerts) Set(alrt *alert.Alert) error {
	_, err := a.Swap(alrt)
	return err
}

// Swap unconditionally sets the alert in memory, like Set, and returns the
// alert it replaced, or nil if no alert with the same fingerprint was stored.
func (a *Alerts) Swap(alrt *alert.Alert) (*alert.Alert, error) {
	a.Lock()
	defer a.Unlock()

	return a.swap(alrt)
}

func (a *Alerts) swap(alrt *alert.Alert) (*alert.Alert, error) {
	if a.destroyed {
		return nil, ErrDestroyed
	}

	fp := alrt.Fingerprint()
	name := alrt.Name()

	// Apply per alert limits if necessary
	if a.perAlertLimit > 0 {
		bucket, ok := a.limits[name]
		if !ok {
			bucket = limit.NewBucket[model.Fingerprint](a.perAlertLimit)
			a.limits[name] = bucket
		}
		if !bucket.Upsert(fp, alrt.EndsAt) {
			return nil, ErrLimited
		}
	}

	prev := a.alerts[fp]
	a.alerts[fp] = alrt
	return prev, nil
}

// DeleteIfNotModified deletes the slice of Alerts from the store if not
// modified.
func (a *Alerts) DeleteIfNotModified(alerts alert.AlertSlice, destroyIfEmpty bool) error {
	a.Lock()
	defer a.Unlock()
	for _, alrt := range alerts {
		fp := alrt.Fingerprint()
		if other, ok := a.alerts[fp]; ok && alrt.UpdatedAt.Equal(other.UpdatedAt) {
			delete(a.alerts, fp)
		}
	}

	// If the store is now empty, mark it as destroyed
	if len(a.alerts) == 0 && destroyIfEmpty {
		a.destroyed = true
	}

	return nil
}

// List returns a slice of Alerts currently held in memory.
func (a *Alerts) List() []*alert.Alert {
	a.Lock()
	defer a.Unlock()

	alerts := make([]*alert.Alert, 0, len(a.alerts))
	for _, alrt := range a.alerts {
		alerts = append(alerts, alrt)
	}

	return alerts
}

// Empty returns true if the store is empty.
func (a *Alerts) Empty() bool {
	a.Lock()
	defer a.Unlock()

	return len(a.alerts) == 0
}

// Empty returns true if the store is empty.
func (a *Alerts) Destroyed() bool {
	a.Lock()
	defer a.Unlock()

	return a.destroyed
}

// Len returns the number of alerts in the store.
func (a *Alerts) Len() int {
	a.Lock()
	defer a.Unlock()

	return len(a.alerts)
}
