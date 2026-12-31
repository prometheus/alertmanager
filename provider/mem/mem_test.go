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
	"fmt"
	"reflect"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/eventrecorder"
	"github.com/prometheus/alertmanager/store"
)

// testAlerts holds three alerts that start "now" and end 100ms later. It is
// built inside each test rather than at package init so that tests running in
// a synctest bubble see timestamps from the bubble's clock.
type testAlerts struct {
	t0, t1                 time.Time
	alert1, alert2, alert3 *alert.Alert
}

func newTestAlerts() testAlerts {
	t0 := time.Now()
	t1 := t0.Add(100 * time.Millisecond)
	newAlert := func(labels, annotations model.LabelSet) *alert.Alert {
		return alert.New(model.Alert{
			Labels:       labels,
			Annotations:  annotations,
			StartsAt:     t0,
			EndsAt:       t1,
			GeneratorURL: "http://example.com/prometheus",
		}, t0, false)
	}
	return testAlerts{
		t0:     t0,
		t1:     t1,
		alert1: newAlert(model.LabelSet{"bar": "foo"}, model.LabelSet{"foo": "bar"}),
		alert2: newAlert(model.LabelSet{"bar": "foo2"}, model.LabelSet{"foo": "bar2"}),
		alert3: newAlert(model.LabelSet{"bar": "foo3"}, model.LabelSet{"foo": "bar3"}),
	}
}

// TestAlertsSubscribePutStarvation tests starvation of `iterator.Close` and
// `alerts.Put`. Both `Subscribe` and `Put` use the Alerts.mtx lock. `Subscribe`
// needs it to subscribe and more importantly unsubscribe `Alerts.listeners`. `Put`
// uses the lock to add additional alerts and iterate the `Alerts.listeners` map.
// If the channel of a listener is at its limit, `alerts.Lock` is blocked, whereby
// a listener can not unsubscribe as the lock is hold by `alerts.Lock`.
func TestAlertsSubscribePutStarvation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTestAlerts()
		alerts, err := NewAlerts(t.Context(), 30*time.Minute, 0, noopCallback{}, promslog.NewNopLogger(), eventrecorder.NopRecorder(), prometheus.NewRegistry(), nil)
		require.NoError(t, err)

		iterator := alerts.Subscribe("test")

		alertsToInsert := []*alert.Alert{}
		// Exhaust alert channel
		for i := range alertChannelLength + 1 {
			alertsToInsert = append(alertsToInsert, alert.New(model.Alert{
				// Make sure the fingerprints differ
				Labels:       model.LabelSet{"iteration": model.LabelValue(strconv.Itoa(i))},
				Annotations:  model.LabelSet{"foo": "bar"},
				StartsAt:     f.t0,
				EndsAt:       f.t1,
				GeneratorURL: "http://example.com/prometheus",
			}, f.t0, false))
		}

		putDone := make(chan error, 1)
		go func() {
			putDone <- alerts.Put(context.Background(), alertsToInsert...)
		}()

		// Wait until Put is blocked on the full subscriber channel, then close
		// the iterator: neither side may starve the other.
		synctest.Wait()
		iterator.Close()

		select {
		case err := <-putDone:
			require.NoError(t, err)
		case <-time.After(100 * time.Millisecond):
			t.Fatal("expected `alerts.Put` and `iterator.Close` not to starve each other")
		}
	})
}

func TestDeadLock(t *testing.T) {
	t0 := time.Now()
	t1 := t0.Add(5 * time.Second)

	// Run gc every 5 milliseconds to increase the possibility of a deadlock with Subscribe()
	alerts, err := NewAlerts(context.Background(), 5*time.Millisecond, 0, noopCallback{}, promslog.NewNopLogger(), eventrecorder.NopRecorder(), prometheus.NewRegistry(), nil)
	if err != nil {
		t.Fatal(err)
	}
	alertsToInsert := []*alert.Alert{}
	for i := range 200 + 1 {
		alertsToInsert = append(alertsToInsert, alert.New(model.Alert{
			// Make sure the fingerprints differ
			Labels:       model.LabelSet{"iteration": model.LabelValue(strconv.Itoa(i))},
			Annotations:  model.LabelSet{"foo": "bar"},
			StartsAt:     t0,
			EndsAt:       t1,
			GeneratorURL: "http://example.com/prometheus",
		}, t0, false))
	}

	if err := alerts.Put(context.Background(), alertsToInsert...); err != nil {
		t.Fatal("Unable to add alerts")
	}
	done := make(chan bool)

	// call subscribe repeatedly in a goroutine to increase
	// the possibility of a deadlock occurring
	go func() {
		tick := time.NewTicker(10 * time.Millisecond)
		defer tick.Stop()
		stopAfter := time.After(1 * time.Second)
		for {
			select {
			case <-tick.C:
				alerts.Subscribe("test")
			case <-stopAfter:
				done <- true
				break
			}
		}
	}()

	select {
	case <-done:
		// no deadlock
		alerts.Close()
	case <-time.After(10 * time.Second):
		t.Error("Deadlock detected")
	}
}

func TestAlertsPut(t *testing.T) {
	f := newTestAlerts()
	alerts, err := NewAlerts(context.Background(), 30*time.Minute, 0, noopCallback{}, promslog.NewNopLogger(), eventrecorder.NopRecorder(), prometheus.NewRegistry(), nil)
	if err != nil {
		t.Fatal(err)
	}

	insert := []*alert.Alert{f.alert1, f.alert2, f.alert3}

	if err := alerts.Put(context.Background(), insert...); err != nil {
		t.Fatalf("Insert failed: %s", err)
	}

	for i, a := range insert {
		res, err := alerts.Get(a.Fingerprint())
		if err != nil {
			t.Fatalf("retrieval error: %s", err)
		}
		require.NoError(t, alertDiff(a, res), "unexpected alert: %d", i)
	}
}

