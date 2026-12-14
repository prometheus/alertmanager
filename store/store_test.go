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
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/alert"
)

func TestSetGet(t *testing.T) {
	a := NewAlerts()
	alrt := alert.New(model.Alert{}, time.Now(), false)
	require.NoError(t, a.Set(alrt))
	want := alrt.Fingerprint()
	got, err := a.Get(want)

	require.NoError(t, err)
	require.Equal(t, want, got.Fingerprint())
}

func TestDeleteIfNotModified(t *testing.T) {
	t.Run("unmodified alert should be deleted", func(t *testing.T) {
		a := NewAlerts()
		a1 := alert.New(model.Alert{
			Labels: model.LabelSet{
				"foo": "bar",
			},
		}, time.Now().Add(-time.Second), false)
		require.NoError(t, a.Set(a1))

		// a1 should be deleted as it has not been modified.
		a.DeleteIfNotModified(alert.AlertSlice{a1}, false)
		got, err := a.Get(a1.Fingerprint())
		require.Equal(t, ErrNotFound, err)
		require.Nil(t, got)
	})

	t.Run("modified alert should not be deleted", func(t *testing.T) {
		a := NewAlerts()
		a1 := alert.New(model.Alert{
			Labels: model.LabelSet{
				"foo": "bar",
			},
		}, time.Now(), false)
		require.NoError(t, a.Set(a1))

		// Make a copy of a1 that is older, but do not put it.
		// We want to make sure a1 is not deleted.
		a2 := alert.New(model.Alert{
			Labels: model.LabelSet{
				"foo": "bar",
			},
		}, time.Now().Add(-time.Second), false)
		require.True(t, a2.UpdatedAt.Before(a1.UpdatedAt))
		a.DeleteIfNotModified(alert.AlertSlice{a2}, false)
		// a1 should not be deleted.
		got, err := a.Get(a1.Fingerprint())
		require.NoError(t, err)
		require.Equal(t, a1, got)

		// Make another copy of a1 that is older, but do not put it.
		// We want to make sure a2 is not deleted here either.
		a3 := alert.New(model.Alert{
			Labels: model.LabelSet{
				"foo": "bar",
			},
		}, time.Now().Add(time.Second), false)
		require.True(t, a3.UpdatedAt.After(a1.UpdatedAt))
		a.DeleteIfNotModified(alert.AlertSlice{a3}, false)
		// a1 should not be deleted.
		got, err = a.Get(a1.Fingerprint())
		require.NoError(t, err)
		require.Equal(t, a1, got)
	})

	t.Run("should not delete other alerts", func(t *testing.T) {
		a := NewAlerts()
		a1 := alert.New(model.Alert{
			Labels: model.LabelSet{
				"foo": "bar",
			},
		}, time.Now(), false)
		a2 := alert.New(model.Alert{
			Labels: model.LabelSet{
				"bar": "baz",
			},
		}, time.Now(), false)
		require.NoError(t, a.Set(a1))
		require.NoError(t, a.Set(a2))

		// Deleting a1 should not delete a2.
		require.NoError(t, a.DeleteIfNotModified(alert.AlertSlice{a1}, true))
		// a1 should be deleted.
		got, err := a.Get(a1.Fingerprint())
		require.Equal(t, ErrNotFound, err)
		require.False(t, a.Destroyed())
		require.Nil(t, got)
		// a2 should not be deleted.
		got, err = a.Get(a2.Fingerprint())
		require.NoError(t, err)
		require.Equal(t, a2, got)
	})
}

