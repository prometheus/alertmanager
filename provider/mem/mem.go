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

package mem

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/prometheus/common/model"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/eventrecorder"
	"github.com/prometheus/alertmanager/featurecontrol"
	"github.com/prometheus/alertmanager/provider"
	"github.com/prometheus/alertmanager/store"
	"github.com/prometheus/alertmanager/tracing"
)

const (
	alertChannelLength = 200

	defaultIngestQueueCapacity = 1024
	defaultMaxIngestBatchSize  = 256
)

// ErrClosed is returned when Put is called on a closed Alerts provider.
var ErrClosed = errors.New("alert provider closed")

var tracer = tracing.NewTracer("github.com/prometheus/alertmanager/provider/mem")

// Option configures optional Alerts provider behavior.
type Option func(*Alerts)

// WithIngestQueueCapacity sets the capacity of the internal alert ingest queue.
// Non-positive values are ignored.
func WithIngestQueueCapacity(capacity int) Option {
	return func(a *Alerts) {
		if capacity > 0 {
			a.ingestQueueCapacity = capacity
		}
	}
}

// WithMaxIngestBatchSize sets the target maximum number of alerts coalesced into
// a single store batch. Non-positive values are ignored.
func WithMaxIngestBatchSize(size int) Option {
	return func(a *Alerts) {
		if size > 0 {
			a.maxIngestBatchSize = size
		}
	}
}

// WithMaxIngestBatchWait sets how long the ingest worker waits after receiving
// an alert to coalesce additional arrivals before flushing the batch.
func WithMaxIngestBatchWait(wait time.Duration) Option {
	return func(a *Alerts) {
		if wait >= 0 {
			a.maxIngestBatchWait = wait
		}
	}
}

type ingestBatchSignal struct {
	done   chan struct{}
	closed bool
}

type ingestRequest struct {
	ctx        context.Context
	alerts     []*alert.Alert
	enqueuedAt time.Time
	batch      *ingestBatchSignal
}

type pendingNotification struct {
	ctx      context.Context
	alrt     *alert.Alert
	fp       model.Fingerprint
	existing bool
}

// Alerts gives access to a set of alerts. All methods are goroutine-safe.
type Alerts struct {
	ctx           context.Context
	cancel        context.CancelFunc
	ingestStopped chan struct{}

	mtx sync.Mutex

	alerts *store.Alerts

	listeners map[int]listeningAlerts
	next      int

	ingestQueueCapacity int
	maxIngestBatchSize  int
	maxIngestBatchWait  time.Duration
	queueMu             sync.Mutex
	queueActive         bool
	pending             []ingestRequest
	pendingSignal       *ingestBatchSignal
	pendingSigAlerts    int
	spaceCh             chan struct{}
	workerWake          chan struct{}
	coalesceBuf         []ingestRequest
	notifyBuf           []pendingNotification
	listenersBuf        []listeningAlerts
	writesBuf           []int

	callback AlertStoreCallback

	logger     *slog.Logger
	propagator propagation.TextMapPropagator
	recorder   eventrecorder.Recorder
	flagger    featurecontrol.Flagger

	alertsLimit             prometheus.Gauge
	alertsLimitedTotal      *prometheus.CounterVec
	subscriberChannelWrites *prometheus.CounterVec
	ingestBatchSize         prometheus.Histogram
	ingestQueueWaitDuration prometheus.Histogram
}

type AlertStoreCallback interface {
	// PreStore is called before alert is stored into the store. If this method returns error,
	// alert is not stored.
	// Existing flag indicates whether alert has existed before (and is only updated) or not.
	// If alert has existed before, then alert passed to PreStore is result of merging existing alert with new alert.
	PreStore(alrt *alert.Alert, existing bool) error

	// PostStore is called after alert has been put into store.
	PostStore(alrt *alert.Alert, existing bool)

	// PostDelete is called after alert have been removed from the store due to alert garbage collection.
	PostDelete(alrt *alert.Alert)

	// PostGC is called after alerts have been removed from the store due to alert garbage collection.
	PostGC(fingerprints model.Fingerprints)
}

type listeningAlerts struct {
	name   string
	alerts []chan *provider.Alert // One per shard.
	done   chan struct{}
}