// TestAlertsPutMerge checks which stored timestamps an update of an existing
// alert keeps. Only an update whose range starts strictly inside the stored
// range, or that is resolved before the stored EndsAt, takes timestamps from
// the stored alert; every other overlap leaves the update as sent.
func TestAlertsPutMerge(t *testing.T) {
	now := time.Now()
	s0, e0 := now.Add(-time.Hour), now.Add(time.Hour)
	labels := model.LabelSet{"alertname": "test"}

	for _, tc := range []struct {
		name             string
		startsAt, endsAt time.Time // of the update
		wantStartsAt     time.Time
		wantEndsAt       time.Time
	}{
		{"identical", s0, e0, s0, e0},
		{"later EndsAt", s0, e0.Add(time.Hour), s0, e0.Add(time.Hour)},
		{"covering", s0.Add(-time.Hour), e0.Add(time.Hour), s0.Add(-time.Hour), e0.Add(time.Hour)},
		{"starts inside", s0.Add(30 * time.Minute), e0.Add(time.Hour), s0, e0.Add(time.Hour)},
		{"resolved", s0, now.Add(-time.Minute), s0, now.Add(-time.Minute)},
		{"after", e0.Add(time.Hour), e0.Add(2 * time.Hour), e0.Add(time.Hour), e0.Add(2 * time.Hour)},
		{"before", s0.Add(-2 * time.Hour), s0.Add(-time.Hour), s0.Add(-2 * time.Hour), s0.Add(-time.Hour)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			alerts, err := NewAlerts(t.Context(), 30*time.Minute, 0, noopCallback{}, promslog.NewNopLogger(), eventrecorder.NopRecorder(), prometheus.NewRegistry(), nil)
			require.NoError(t, err)
			t.Cleanup(alerts.Close)

			stored := alert.New(model.Alert{Labels: labels, StartsAt: s0, EndsAt: e0}, now.Add(-time.Minute), false)
			require.NoError(t, alerts.Put(t.Context(), stored))
			update := alert.New(model.Alert{Labels: labels, StartsAt: tc.startsAt, EndsAt: tc.endsAt}, now, false)
			require.NoError(t, alerts.Put(t.Context(), update))

			got, err := alerts.Get(update.Fingerprint())
			require.NoError(t, err)
			require.Same(t, update, got, "the update must be stored in place")
			require.True(t, got.StartsAt.Equal(tc.wantStartsAt), "StartsAt: got %v, want %v", got.StartsAt, tc.wantStartsAt)
			require.True(t, got.EndsAt.Equal(tc.wantEndsAt), "EndsAt: got %v, want %v", got.EndsAt, tc.wantEndsAt)
			require.True(t, got.UpdatedAt.Equal(now), "UpdatedAt: got %v, want %v", got.UpdatedAt, now)
		})
	}
}

