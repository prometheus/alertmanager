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

package alert

import (
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/cespare/xxhash/v2"
	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
)

func TestNotificationHash(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name    string
		labels  model.LabelSet
		encoded string
	}{
		{name: "nil"},
		{name: "empty", labels: model.LabelSet{}},
		{
			name:    "single",
			labels:  model.LabelSet{"alertname": "Down"},
			encoded: "alertname\xffDown\xff",
		},
		{
			name:    "sorted",
			labels:  model.LabelSet{"instance": "api-1", "alertname": "Down"},
			encoded: "alertname\xffDown\xffinstance\xffapi-1\xff",
		},
		{
			name:    "empty value",
			labels:  model.LabelSet{"cluster": ""},
			encoded: "cluster\xff\xff",
		},
		{
			name:    "UTF-8",
			labels:  model.LabelSet{"地域": "東京", "alertname": "☃"},
			encoded: "alertname\xff☃\xff地域\xff東京\xff",
		},
		{
			name:    "large value",
			labels:  model.LabelSet{"annotation": model.LabelValue(strings.Repeat("x", 2048))},
			encoded: "annotation\xff" + strings.Repeat("x", 2048) + "\xff",
		},
		{
			name:    "large name",
			labels:  model.LabelSet{model.LabelName(strings.Repeat("x", 4096)): "value"},
			encoded: strings.Repeat("x", 4096) + "\xffvalue\xff",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			a := New(model.Alert{Labels: tc.labels}, time.Time{}, false)
			want := xxhash.Sum64String(tc.encoded)
			require.Equal(t, want, a.NotificationHash())
			require.Equal(t, want, a.NotificationHash(), "cached value must match")
		})
	}

	// Exercise the label-name buffer at and beyond its capacity.
	for _, count := range []int{31, 32, 33, 64} {
		t.Run("labels="+strconv.Itoa(count), func(t *testing.T) {
			t.Parallel()

			labels := make(model.LabelSet, count)
			for i := range count {
				labels[model.LabelName("label_"+strconv.Itoa(i))] = model.LabelValue(strings.Repeat("x", count))
			}
			a := New(model.Alert{Labels: labels}, time.Time{}, false)
			require.Equal(t, legacyNotificationHash(labels), a.NotificationHash())
		})
	}
}

// TestNotificationHashAlignment guards the atomic access on 32-bit platforms,
// where only the first word of an allocated struct is 64-bit aligned.
func TestNotificationHashAlignment(t *testing.T) {
	t.Parallel()

	require.Zero(t, unsafe.Offsetof(Alert{}.notificationHash))
}

func TestNotificationHashLongLabels(t *testing.T) {
	t.Parallel()

	// Include xxHash block boundaries and the former encoding-buffer size.
	for _, size := range []int{31, 32, 33, 1023, 1024, 1025, 4096} {
		t.Run("bytes="+strconv.Itoa(size), func(t *testing.T) {
			t.Parallel()

			labels := model.LabelSet{
				"a": "",
				model.LabelName(strings.Repeat("b", size)): model.LabelValue(strings.Repeat("c", size)),
				"d": "last",
			}
			a := New(model.Alert{Labels: labels}, time.Time{}, false)
			require.Equal(t, legacyNotificationHash(labels), a.NotificationHash())
		})
	}
}