// shard returns the channel delivering the updates to fp. FNV-1a leaves the
// low bits of a fingerprint poorly mixed, so fold the high half in first.
func (l listeningAlerts) shard(fp model.Fingerprint) chan *provider.Alert {
	if len(l.alerts) == 1 {
		return l.alerts[0]
	}
	h := uint64(fp)
	h ^= h >> 32
	return l.alerts[h%uint64(len(l.alerts))]
}

func (a *Alerts) registerMetrics(r prometheus.Registerer) {
	a.alertsLimit = promauto.With(r).NewGauge(prometheus.GaugeOpts{
		Name: "alertmanager_alerts_per_alert_limit",
		Help: "Current limit on number of alerts per alert name",
	})

	labels := []string{}
	if a.flagger.EnableAlertNamesInMetrics() {
		labels = append(labels, "alertname")
	}
	a.alertsLimitedTotal = promauto.With(r).NewCounterVec(
		prometheus.CounterOpts{
			Name: "alertmanager_alerts_limited_total",
			Help: "Total number of alerts that were dropped due to per alert name limit",
		},
		labels,
	)

	a.subscriberChannelWrites = promauto.With(r).NewCounterVec(
		prometheus.CounterOpts{
			Name: "alertmanager_alerts_subscriber_channel_writes_total",
			Help: "Number of times alerts were written to subscriber channels",
		},
		[]string{"subscriber"},
	)

	promauto.With(r).NewGaugeFunc(
		prometheus.GaugeOpts{
			Name: "alertmanager_alerts_ingest_queue_length",
			Help: "Current number of requests buffered in the internal alert ingest queue.",
		},
		func() float64 {
			a.queueMu.Lock()
			n := len(a.pending)
			a.queueMu.Unlock()
			return float64(n)
		},
	)

	a.ingestBatchSize = promauto.With(r).NewHistogram(prometheus.HistogramOpts{
		Name:    "alertmanager_alerts_ingest_batch_size",
		Help:    "Number of alerts processed per internal ingest batch.",
		Buckets: prometheus.ExponentialBuckets(1, 2, 10),
	})

	a.ingestQueueWaitDuration = promauto.With(r).NewHistogram(prometheus.HistogramOpts{
		Name:    "alertmanager_alerts_ingest_queue_wait_duration_seconds",
		Help:    "Time requests spend waiting in the internal alert ingest queue before processing.",
		Buckets: prometheus.ExponentialBuckets(0.00001, 4, 8),
	})
}

// NewAlerts returns a new alert provider.
func NewAlerts(
	ctx context.Context,
	intervalGC time.Duration,
	perAlertNameLimit int,
	alertCallback AlertStoreCallback,
	l *slog.Logger,
	recorder eventrecorder.Recorder,
	r prometheus.Registerer,
	flagger featurecontrol.Flagger,
	opts ...Option,
) (*Alerts, error) {
	if alertCallback == nil {
		alertCallback = noopCallback{}
	}

	if perAlertNameLimit > 0 {
		l.Info("per alert name limit enabled", "limit", perAlertNameLimit)
	}

	if flagger == nil {
		flagger = featurecontrol.NoopFlags{}
	}

	ctx, cancel := context.WithCancel(ctx)
	a := &Alerts{
		ctx:                 ctx,
		cancel:              cancel,
		ingestStopped:       make(chan struct{}),
		alerts:              store.NewAlerts().WithPerAlertLimit(perAlertNameLimit),
		listeners:           map[int]listeningAlerts{},
		next:                0,
		ingestQueueCapacity: defaultIngestQueueCapacity,
		maxIngestBatchSize:  defaultMaxIngestBatchSize,
		workerWake:          make(chan struct{}, 1),
		logger:              l.With("component", "provider"),
		propagator:          otel.GetTextMapPropagator(),
		recorder:            recorder,
		callback:            alertCallback,
		flagger:             flagger,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	a.pending = make([]ingestRequest, 0, min(a.ingestQueueCapacity, 64))

	if r != nil {
		a.registerMetrics(r)
		a.alertsLimit.Set(float64(perAlertNameLimit))
	}

	go a.gcLoop(ctx, intervalGC)
	go a.ingestLoop(ctx)

	return a, nil
}

func (a *Alerts) gcLoop(ctx context.Context, interval time.Duration) {
	t := time.NewTicker(interval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			a.gc()
		}
	}
}