func TestAlertsSubscribe(t *testing.T) {
	ctx := t.Context()
	f := newTestAlerts()
	alerts, err := NewAlerts(ctx, 30*time.Minute, 0, noopCallback{}, promslog.NewNopLogger(), eventrecorder.NopRecorder(), prometheus.NewRegistry(), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Add alert1 to validate if pending alerts will be sent.
	if err := alerts.Put(ctx, f.alert1); err != nil {
		t.Fatalf("Insert failed: %s", err)
	}

	expectedAlerts := map[model.Fingerprint]*alert.Alert{
		f.alert1.Fingerprint(): f.alert1,
		f.alert2.Fingerprint(): f.alert2,
		f.alert3.Fingerprint(): f.alert3,
	}

	// Start many consumers and make sure that each receives all the subsequent alerts.
	var (
		nb     = 100
		fatalc = make(chan string, nb)
		wg     sync.WaitGroup
	)
	wg.Add(nb)
	for i := range nb {
		go func(i int) {
			defer wg.Done()

			it := alerts.Subscribe("test")
			defer it.Close()

			received := make(map[model.Fingerprint]struct{})
			for {
				select {
				case got, ok := <-it.Next():
					if !ok {
						fatalc <- fmt.Sprintf("Iterator %d closed", i)
						return
					}
					if it.Err() != nil {
						fatalc <- fmt.Sprintf("Iterator %d: %v", i, it.Err())
						return
					}
					expected := expectedAlerts[got.Data.Fingerprint()]
					if err := alertDiff(got.Data, expected); err != nil {
						fatalc <- fmt.Sprintf("Unexpected alert (iterator %d)\n%s", i, err.Error())
						return
					}
					received[got.Data.Fingerprint()] = struct{}{}
					if len(received) == len(expectedAlerts) {
						return
					}
				case <-time.After(5 * time.Second):
					fatalc <- fmt.Sprintf("Unexpected number of alerts for iterator %d, got: %d, expected: %d", i, len(received), len(expectedAlerts))
					return
				}
			}
		}(i)
	}

	// Add more alerts that should be received by the subscribers.
	if err := alerts.Put(ctx, f.alert2); err != nil {
		t.Fatalf("Insert failed: %s", err)
	}
	if err := alerts.Put(ctx, f.alert3); err != nil {
		t.Fatalf("Insert failed: %s", err)
	}

	wg.Wait()
	close(fatalc)
	fatal, ok := <-fatalc
	if ok {
		t.Fatal(fatal)
	}
}

func TestAlertsGetPending(t *testing.T) {
	f := newTestAlerts()
	alerts, err := NewAlerts(context.Background(), 30*time.Minute, 0, noopCallback{}, promslog.NewNopLogger(), eventrecorder.NopRecorder(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	if err := alerts.Put(ctx, f.alert1, f.alert2); err != nil {
		t.Fatalf("Insert failed: %s", err)
	}

	expectedAlerts := map[model.Fingerprint]*alert.Alert{
		f.alert1.Fingerprint(): f.alert1,
		f.alert2.Fingerprint(): f.alert2,
	}
	iterator := alerts.GetPending()
	for actual := range iterator.Next() {
		expected := expectedAlerts[actual.Data.Fingerprint()]
		require.NoError(t, alertDiff(actual.Data, expected))
	}

	if err := alerts.Put(ctx, f.alert3); err != nil {
		t.Fatalf("Insert failed: %s", err)
	}

	expectedAlerts = map[model.Fingerprint]*alert.Alert{
		f.alert1.Fingerprint(): f.alert1,
		f.alert2.Fingerprint(): f.alert2,
		f.alert3.Fingerprint(): f.alert3,
	}
	iterator = alerts.GetPending()
	for actual := range iterator.Next() {
		expected := expectedAlerts[actual.Data.Fingerprint()]
		require.NoError(t, alertDiff(actual.Data, expected))
	}
}

func TestAlertsGC(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTestAlerts()
		alerts, err := NewAlerts(t.Context(), 200*time.Millisecond, 0, noopCallback{}, promslog.NewNopLogger(), eventrecorder.NopRecorder(), nil, nil)
		require.NoError(t, err)

		insert := []*alert.Alert{f.alert1, f.alert2, f.alert3}
		require.NoError(t, alerts.Put(context.Background(), insert...))

		// The alerts end after 100ms and the GC runs every 200ms, so one GC
		// round has removed them by now (time is virtual in the bubble).
		time.Sleep(300 * time.Millisecond)
		synctest.Wait()

		for i, a := range insert {
			_, err := alerts.Get(a.Fingerprint())
			require.ErrorIs(t, err, store.ErrNotFound, "alert %d didn't get GC'd", i)
		}
	})
}

func TestAlertsStoreCallback(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cb := &limitCountCallback{limit: 3}
		f := newTestAlerts()

		alerts, err := NewAlerts(t.Context(), 200*time.Millisecond, 0, cb, promslog.NewNopLogger(), eventrecorder.NopRecorder(), nil, nil)
		require.NoError(t, err)

		ctx := context.Background()
		require.NoError(t, alerts.Put(ctx, f.alert1, f.alert2, f.alert3))
		require.Equal(t, int32(3), cb.alerts.Load(), "unexpected number of alerts in the store")

		alert1Mod := *f.alert1
		alert1Mod.Annotations = model.LabelSet{"foo": "bar", "new": "test"} // Update annotations for alert1

		alert4 := alert.New(model.Alert{
			Labels:       model.LabelSet{"bar4": "foo4"},
			Annotations:  model.LabelSet{"foo4": "bar4"},
			StartsAt:     f.t0,
			EndsAt:       f.t1,
			GeneratorURL: "http://example.com/prometheus",
		}, f.t0, false)

		// The new alert is rejected by the callback, which is not reported as
		// an error but only visible through the callback's count.
		require.NoError(t, alerts.Put(ctx, &alert1Mod, alert4))
		require.Equal(t, int32(3), cb.alerts.Load(), "unexpected number of alerts in the store")

		// But we still managed to update alert1, since callback doesn't report error when updating existing alert.
		a, err := alerts.Get(f.alert1.Fingerprint())
		require.NoError(t, err)
		require.NoError(t, alertDiff(a, &alert1Mod))

		// Now wait until existing alerts are GC-ed, and make sure that callback was called.
		time.Sleep(300 * time.Millisecond)
		synctest.Wait()
		require.Equal(t, int32(0), cb.alerts.Load(), "unexpected number of alerts in the store")

		// With the limit freed up, the retry stores alert4: the callback
		// counts it and it can be retrieved from the store.
		require.NoError(t, alerts.Put(ctx, alert4))
		require.Equal(t, int32(1), cb.alerts.Load(), "unexpected number of alerts in the store")
		a, err = alerts.Get(alert4.Fingerprint())
		require.NoError(t, err)
		require.NoError(t, alertDiff(a, alert4))
	})
}

func alertDiff(left, right *alert.Alert) error {
	if left == nil || right == nil {
		return errors.New("should not be nil")
	}
	comparisons := []struct {
		name     string
		isEqual  bool
		expected any
		got      any
	}{
		{"Labels", reflect.DeepEqual(right.Labels, left.Labels), right.Labels, left.Labels},
		{"Annotations", reflect.DeepEqual(right.Annotations, left.Annotations), right.Annotations, left.Annotations},
		{"StartsAt", right.StartsAt.Equal(left.StartsAt), right.StartsAt, left.StartsAt},
		{"EndsAt", right.EndsAt.Equal(left.EndsAt), right.EndsAt, left.EndsAt},
		{"UpdatedAt", right.UpdatedAt.Equal(left.UpdatedAt), right.UpdatedAt, left.UpdatedAt},
		{"GeneratorURL", right.GeneratorURL == left.GeneratorURL, right.GeneratorURL, left.GeneratorURL},
		{"Timeout", right.Timeout == left.Timeout, right.Timeout, left.Timeout},
	}
	var errs []error
	for _, comp := range comparisons {
		if !comp.isEqual {
			errs = append(errs, fmt.Errorf("field `%s` mismatch.\n Expected: %v\n Got: %v", comp.name, comp.expected, comp.got))
		}
	}
	return errors.Join(errs...)
}

type limitCountCallback struct {
	alerts  atomic.Int32
	gcCount atomic.Int32
	limit   int
}

var errTooManyAlerts = fmt.Errorf("too many alerts")

func (l *limitCountCallback) PreStore(_ *alert.Alert, existing bool) error {
	if existing {
		return nil
	}

	if int(l.alerts.Load())+1 > l.limit {
		return errTooManyAlerts
	}

	return nil
}

func (l *limitCountCallback) PostStore(_ *alert.Alert, existing bool) {
	if !existing {
		l.alerts.Add(1)
		l.gcCount.Add(1)
	}
}

func (l *limitCountCallback) PostDelete(_ *alert.Alert) {
	l.alerts.Add(-1)
}

func (l *limitCountCallback) PostGC(fingerprints model.Fingerprints) {
	l.gcCount.Add(-int32(fingerprints.Len()))
}