func TestGC(t *testing.T) {
	now := time.Now()
	newAlert := func(key string, start, end time.Duration) *alert.Alert {
		return alert.New(model.Alert{
			Labels:   model.LabelSet{model.LabelName(key): "b"},
			StartsAt: now.Add(start * time.Minute),
			EndsAt:   now.Add(end * time.Minute),
		}, time.Time{}, false)
	}
	active := []*alert.Alert{
		newAlert("b", 10, 20),
		newAlert("c", -10, 10),
	}
	resolved := []*alert.Alert{
		newAlert("a", -10, -5),
		newAlert("d", -10, -1),
	}
	s := NewAlerts()
	var (
		n           int
		done        = make(chan struct{})
		ctx, cancel = context.WithCancel(context.Background())
	)
	s.SetGCCallback(func(a []*alert.Alert) {
		n += len(a)
		if n >= len(resolved) {
			cancel()
		}
	})
	for _, alrt := range append(active, resolved...) {
		require.NoError(t, s.Set(alrt))
	}
	go func() {
		s.Run(ctx, 10*time.Millisecond)
		close(done)
	}()
	select {
	case <-done:
		break
	case <-time.After(1 * time.Second):
		t.Fatal("garbage collection didn't complete in time")
	}

	for _, alrt := range active {
		if _, err := s.Get(alrt.Fingerprint()); err != nil {
			t.Errorf("alert %v should not have been gc'd", alrt)
		}
	}
	for _, alrt := range resolved {
		if _, err := s.Get(alrt.Fingerprint()); err == nil {
			t.Errorf("alert %v should have been gc'd", alrt)
		}
	}
	require.Len(t, resolved, n)
}

func TestSwapReturnsPrevious(t *testing.T) {
	t.Parallel()
	a := NewAlerts()

	a1 := alert.New(model.Alert{Labels: model.LabelSet{"foo": "bar"}, EndsAt: time.Now().Add(time.Hour)}, time.Now(), false)
	prev, err := a.Swap(a1)
	require.NoError(t, err)
	require.Nil(t, prev, "no previous alert on first insert")

	a2 := *a1
	a2.Annotations = model.LabelSet{"summary": "changed"}
	prev, err = a.Swap(&a2)
	require.NoError(t, err)
	require.Same(t, a1, prev, "Swap must return the alert it replaced")

	got, err := a.Get(a1.Fingerprint())
	require.NoError(t, err)
	require.Same(t, &a2, got)

	other := alert.New(model.Alert{Labels: model.LabelSet{"foo": "baz"}, EndsAt: time.Now().Add(time.Hour)}, time.Now(), false)
	prev, err = a.Swap(other)
	require.NoError(t, err)
	require.Nil(t, prev, "a different fingerprint has no previous alert")
}

func TestBatch(t *testing.T) {
	t.Parallel()
	now := time.Now()
	a := NewAlerts().WithPerAlertLimit(2)

	a1 := alert.New(model.Alert{Labels: model.LabelSet{"alertname": "A", "id": "1"}, EndsAt: now.Add(time.Hour)}, now, false)
	a2 := alert.New(model.Alert{Labels: model.LabelSet{"alertname": "A", "id": "2"}, EndsAt: now.Add(time.Hour)}, now, false)
	a3 := alert.New(model.Alert{Labels: model.LabelSet{"alertname": "A", "id": "3"}, EndsAt: now.Add(time.Hour)}, now, false)

	a.Batch(func(tx *BatchTx) {
		_, err := tx.Get(a1.Fingerprint())
		require.ErrorIs(t, err, ErrNotFound)

		require.NoError(t, tx.Set(a1))
		got, err := tx.Get(a1.Fingerprint())
		require.NoError(t, err)
		require.Same(t, a1, got)

		prev, err := tx.Swap(a2)
		require.NoError(t, err)
		require.Nil(t, prev)

		require.ErrorIs(t, tx.Set(a3), ErrLimited)
	})

	require.Equal(t, 2, a.Len())
	require.NoError(t, a.DeleteIfNotModified(alert.AlertSlice{a1, a2}, true))
	a.Batch(func(tx *BatchTx) {
		require.ErrorIs(t, tx.Set(a1), ErrDestroyed)
	})
}