func (a *Alerts) gc() {
	a.gcListeners()

	// As we don't persist alerts, we no longer consider them after
	// they are resolved. Alerts waiting for resolved notifications are
	// held in memory in aggregation groups redundantly.
	deleted := a.gcAlerts()

	// If there are no deleted alerts, there is nothing to do.
	if len(deleted) == 0 {
		return
	}

	ff := make(model.Fingerprints, len(deleted))
	for i, alrt := range deleted {
		ff[i] = alrt.Fingerprint()
		a.callback.PostDelete(alrt)
	}
	a.callback.PostGC(ff)
}

func (a *Alerts) gcAlerts() []*alert.Alert {
	a.mtx.Lock()
	defer a.mtx.Unlock()
	return a.alerts.GC()
}

func (a *Alerts) gcListeners() {
	a.mtx.Lock()
	defer a.mtx.Unlock()

	for i, l := range a.listeners {
		select {
		case <-l.done:
			delete(a.listeners, i)
			for _, ch := range l.alerts {
				close(ch)
			}
		default:
			// listener is not closed yet, hence proceed.
		}
	}
}

// Close the alert provider.
func (a *Alerts) Close() {
	if a.cancel != nil {
		a.cancel()
	}
	if a.ingestStopped != nil {
		<-a.ingestStopped
	}
}

// Subscribe returns an iterator over active alerts that have not been
// resolved and successfully notified about.
// They are not guaranteed to be in chronological order.
func (a *Alerts) Subscribe(name string) provider.AlertIterator {
	a.mtx.Lock()
	defer a.mtx.Unlock()
	var (
		done   = make(chan struct{})
		alerts = a.alerts.List()
		ch     = make(chan *provider.Alert, max(len(alerts), alertChannelLength))
	)

	for _, a := range alerts {
		ch <- &provider.Alert{Data: a}
	}

	a.listeners[a.next] = listeningAlerts{name: name, alerts: []chan *provider.Alert{ch}, done: done}
	a.next++

	return provider.NewAlertIterator(ch, done, nil)
}

// SlurpAndSubscribe implements provider.Alerts. Put blocks while an alert's
// shard has alertChannelLength updates waiting.
func (a *Alerts) SlurpAndSubscribe(name string, shards int) ([]*alert.Alert, []provider.AlertIterator) {
	a.mtx.Lock()
	defer a.mtx.Unlock()

	var (
		done   = make(chan struct{})
		alerts = a.alerts.List()
		chs    = make([]chan *provider.Alert, max(shards, 1))
	)
	for i := range chs {
		chs[i] = make(chan *provider.Alert, alertChannelLength)
	}

	a.listeners[a.next] = listeningAlerts{name: name, alerts: chs, done: done}
	a.next++

	return alerts, provider.NewAlertIterators(chs, done)
}

// GetPending returns an iterator over all the alerts that have
// pending notifications.
func (a *Alerts) GetPending() provider.AlertIterator {
	var (
		ch   = make(chan *provider.Alert, alertChannelLength)
		done = make(chan struct{})
	)
	a.mtx.Lock()
	defer a.mtx.Unlock()
	alerts := a.alerts.List()

	go func() {
		defer close(ch)
		for _, a := range alerts {
			select {
			case ch <- &provider.Alert{Data: a}:
			case <-done:
				return
			}
		}
	}()

	return provider.NewAlertIterator(ch, done, nil)
}

// Get returns the alert for a given fingerprint.
func (a *Alerts) Get(fp model.Fingerprint) (*alert.Alert, error) {
	a.mtx.Lock()
	defer a.mtx.Unlock()
	return a.alerts.Get(fp)
}