func TestAlertsConcurrently(t *testing.T) {
	callback := &limitCountCallback{limit: 100}
	a, err := NewAlerts(context.Background(), time.Millisecond, 0, callback, promslog.NewNopLogger(), eventrecorder.NopRecorder(), nil, nil)
	require.NoError(t, err)

	stopc := make(chan struct{})
	failc := make(chan struct{})
	go func() {
		time.Sleep(2 * time.Second)
		close(stopc)
	}()
	expire := 10 * time.Millisecond
	wg := sync.WaitGroup{}
	for range 100 {
		wg.Go(func() {
			j := 0
			for {
				select {
				case <-failc:
					return
				case <-stopc:
					return
				default:
				}
				now := time.Now()
				err := a.Put(context.Background(), alert.New(model.Alert{
					Labels:   model.LabelSet{"bar": model.LabelValue(strconv.Itoa(j))},
					StartsAt: now,
					EndsAt:   now.Add(expire),
				}, now, false))
				if err != nil && !errors.Is(err, errTooManyAlerts) {
					close(failc)
					return
				}
				j++
			}
		})
	}
	wg.Wait()
	select {
	case <-failc:
		t.Fatalf("unexpected error happened")
	default:
	}

	time.Sleep(expire)
	require.Eventually(t, func() bool {
		// When the alert will eventually expire and is considered resolved - it won't be in the store.
		return len(a.alerts.List()) == 0
	}, 2*expire, expire)
	require.Equal(t, int32(0), callback.alerts.Load())
	require.Equal(t, int32(0), callback.gcCount.Load())
}

func TestSubscriberChannelMetrics(t *testing.T) {
	reg := prometheus.NewRegistry()
	alerts, err := NewAlerts(context.Background(), 30*time.Minute, 0, noopCallback{}, promslog.NewNopLogger(), eventrecorder.NopRecorder(), reg, nil)
	require.NoError(t, err)

	subscriberName := "test_subscriber"

	// Subscribe to alerts
	iterator := alerts.Subscribe(subscriberName)
	defer iterator.Close()

	// Consume alerts in the background
	go func() {
		for range iterator.Next() {
			// Just drain the channel
		}
	}()

	// Helper function to get counter value
	getCounterValue := func(name, labelName, labelValue string) float64 {
		metrics, err := reg.Gather()
		require.NoError(t, err)
		for _, mf := range metrics {
			if mf.GetName() == name {
				for _, m := range mf.GetMetric() {
					for _, label := range m.GetLabel() {
						if label.GetName() == labelName && label.GetValue() == labelValue {
							return m.GetCounter().GetValue()
						}
					}
				}
			}
		}
		return 0
	}

	// Initially, the counter should be 0
	writeCount := getCounterValue("alertmanager_alerts_subscriber_channel_writes_total", "subscriber", subscriberName)
	require.Equal(t, 0.0, writeCount, "subscriberChannelWrites should start at 0")

	// Put some alerts
	now := time.Now()
	alertsToSend := []*alert.Alert{
		alert.New(model.Alert{
			Labels:       model.LabelSet{"test": "1"},
			Annotations:  model.LabelSet{"foo": "bar"},
			StartsAt:     now,
			EndsAt:       now.Add(1 * time.Hour),
			GeneratorURL: "http://example.com/prometheus",
		}, now, false),
		alert.New(model.Alert{
			Labels:       model.LabelSet{"test": "2"},
			Annotations:  model.LabelSet{"foo": "bar"},
			StartsAt:     now,
			EndsAt:       now.Add(1 * time.Hour),
			GeneratorURL: "http://example.com/prometheus",
		}, now, false),
		alert.New(model.Alert{
			Labels:       model.LabelSet{"test": "3"},
			Annotations:  model.LabelSet{"foo": "bar"},
			StartsAt:     now,
			EndsAt:       now.Add(1 * time.Hour),
			GeneratorURL: "http://example.com/prometheus",
		}, now, false),
	}

	err = alerts.Put(context.Background(), alertsToSend...)
	require.NoError(t, err)

	// Verify the counter incremented for each successful write
	require.Eventually(t, func() bool {
		writeCount := getCounterValue("alertmanager_alerts_subscriber_channel_writes_total", "subscriber", subscriberName)
		return writeCount == float64(len(alertsToSend))
	}, 1*time.Second, 10*time.Millisecond, "subscriberChannelWrites should equal the number of alerts sent")
}

// TestSlurpAndSubscribeShards checks that every update to an alert is
// delivered on the same shard and that alerts spread evenly over the shards,
// using labels that repeat a value, which leaves the low bits of their
// fingerprints identical.
func TestSlurpAndSubscribeShards(t *testing.T) {
	t.Parallel()
	for _, shards := range []int{2, 3, 8} {
		t.Run(strconv.Itoa(shards), func(t *testing.T) {
			t.Parallel()
			alerts, err := NewAlerts(t.Context(), time.Hour, 0, noopCallback{}, promslog.NewNopLogger(), eventrecorder.NopRecorder(), prometheus.NewRegistry(), nil)
			require.NoError(t, err)
			t.Cleanup(alerts.Close)

			_, its := alerts.SlurpAndSubscribe("test", shards)
			require.Len(t, its, shards)

			const n = 4096
			var (
				seen    = make([]map[model.Fingerprint]int, shards)
				readers sync.WaitGroup
			)
			// Closing the iterator only marks the listener done; its channels
			// are closed by the next listener GC, which lets the readers exit.
			stopReaders := func() {
				its[0].Close()
				alerts.gcListeners()
				readers.Wait()
			}
			t.Cleanup(stopReaders)
			for i, it := range its {
				seen[i] = map[model.Fingerprint]int{}
				readers.Go(func() {
					for a := range it.Next() {
						seen[i][a.Data.Fingerprint()]++
					}
				})
			}

			now := time.Now()
			for i := range n {
				v := model.LabelValue(fmt.Sprintf("host-%d", i))
				a := alert.New(model.Alert{
					Labels:   model.LabelSet{"alertname": "A", "instance": v, "hostname": v},
					StartsAt: now,
					EndsAt:   now.Add(time.Hour),
				}, now, false)
				require.NoError(t, alerts.Put(context.Background(), a))
				a2 := *a
				a2.UpdatedAt = now.Add(time.Second)
				require.NoError(t, alerts.Put(context.Background(), &a2))
			}
			stopReaders()

			total := 0
			for i, m := range seen {
				for fp, c := range m {
					require.Equal(t, 2, c, "shard %d saw only one update of %v", i, fp)
				}
				require.InDelta(t, n/shards, len(m), 0.3*n/float64(shards), "shard %d", i)
				total += len(m)
			}
			require.Equal(t, n, total)
		})
	}
}