func TestNotificationHashCopyAndMerge(t *testing.T) {
	t.Parallel()

	labels := model.LabelSet{"alertname": "Down", "instance": "api-1"}
	now := time.Now()
	older := New(model.Alert{Labels: labels, StartsAt: now.Add(-time.Hour), EndsAt: now}, now.Add(-time.Minute), false)
	younger := New(model.Alert{Labels: labels, StartsAt: now, EndsAt: now.Add(time.Hour), Annotations: model.LabelSet{"summary": "updated"}}, now, true)
	want := legacyNotificationHash(labels)
	require.Equal(t, want, older.NotificationHash())

	// A copy taken after the first use carries the cached value, one taken
	// before computes its own. MergeFrom preserves the cached value from either
	// side.
	cached := older.Clone()
	cached.EndsAt = now.Add(time.Minute)
	require.Equal(t, want, cached.notificationHash)
	fresh := younger.Clone()
	require.Zero(t, fresh.notificationHash)

	mergedOld := older.Clone()
	mergedOld.MergeFrom(younger, now)
	require.Equal(t, want, mergedOld.notificationHash)
	mergedYoung := younger.Clone()
	mergedYoung.MergeFrom(older, now)
	require.Equal(t, want, mergedYoung.notificationHash)

	for _, a := range []*Alert{older, younger, &cached, &fresh, &mergedOld, &mergedYoung} {
		require.Equal(t, want, a.NotificationHash())
	}

	// Concurrent NotificationHash, Clone, and MergeFrom must not race.
	t.Run("synctest", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			a := New(model.Alert{Labels: labels, StartsAt: now.Add(-time.Hour), EndsAt: now}, now.Add(-time.Minute), false)
			b := New(model.Alert{Labels: labels, StartsAt: now, EndsAt: now.Add(time.Hour)}, now, false)
			go func() {
				require.Equal(t, want, a.NotificationHash())
				require.Equal(t, want, b.NotificationHash())
			}()
			go func() {
				c := a.Clone()
				require.Equal(t, want, c.NotificationHash())
				m1 := a.Clone()
				m1.MergeFrom(b, now)
				require.Equal(t, want, m1.NotificationHash())
				m2 := b.Clone()
				m2.MergeFrom(a, now)
				require.Equal(t, want, m2.NotificationHash())
			}()
			synctest.Wait()
		})
	})

	t.Run("goroutines", func(t *testing.T) {
		for range 100 {
			a := New(model.Alert{Labels: labels, StartsAt: now.Add(-time.Hour), EndsAt: now}, now.Add(-time.Minute), false)
			b := New(model.Alert{Labels: labels, StartsAt: now, EndsAt: now.Add(time.Hour)}, now, false)
			start := make(chan struct{})
			var wg sync.WaitGroup
			wg.Go(func() {
				<-start
				require.Equal(t, want, a.NotificationHash())
				require.Equal(t, want, b.NotificationHash())
			})
			wg.Go(func() {
				<-start
				c := a.Clone()
				require.Equal(t, want, c.NotificationHash())
				m1 := a.Clone()
				m1.MergeFrom(b, now)
				require.Equal(t, want, m1.NotificationHash())
				m2 := b.Clone()
				m2.MergeFrom(a, now)
				require.Equal(t, want, m2.NotificationHash())
			})
			close(start)
			wg.Wait()
		}
	})
}

// legacyNotificationHash is the encoding notify.hashAlert used before the hash
// moved here. Changing it would invalidate entries in existing notification
// logs.
func legacyNotificationHash(labels model.LabelSet) uint64 {
	names := make([]model.LabelName, 0, len(labels))
	for name := range labels {
		names = append(names, name)
	}
	slices.Sort(names)
	var encoded strings.Builder
	for _, name := range names {
		encoded.WriteString(string(name))
		encoded.WriteByte('\xff')
		encoded.WriteString(string(labels[name]))
		encoded.WriteByte('\xff')
	}
	return xxhash.Sum64String(encoded.String())
}

func FuzzNotificationHash(f *testing.F) {
	f.Add([]byte{})
	f.Add([]byte("alertname\x00Down\x00instance\x00api-1"))
	f.Add([]byte("地域\x00東京\x00alertname\x00☃"))
	f.Add([]byte("a\x00b\xffc\x00d\x00"))
	f.Add([]byte("long\x00" + strings.Repeat("x", 2048)))
	f.Add([]byte("a\x00\x00" + strings.Repeat("b", 4096) + "\x00" + strings.Repeat("c", 4096) + "\x00d\x00last"))
	var manyLabels []string
	for i := range 64 {
		manyLabels = append(manyLabels, strconv.Itoa(i), "value")
	}
	f.Add([]byte(strings.Join(manyLabels, "\x00")))
	f.Fuzz(func(t *testing.T, data []byte) {
		parts := strings.Split(string(data), "\x00")
		labels := make(model.LabelSet, len(parts)/2)
		for i := 0; i+1 < len(parts); i += 2 {
			labels[model.LabelName(parts[i])] = model.LabelValue(parts[i+1])
		}
		a := New(model.Alert{Labels: labels}, time.Time{}, false)
		require.Equal(t, legacyNotificationHash(labels), a.NotificationHash())
	})
}

func BenchmarkNotificationHash(b *testing.B) {
	for _, tc := range []struct {
		name   string
		labels model.LabelSet
	}{
		{"labels=3", model.LabelSet{"foo": "the_first_value", "bar": "the_second_value", "another": "value"}},
		{"labels=10", model.LabelSet{
			"alertname": "HighRequestLatency", "cluster": "prod-eu-west-1", "env": "production",
			"instance": "10.0.3.7:9090", "job": "api-server", "namespace": "payments",
			"pod": "api-server-775", "region": "eu-west-1", "severity": "warning", "team": "payments-oncall",
		}},
	} {
		a := New(model.Alert{Labels: tc.labels}, time.Time{}, false)
		b.Run(tc.name+"/first", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				a.notificationHash = 0
				a.NotificationHash()
			}
		})
		b.Run(tc.name+"/cached", func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				a.NotificationHash()
			}
		})
	}
}