// Put adds the given alerts to the set via the internal ingest queue.
func (a *Alerts) Put(ctx context.Context, alerts ...*alert.Alert) error {
	ctx, span := tracer.StartAlertsPut(ctx, len(alerts))
	defer span.End()

	if a.ctx.Err() != nil {
		return ErrClosed
	}

	if len(alerts) == 0 {
		return nil
	}

	if err := ctx.Err(); err != nil {
		return err
	}

	a.queueMu.Lock()
	for {
		if a.ctx.Err() != nil {
			a.queueMu.Unlock()
			return ErrClosed
		}
		if err := ctx.Err(); err != nil {
			a.queueMu.Unlock()
			return err
		}

		// Uncontended fast path: when no batch is running and the queue is
		// empty, execute directly on this goroutine without scheduling overhead.
		if !a.queueActive && len(a.pending) == 0 {
			a.queueActive = true
			a.queueMu.Unlock()
			return a.putDirect(ctx, alerts)
		}

		if len(a.pending) < a.ingestQueueCapacity {
			if a.pendingSignal == nil || a.pendingSigAlerts >= a.maxIngestBatchSize {
				a.pendingSignal = &ingestBatchSignal{done: make(chan struct{})}
				a.pendingSigAlerts = 0
			}
			sig := a.pendingSignal
			var enqueuedAt time.Time
			if a.ingestQueueWaitDuration != nil {
				enqueuedAt = time.Now()
			}
			a.pending = append(a.pending, ingestRequest{
				ctx:        ctx,
				alerts:     alerts,
				enqueuedAt: enqueuedAt,
				batch:      sig,
			})
			a.pendingSigAlerts += len(alerts)
			a.queueMu.Unlock()

			// Wait on the shared batch completion signal without selectgo overhead
			// when caller context cannot cancel. drainClosedIngestQueue and
			// batch flush paths guarantee done is always closed on completion or shutdown.
			if ctx.Done() == nil {
				<-sig.done
				if sig.closed {
					return ErrClosed
				}
				return nil
			}

			select {
			case <-sig.done:
				if sig.closed {
					if err := ctx.Err(); err != nil {
						return err
					}
					return ErrClosed
				}
				return ctx.Err()
			case <-ctx.Done():
				return ctx.Err()
			}
		}

		if a.spaceCh == nil {
			a.spaceCh = make(chan struct{})
		}
		spaceCh := a.spaceCh
		a.queueMu.Unlock()

		select {
		case <-spaceCh:
		case <-ctx.Done():
			return ctx.Err()
		case <-a.ctx.Done():
			return ErrClosed
		}
		a.queueMu.Lock()
	}
}

func (a *Alerts) putDirect(ctx context.Context, alerts []*alert.Alert) error {
	if a.ingestBatchSize != nil {
		a.ingestBatchSize.Observe(float64(len(alerts)))
	}

	batch := [1]ingestRequest{{ctx: ctx, alerts: alerts}}
	if a.applyBatch(a.ctx, batch[:], true) {
		a.drainClosedIngestQueue()
		return ErrClosed
	}

	// Opportunistically coalesce queued requests while CPU caches are warm.
	// Reset queueActive before closing sig.done so woken callers do not bounce
	// back into the queue on an idle transition.
	if a.maxIngestBatchWait == 0 {
		a.queueMu.Lock()
		if len(a.pending) == 0 {
			a.queueActive = false
			a.queueMu.Unlock()
			return nil
		}
		var sig *ingestBatchSignal
		a.coalesceBuf, sig, _ = a.takePendingWithLimitLocked(a.coalesceBuf[:0])
		if a.spaceCh != nil {
			close(a.spaceCh)
			a.spaceCh = nil
		}
		a.queueMu.Unlock()

		aborted := a.applyBatch(a.ctx, a.coalesceBuf, false)
		clear(a.coalesceBuf)
		if aborted {
			sig.closed = true
			closeBatchSignals(sig, nil)
			a.drainClosedIngestQueue()
			return nil
		}

		a.queueMu.Lock()
		wake := false
		if len(a.pending) == 0 {
			a.queueActive = false
		} else {
			wake = true
		}
		a.queueMu.Unlock()

		closeBatchSignals(sig, nil)
		if wake {
			select {
			case a.workerWake <- struct{}{}:
			default:
			}
		}
		return nil
	}

	a.queueMu.Lock()
	if len(a.pending) == 0 {
		a.queueActive = false
		a.queueMu.Unlock()
	} else {
		a.queueMu.Unlock()
		select {
		case a.workerWake <- struct{}{}:
		default:
		}
	}

	return nil
}