type barrierCallback struct {
	firstEntered chan struct{}
	releaseFirst chan struct{}
	once         sync.Once
}

func (b *barrierCallback) PreStore(_ *alert.Alert, _ bool) error {
	b.once.Do(func() {
		close(b.firstEntered)
		<-b.releaseFirst
	})
	return nil
}

func (b *barrierCallback) PostStore(_ *alert.Alert, _ bool) {}
func (b *barrierCallback) PostDelete(_ *alert.Alert)        {}
func (b *barrierCallback) PostGC(_ model.Fingerprints)      {}

func TestIngestQueueCoalescesConcurrentPuts(t *testing.T) {
	t.Parallel()

	reg := prometheus.NewRegistry()
	cb := &barrierCallback{
		firstEntered: make(chan struct{}),
		releaseFirst: make(chan struct{}),
	}
	alerts, err := NewAlerts(
		t.Context(),
		time.Hour,
		0,
		cb,
		promslog.NewNopLogger(),
		eventrecorder.NopRecorder(),
		reg,
		nil,
		WithIngestQueueCapacity(64),
		WithMaxIngestBatchSize(64),
	)
	require.NoError(t, err)
	t.Cleanup(alerts.Close)

	now := time.Now()
	makeAlert := func(i int) *alert.Alert {
		return alert.New(model.Alert{
			Labels:   model.LabelSet{"alertname": "IngestCoalesce", "id": model.LabelValue(strconv.Itoa(i))},
			StartsAt: now,
			EndsAt:   now.Add(time.Hour),
		}, now, false)
	}

	// Hold the first direct Put inside PreStore so subsequent concurrent Puts
	// accumulate in the ingest queue and coalesce into a single batch.
	firstErr := make(chan error, 1)
	go func() {
		firstErr <- alerts.Put(context.Background(), makeAlert(0))
	}()
	<-cb.firstEntered

	const queuedCallers = 10
	errs := make(chan error, queuedCallers)
	for i := 1; i <= queuedCallers; i++ {
		go func(id int) {
			errs <- alerts.Put(context.Background(), makeAlert(id))
		}(i)
	}

	require.Eventually(t, func() bool {
		alerts.queueMu.Lock()
		n := len(alerts.pending)
		alerts.queueMu.Unlock()
		return n == queuedCallers
	}, 2*time.Second, time.Millisecond)

	close(cb.releaseFirst)
	require.NoError(t, <-firstErr)
	for range queuedCallers {
		require.NoError(t, <-errs)
	}

	require.Equal(t, queuedCallers+1, alerts.alerts.Len())

	mfs, err := reg.Gather()
	require.NoError(t, err)
	var batchCount uint64
	var batchSum float64
	for _, mf := range mfs {
		if mf.GetName() == "alertmanager_alerts_ingest_batch_size" {
			h := mf.GetMetric()[0].GetHistogram()
			batchCount = h.GetSampleCount()
			batchSum = h.GetSampleSum()
		}
	}
	// First direct alert (size 1) + 1 coalesced batch (size 10) = 2 batches, 11 alerts.
	require.Equal(t, uint64(2), batchCount)
	require.Equal(t, float64(queuedCallers+1), batchSum)
}

func TestIngestQueueCancellationAndClose(t *testing.T) {
	t.Parallel()

	t.Run("context canceled while waiting for queue capacity", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			cb := &barrierCallback{
				firstEntered: make(chan struct{}),
				releaseFirst: make(chan struct{}),
			}
			alerts, err := NewAlerts(
				t.Context(),
				time.Hour,
				0,
				cb,
				promslog.NewNopLogger(),
				eventrecorder.NopRecorder(),
				nil,
				nil,
				WithIngestQueueCapacity(1),
				WithMaxIngestBatchSize(16),
			)
			require.NoError(t, err)
			defer alerts.Close()

			now := time.Now()
			mkAlert := func(i int) *alert.Alert {
				return alert.New(model.Alert{
					Labels:   model.LabelSet{"alertname": "Cancel", "id": model.LabelValue(strconv.Itoa(i))},
					StartsAt: now,
					EndsAt:   now.Add(time.Hour),
				}, now, false)
			}

			done1 := make(chan error, 1)
			go func() {
				done1 <- alerts.Put(context.Background(), mkAlert(1))
			}()
			<-cb.firstEntered

			// Fill the 1-slot ingest queue.
			done2 := make(chan error, 1)
			go func() {
				done2 <- alerts.Put(context.Background(), mkAlert(2))
			}()
			synctest.Wait()
			alerts.queueMu.Lock()
			require.Len(t, alerts.pending, 1)
			alerts.queueMu.Unlock()

			// Caller 3 blocks waiting for queue space and respects context cancellation.
			ctx3, cancel3 := context.WithCancel(context.Background())
			done3 := make(chan error, 1)
			go func() {
				done3 <- alerts.Put(ctx3, mkAlert(3))
			}()
			synctest.Wait()
			alerts.queueMu.Lock()
			require.NotNil(t, alerts.spaceCh)
			require.Len(t, alerts.pending, 1)
			alerts.queueMu.Unlock()

			cancel3()
			require.ErrorIs(t, <-done3, context.Canceled)

			close(cb.releaseFirst)
			require.NoError(t, <-done1)
			require.NoError(t, <-done2)
			require.Equal(t, 2, alerts.alerts.Len())
		})
	})

	t.Run("close unblocks queued callers and rejects further puts", func(t *testing.T) {
		t.Parallel()
		cb := &barrierCallback{
			firstEntered: make(chan struct{}),
			releaseFirst: make(chan struct{}),
		}
		alerts, err := NewAlerts(
			t.Context(),
			time.Hour,
			0,
			cb,
			promslog.NewNopLogger(),
			eventrecorder.NopRecorder(),
			nil,
			nil,
			WithIngestQueueCapacity(4),
			WithMaxIngestBatchSize(16),
		)
		require.NoError(t, err)

		now := time.Now()
		mkAlert := func(i int) *alert.Alert {
			return alert.New(model.Alert{
				Labels:   model.LabelSet{"alertname": "Close", "id": model.LabelValue(strconv.Itoa(i))},
				StartsAt: now,
				EndsAt:   now.Add(time.Hour),
			}, now, false)
		}

		done1 := make(chan error, 1)
		go func() {
			done1 <- alerts.Put(context.Background(), mkAlert(1))
		}()
		<-cb.firstEntered

		done2 := make(chan error, 1)
		go func() {
			done2 <- alerts.Put(context.Background(), mkAlert(2))
		}()
		require.Eventually(t, func() bool {
			alerts.queueMu.Lock()
			n := len(alerts.pending)
			alerts.queueMu.Unlock()
			return n == 1
		}, 2*time.Second, time.Millisecond)

		close(cb.releaseFirst)
		closeDone := make(chan struct{})
		go func() {
			alerts.Close()
			close(closeDone)
		}()

		err2 := <-done2
		require.True(t, err2 == nil || errors.Is(err2, ErrClosed), "unexpected error: %v", err2)
		require.NoError(t, <-done1)
		<-closeDone
		require.ErrorIs(t, alerts.Put(context.Background(), mkAlert(3)), ErrClosed)
	})
}

func TestGetDoesNotBlockOnStalledSubscriber(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newTestAlerts()
		alerts, err := NewAlerts(t.Context(), time.Hour, 0, noopCallback{}, promslog.NewNopLogger(), eventrecorder.NopRecorder(), nil, nil)
		require.NoError(t, err)

		it := alerts.Subscribe("stalled")
		batch := make([]*alert.Alert, alertChannelLength+1)
		for i := range batch {
			batch[i] = alert.New(model.Alert{
				Labels:   model.LabelSet{"iteration": model.LabelValue(strconv.Itoa(i))},
				StartsAt: f.t0,
				EndsAt:   f.t1,
			}, f.t0, false)
		}

		putDone := make(chan error, 1)
		go func() {
			putDone <- alerts.Put(context.Background(), batch...)
		}()

		synctest.Wait()

		// Even while Put is blocked on subscriber channel delivery, reads must succeed immediately.
		got, err := alerts.Get(batch[0].Fingerprint())
		require.NoError(t, err)
		require.Equal(t, batch[0].Fingerprint(), got.Fingerprint())

		it.Close()
		require.NoError(t, <-putDone)
	})
}

func TestIngestQueueMaxBatchWaitCoalescesTwoSignals(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		reg := prometheus.NewRegistry()
		cb := &barrierCallback{
			firstEntered: make(chan struct{}),
			releaseFirst: make(chan struct{}),
		}
		alerts, err := NewAlerts(
			t.Context(),
			time.Hour,
			0,
			cb,
			promslog.NewNopLogger(),
			eventrecorder.NopRecorder(),
			reg,
			nil,
			WithIngestQueueCapacity(32),
			WithMaxIngestBatchSize(16),
			WithMaxIngestBatchWait(10*time.Millisecond),
		)
		require.NoError(t, err)
		defer alerts.Close()

		now := time.Now()
		mkAlert := func(i int) *alert.Alert {
			return alert.New(model.Alert{
				Labels:   model.LabelSet{"alertname": "WaitCoalesce", "id": model.LabelValue(strconv.Itoa(i))},
				StartsAt: now,
				EndsAt:   now.Add(time.Hour),
			}, now, false)
		}

		done1 := make(chan error, 1)
		go func() {
			done1 <- alerts.Put(context.Background(), mkAlert(0))
		}()
		<-cb.firstEntered

		// Queue the first item, release putDirect so ingestLoop pops it and starts
		// waiting up to maxIngestBatchWait for a second batch signal.
		done2 := make(chan error, 1)
		go func() {
			done2 <- alerts.Put(context.Background(), mkAlert(1))
		}()
		synctest.Wait()
		alerts.queueMu.Lock()
		require.Len(t, alerts.pending, 1)
		alerts.queueMu.Unlock()

		close(cb.releaseFirst)
		require.NoError(t, <-done1)

		// Wait until ingestLoop has popped the first signal and entered batchTimer wait.
		synctest.Wait()
		alerts.queueMu.Lock()
		require.Empty(t, alerts.pending)
		require.Nil(t, alerts.pendingSignal)
		alerts.queueMu.Unlock()

		require.NoError(t, alerts.Put(context.Background(), mkAlert(2)))
		require.NoError(t, <-done2)
		require.Equal(t, 3, alerts.alerts.Len())

		mfs, err := reg.Gather()
		require.NoError(t, err)
		var (
			waitCount  uint64
			batchCount uint64
			batchSum   float64
			bucket1    uint64
			bucket2    uint64
		)
		for _, mf := range mfs {
			switch mf.GetName() {
			case "alertmanager_alerts_ingest_queue_wait_duration_seconds":
				waitCount = mf.GetMetric()[0].GetHistogram().GetSampleCount()
			case "alertmanager_alerts_ingest_batch_size":
				h := mf.GetMetric()[0].GetHistogram()
				batchCount = h.GetSampleCount()
				batchSum = h.GetSampleSum()
				for _, b := range h.GetBucket() {
					switch b.GetUpperBound() {
					case 1:
						bucket1 = b.GetCumulativeCount()
					case 2:
						bucket2 = b.GetCumulativeCount()
					}
				}
			}
		}
		require.Equal(t, uint64(2), waitCount)
		// Direct batch of 1 + worker batch coalescing 2 distinct signals = 2 batches, 3 alerts.
		require.Equal(t, uint64(2), batchCount)
		require.Equal(t, float64(3), batchSum)
		require.Equal(t, uint64(1), bucket1)
		require.Equal(t, uint64(2), bucket2)
	})
}