func (a *Alerts) ingestLoop(ctx context.Context) {
	defer close(a.ingestStopped)

	batch := make([]ingestRequest, 0, min(a.ingestQueueCapacity, 64))
	var batchTimer *time.Timer
	if a.maxIngestBatchWait > 0 {
		batchTimer = time.NewTimer(a.maxIngestBatchWait)
		batchTimer.Stop()
		defer batchTimer.Stop()
	}

	for {
		select {
		case <-ctx.Done():
			a.drainClosedIngestQueue()
			return
		case <-a.workerWake:
			for {
				var (
					sig1, sig2 *ingestBatchSignal
					ok         bool
				)
				batch, sig1, sig2, ok = a.popIngestBatch(ctx, batch, batchTimer)
				if !ok {
					if ctx.Err() != nil {
						a.drainClosedIngestQueue()
						return
					}
					break
				}
				aborted := a.applyBatch(ctx, batch, false)
				clear(batch)
				if aborted {
					if sig1 != nil {
						sig1.closed = true
					}
					if sig2 != nil {
						sig2.closed = true
					}
					closeBatchSignals(sig1, sig2)
					a.drainClosedIngestQueue()
					return
				}

				a.queueMu.Lock()
				doneAll := len(a.pending) == 0
				if doneAll {
					a.queueActive = false
				}
				a.queueMu.Unlock()

				closeBatchSignals(sig1, sig2)
				if doneAll {
					break
				}
			}
		}
	}
}

func (a *Alerts) popIngestBatch(ctx context.Context, batch []ingestRequest, batchTimer *time.Timer) ([]ingestRequest, *ingestBatchSignal, *ingestBatchSignal, bool) {
	batch = batch[:0]
	a.queueMu.Lock()
	if len(a.pending) == 0 {
		a.queueActive = false
		a.queueMu.Unlock()
		return batch, nil, nil, false
	}

	if batchTimer == nil {
		batch, sig, _ := a.takePendingWithLimitLocked(batch)
		if a.spaceCh != nil {
			close(a.spaceCh)
			a.spaceCh = nil
		}
		a.queueMu.Unlock()
		return batch, sig, nil, true
	}

	batch, sig1, totalAlerts := a.takePendingWithLimitLocked(batch)
	if a.spaceCh != nil {
		close(a.spaceCh)
		a.spaceCh = nil
	}
	if totalAlerts >= a.maxIngestBatchSize {
		a.queueMu.Unlock()
		return batch, sig1, nil, true
	}
	a.queueMu.Unlock()

	batchTimer.Reset(a.maxIngestBatchWait)
	select {
	case <-batchTimer.C:
	case <-ctx.Done():
		if sig1 != nil {
			sig1.closed = true
		}
		closeBatchSignals(sig1, nil)
		return batch, nil, nil, false
	}

	var sig2 *ingestBatchSignal
	a.queueMu.Lock()
	if len(a.pending) > 0 && len(a.pending[0].alerts)+totalAlerts <= a.maxIngestBatchSize {
		var extraSig *ingestBatchSignal
		batch, extraSig, _ = a.takePendingWithLimitLocked(batch)
		if extraSig != sig1 {
			sig2 = extraSig
		}
		if a.spaceCh != nil {
			close(a.spaceCh)
			a.spaceCh = nil
		}
	}
	a.queueMu.Unlock()
	return batch, sig1, sig2, true
}

func (a *Alerts) takePendingWithLimitLocked(batch []ingestRequest) ([]ingestRequest, *ingestBatchSignal, int) {
	sig := a.pending[0].batch
	taken := 0
	totalAlerts := 0
	for i := range a.pending {
		req := a.pending[i]
		if req.batch != sig {
			break
		}
		batch = append(batch, req)
		totalAlerts += len(req.alerts)
		taken++
	}
	if sig == a.pendingSignal {
		a.pendingSignal = nil
		a.pendingSigAlerts = 0
	}
	remaining := copy(a.pending, a.pending[taken:])
	clear(a.pending[remaining:])
	a.pending = a.pending[:remaining]
	return batch, sig, totalAlerts
}

func (a *Alerts) drainClosedIngestQueue() {
	a.queueMu.Lock()
	pending := a.pending
	a.pending = nil
	a.pendingSignal = nil
	a.pendingSigAlerts = 0
	a.queueActive = false
	if a.spaceCh != nil {
		close(a.spaceCh)
		a.spaceCh = nil
	}
	a.queueMu.Unlock()

	var lastSig *ingestBatchSignal
	for i := range pending {
		sig := pending[i].batch
		if sig != nil && sig != lastSig {
			lastSig = sig
			sig.closed = true
			close(sig.done)
		}
	}
}

func closeBatchSignals(sig1, sig2 *ingestBatchSignal) {
	if sig1 != nil {
		close(sig1.done)
	}
	if sig2 != nil && sig2 != sig1 {
		close(sig2.done)
	}
}