func TestIngestQueueBatchWaitChecksWholeNextGroup(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cb := &armedBarrierCallback{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		cb.armed.Store(true)
		reg := prometheus.NewRegistry()
		alerts, err := NewAlerts(
			t.Context(),
			time.Hour,
			0,
			cb,
			promslog.NewNopLogger(),
			eventrecorder.NopRecorder(),
			reg,
			nil,
			WithIngestQueueCapacity(32),
			WithMaxIngestBatchSize(16),
			WithMaxIngestBatchWait(10*time.Millisecond),
		)
		require.NoError(t, err)
		defer alerts.Close()

		now := time.Now()
		mkAlert := func(i int) *alert.Alert {
			return alert.New(model.Alert{
				Labels:   model.LabelSet{"alertname": "WholeGroupLimit", "id": model.LabelValue(strconv.Itoa(i))},
				StartsAt: now,
				EndsAt:   now.Add(time.Hour),
			}, now, false)
		}

		// Hold putDirect so the first queued alert stays in pending as sig1.
		done1 := make(chan error, 1)
		go func() {
			done1 <- alerts.Put(context.Background(), mkAlert(0))
		}()
		<-cb.entered

		done2 := make(chan error, 1)
		go func() {
			done2 <- alerts.Put(context.Background(), mkAlert(1))
		}()
		synctest.Wait()

		cb.armed.Store(false)
		close(cb.release)
		require.NoError(t, <-done1)

		// Wait until ingestLoop has popped sig1 (1 alert) and is waiting on batchTimer.
		synctest.Wait()
		alerts.queueMu.Lock()
		require.Empty(t, alerts.pending)
		require.Nil(t, alerts.pendingSignal)
		alerts.queueMu.Unlock()

		// Queue 16 singleton requests sharing one completion group (sig2).
		// Together with sig1 (1 alert), merging would produce a 17-alert batch.
		const groupSize = 16
		groupDone := make([]chan error, groupSize)
		for i := range groupSize {
			ch := make(chan error, 1)
			groupDone[i] = ch
			go func(idx int) {
				ch <- alerts.Put(context.Background(), mkAlert(idx+2))
			}(i)
		}
		synctest.Wait()

		alerts.queueMu.Lock()
		require.Len(t, alerts.pending, groupSize)
		sig2 := alerts.pending[0].batch
		for i := range alerts.pending {
			require.Same(t, sig2, alerts.pending[i].batch)
		}
		alerts.queueMu.Unlock()

		require.NoError(t, <-done2)
		for _, ch := range groupDone {
			require.NoError(t, <-ch)
		}
		require.Equal(t, groupSize+2, alerts.alerts.Len())

		mfs, err := reg.Gather()
		require.NoError(t, err)
		var (
			batchCount uint64
			batchSum   float64
			bucket1    uint64
			bucket16   uint64
		)
		for _, mf := range mfs {
			if mf.GetName() != "alertmanager_alerts_ingest_batch_size" {
				continue
			}
			h := mf.GetMetric()[0].GetHistogram()
			batchCount = h.GetSampleCount()
			batchSum = h.GetSampleSum()
			for _, b := range h.GetBucket() {
				switch b.GetUpperBound() {
				case 1:
					bucket1 = b.GetCumulativeCount()
				case 16:
					bucket16 = b.GetCumulativeCount()
				}
			}
		}
		// Expect 3 separate batches: direct (1), sig1 (1), and sig2 (16).
		require.Equal(t, uint64(3), batchCount)
		require.Equal(t, float64(groupSize+2), batchSum)
		require.Equal(t, uint64(2), bucket1)
		require.Equal(t, uint64(3), bucket16)
	})
}

type armedBarrierCallback struct {
	armed   atomic.Bool
	matchFP model.Fingerprint
	entered chan struct{}
	release chan struct{}
	once    sync.Once
}

func (c *armedBarrierCallback) PreStore(alrt *alert.Alert, _ bool) error {
	if c.armed.Load() && (c.matchFP == 0 || alrt.Fingerprint() == c.matchFP) {
		c.once.Do(func() {
			close(c.entered)
			<-c.release
		})
	}
	return nil
}

func (c *armedBarrierCallback) PostStore(_ *alert.Alert, _ bool) {}
func (c *armedBarrierCallback) PostDelete(_ *alert.Alert)        {}
func (c *armedBarrierCallback) PostGC(_ model.Fingerprints)      {}

func TestIngestQueueClonesQueuedSliceOnCancel(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		now := time.Now()
		mkAlert := func(id string) *alert.Alert {
			return alert.New(model.Alert{
				Labels:   model.LabelSet{"alertname": "CloneSlice", "id": model.LabelValue(id)},
				StartsAt: now,
				EndsAt:   now.Add(time.Hour),
			}, now, false)
		}

		alertHold := mkAlert("hold")
		alertA := mkAlert("a")
		alertB := mkAlert("b")
		alertC := mkAlert("c")

		holdCB := &armedBarrierCallback{
			matchFP: alertHold.Fingerprint(),
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		holdCB.armed.Store(true)
		pauseACB := &armedBarrierCallback{
			matchFP: alertA.Fingerprint(),
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		pauseACB.armed.Store(true)

		cb := &chainedCallback{cbs: []AlertStoreCallback{holdCB, pauseACB}}
		alerts, err := NewAlerts(
			t.Context(),
			time.Hour,
			0,
			cb,
			promslog.NewNopLogger(),
			eventrecorder.NopRecorder(),
			nil,
			nil,
			WithIngestQueueCapacity(8),
			WithMaxIngestBatchSize(16),
		)
		require.NoError(t, err)
		defer alerts.Close()

		doneHold := make(chan error, 1)
		go func() {
			doneHold <- alerts.Put(context.Background(), alertHold)
		}()
		<-holdCB.entered

		// Enqueue a mutable 2-element slice while the direct Put holds the queue active.
		batch := []*alert.Alert{alertA, alertB}
		ctxQ, cancelQ := context.WithCancel(context.Background())
		doneQ := make(chan error, 1)
		go func() {
			doneQ <- alerts.Put(ctxQ, batch...)
		}()
		synctest.Wait()
		alerts.queueMu.Lock()
		require.Len(t, alerts.pending, 1)
		alerts.queueMu.Unlock()

		// Release the direct Put so the worker begins processing [A, B] and pauses in PreStore(A).
		close(holdCB.release)
		require.NoError(t, <-doneHold)
		<-pauseACB.entered

		// Cancel queued Put and mutate the caller's slice after Put returns.
		cancelQ()
		require.ErrorIs(t, <-doneQ, context.Canceled)
		batch[1] = alertC

		close(pauseACB.release)
		synctest.Wait()

		_, err = alerts.Get(alertB.Fingerprint())
		require.NoError(t, err)
		_, err = alerts.Get(alertC.Fingerprint())
		require.ErrorIs(t, err, store.ErrNotFound)
	})
}