func (a *Alerts) applyBatch(ctx context.Context, batch []ingestRequest, direct bool) bool {
	a.notifyBuf = a.notifyBuf[:0]

	if !direct {
		var now time.Time
		if a.ingestQueueWaitDuration != nil {
			now = time.Now()
		}
		activeAlerts := 0
		for i := range batch {
			req := &batch[i]
			if a.ingestQueueWaitDuration != nil {
				a.ingestQueueWaitDuration.Observe(now.Sub(req.enqueuedAt).Seconds())
			}
			if req.ctx.Err() != nil {
				continue
			}
			activeAlerts += len(req.alerts)
		}
		if activeAlerts == 0 {
			return false
		}
		if a.ingestBatchSize != nil {
			a.ingestBatchSize.Observe(float64(activeAlerts))
		}
	}

	var limitLabels []string
	if a.alertsLimitedTotal != nil && a.flagger.EnableAlertNamesInMetrics() {
		limitLabels = make([]string, 1)
	}

	a.mtx.Lock()
	a.alerts.Batch(func(tx *store.BatchTx) {
		for i := range batch {
			req := &batch[i]
			if !direct && req.ctx.Err() != nil {
				continue
			}
			for _, alrt := range req.alerts {
				fp := alrt.Fingerprint()
				existing := false

				// Check that there's an alert existing within the store before
				// trying to merge.
				if old, err := tx.Get(fp); err == nil {
					existing = true

					// Merge alerts if there is an overlap in activity range.
					if (alrt.EndsAt.After(old.StartsAt) && alrt.EndsAt.Before(old.EndsAt)) ||
						(alrt.StartsAt.After(old.StartsAt) && alrt.StartsAt.Before(old.EndsAt)) {
						alrt = old.Merge(alrt)
					}
				}

				if err := a.callback.PreStore(alrt, existing); err != nil {
					a.logger.Error("pre-store callback returned error on set alert", "err", err)
					continue
				}

				if err := tx.Set(alrt); err != nil {
					a.logger.Warn("error on set alert", "alertname", alrt.Name(), "err", err)
					if errors.Is(err, store.ErrLimited) && a.alertsLimitedTotal != nil {
						if len(limitLabels) == 1 {
							limitLabels[0] = alrt.Name()
						}
						a.alertsLimitedTotal.WithLabelValues(limitLabels...).Inc()
					}
					continue
				}

				a.callback.PostStore(alrt, existing)

				a.notifyBuf = append(a.notifyBuf, pendingNotification{
					ctx:      req.ctx,
					alrt:     alrt,
					fp:       fp,
					existing: existing,
				})
			}
		}
	})

	a.listenersBuf = a.listenersBuf[:0]
	for _, l := range a.listeners {
		a.listenersBuf = append(a.listenersBuf, l)
	}
	a.mtx.Unlock()

	a.writesBuf = slices.Grow(a.writesBuf[:0], len(a.listenersBuf))[:len(a.listenersBuf)]
	clear(a.writesBuf)

	tracingOn := tracing.Enabled()
	for _, item := range a.notifyBuf {
		if !item.existing {
			a.recorder.RecordEvent(item.ctx, func() eventrecorder.EventData {
				return eventrecorder.NewAlertCreatedEvent(item.alrt)
			})
		}

		if len(a.listenersBuf) == 0 {
			continue
		}

		msg := &provider.Alert{Data: item.alrt}
		// Only carry propagation headers when tracing is on: allocating and
		// filling the map for every alert is wasted work otherwise, and
		// consumers treat a nil Header as "nothing to extract".
		if tracingOn {
			metadata := map[string]string{}
			a.propagator.Inject(item.ctx, propagation.MapCarrier(metadata))
			msg.Header = metadata
		}

		for li, l := range a.listenersBuf {
			select {
			case l.shard(item.fp) <- msg:
				a.writesBuf[li]++
			case <-l.done:
			case <-ctx.Done():
				return true
			}
		}
	}

	if a.subscriberChannelWrites != nil {
		for li, count := range a.writesBuf {
			if count > 0 {
				a.subscriberChannelWrites.WithLabelValues(a.listenersBuf[li].name).Add(float64(count))
			}
		}
	}

	return false
}

type noopCallback struct{}

func (n noopCallback) PreStore(_ *alert.Alert, _ bool) error { return nil }
func (n noopCallback) PostStore(_ *alert.Alert, _ bool)      {}
func (n noopCallback) PostDelete(_ *alert.Alert)             {}
func (n noopCallback) PostGC(_ model.Fingerprints)           {}