type chainedCallback struct {
	cbs []AlertStoreCallback
}

func (c *chainedCallback) PreStore(alrt *alert.Alert, existing bool) error {
	for _, cb := range c.cbs {
		if err := cb.PreStore(alrt, existing); err != nil {
			return err
		}
	}
	return nil
}

func (c *chainedCallback) PostStore(alrt *alert.Alert, existing bool) {
	for _, cb := range c.cbs {
		cb.PostStore(alrt, existing)
	}
}

func (c *chainedCallback) PostDelete(alrt *alert.Alert) {
	for _, cb := range c.cbs {
		cb.PostDelete(alrt)
	}
}

func (c *chainedCallback) PostGC(fps model.Fingerprints) {
	for _, cb := range c.cbs {
		cb.PostGC(fps)
	}
}

func TestDirectPutDoesNotWaitForQueuedSubscriberDelivery(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cb := &armedBarrierCallback{
			entered: make(chan struct{}),
			release: make(chan struct{}),
		}
		alerts, err := NewAlerts(
			t.Context(),
			time.Hour,
			0,
			cb,
			promslog.NewNopLogger(),
			eventrecorder.NopRecorder(),
			nil,
			nil,
		)
		require.NoError(t, err)
		defer alerts.Close()

		it := alerts.Subscribe("stalled")
		now := time.Now()
		mkAlert := func(i int) *alert.Alert {
			return alert.New(model.Alert{
				Labels:   model.LabelSet{"alertname": "DirectHandoff", "id": model.LabelValue(strconv.Itoa(i))},
				StartsAt: now,
				EndsAt:   now.Add(time.Hour),
			}, now, false)
		}

		// Pre-fill all but one slot of the subscriber channel.
		for i := range alertChannelLength - 1 {
			require.NoError(t, alerts.Put(context.Background(), mkAlert(i)))
		}

		// Arm the barrier for direct Put(A), then enqueue Put(B) behind it.
		cb.armed.Store(true)
		doneA := make(chan error, 1)
		go func() {
			doneA <- alerts.Put(context.Background(), mkAlert(alertChannelLength))
		}()
		<-cb.entered

		doneB := make(chan error, 1)
		go func() {
			doneB <- alerts.Put(context.Background(), mkAlert(alertChannelLength+1))
		}()
		synctest.Wait()
		alerts.queueMu.Lock()
		require.Len(t, alerts.pending, 1)
		alerts.queueMu.Unlock()

		// Release A: it takes the last free buffer slot and must return immediately
		// while B blocks on the full subscriber inside the ingest worker.
		close(cb.release)
		synctest.Wait()

		select {
		case errA := <-doneA:
			require.NoError(t, errA)
		default:
			t.Fatal("direct Put(A) blocked on queued Put(B) subscriber delivery")
		}

		select {
		case errB := <-doneB:
			t.Fatalf("expected queued Put(B) to still be blocked on stalled subscriber, got %v", errB)
		default:
		}

		it.Close()
		require.NoError(t, <-doneB)
	})
}

func TestFanoutSafeWhenGCListenersRunsConcurrently(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		alerts, err := NewAlerts(
			t.Context(),
			time.Hour,
			0,
			noopCallback{},
			promslog.NewNopLogger(),
			eventrecorder.NopRecorder(),
			nil,
			nil,
		)
		require.NoError(t, err)
		defer alerts.Close()

		it1 := alerts.Subscribe("retired-during-fanout")
		it2 := alerts.Subscribe("stalled")

		it1Closed := make(chan struct{})
		go func() {
			defer close(it1Closed)
			for range it1.Next() {
			}
		}()

		now := time.Now()
		mkAlert := func(i int) *alert.Alert {
			return alert.New(model.Alert{
				Labels:   model.LabelSet{"alertname": "FanoutGC", "id": model.LabelValue(strconv.Itoa(i))},
				StartsAt: now,
				EndsAt:   now.Add(time.Hour),
			}, now, false)
		}

		// Fill it2 completely while it1 is continuously drained.
		for i := range alertChannelLength {
			require.NoError(t, alerts.Put(context.Background(), mkAlert(i)))
		}
		synctest.Wait()

		// Trigger a Put whose fan-out snapshots [it1, it2] and blocks sending to it2.
		putDone := make(chan error, 1)
		go func() {
			putDone <- alerts.Put(context.Background(), mkAlert(alertChannelLength))
		}()
		synctest.Wait()

		// Retire it1 and run gcListeners while applyBatch is still blocked on it2.
		// Shard channel closure must be deferred until fan-out finishes.
		it1.Close()
		alerts.gcListeners()
		synctest.Wait()

		select {
		case <-it1Closed:
			t.Fatal("it1 channel was closed while fan-out was still active")
		default:
		}

		// Unblock it2 so applyBatch finishes cleanly without panicking and closes it1.
		it2.Close()
		require.NoError(t, <-putDone)
		<-it1Closed
	})
}
