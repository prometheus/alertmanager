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
	"bytes"
	"log/slog"
	"reflect"
	"sort"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/common/model"
)

func TestAlertMerge(t *testing.T) {
	now := time.Now()

	// By convention, alert A is always older than alert B.
	pairs := []struct {
		A, B, Res *Alert
	}{
		{
			// Both alerts have the Timeout flag set.
			// StartsAt is defined by Alert A.
			// EndsAt is defined by Alert B.
			A: New(model.Alert{
				StartsAt: now.Add(-2 * time.Minute),
				EndsAt:   now.Add(2 * time.Minute),
			}, now, true),
			B: New(model.Alert{
				StartsAt: now.Add(-time.Minute),
				EndsAt:   now.Add(3 * time.Minute),
			}, now.Add(time.Minute), true),
			Res: New(model.Alert{
				StartsAt: now.Add(-2 * time.Minute),
				EndsAt:   now.Add(3 * time.Minute),
			}, now.Add(time.Minute), true),
		},
		{
			// Alert A has the Timeout flag set while Alert B has it unset.
			// StartsAt is defined by Alert A.
			// EndsAt is defined by Alert B.
			A: New(model.Alert{
				StartsAt: now.Add(-time.Minute),
				EndsAt:   now.Add(3 * time.Minute),
			}, now, true),
			B: New(model.Alert{
				StartsAt: now,
				EndsAt:   now.Add(2 * time.Minute),
			}, now.Add(time.Minute), false),
			Res: New(model.Alert{
				StartsAt: now.Add(-time.Minute),
				EndsAt:   now.Add(2 * time.Minute),
			}, now.Add(time.Minute), false),
		},
		{
			// Alert A has the Timeout flag unset while Alert B has it set.
			// StartsAt is defined by Alert A.
			// EndsAt is defined by Alert A.
			A: New(model.Alert{
				StartsAt: now.Add(-time.Minute),
				EndsAt:   now.Add(3 * time.Minute),
			}, now, false),
			B: New(model.Alert{
				StartsAt: now,
				EndsAt:   now.Add(2 * time.Minute),
			}, now.Add(time.Minute), true),
			Res: New(model.Alert{
				StartsAt: now.Add(-time.Minute),
				EndsAt:   now.Add(3 * time.Minute),
			}, now.Add(time.Minute), true),
		},
		{
			// Both alerts have the Timeout flag unset and are not resolved.
			// StartsAt is defined by Alert A.
			// EndsAt is defined by Alert A.
			A: New(model.Alert{
				StartsAt: now.Add(-time.Minute),
				EndsAt:   now.Add(3 * time.Minute),
			}, now, false),
			B: New(model.Alert{
				StartsAt: now,
				EndsAt:   now.Add(2 * time.Minute),
			}, now.Add(time.Minute), false),
			Res: New(model.Alert{
				StartsAt: now.Add(-time.Minute),
				EndsAt:   now.Add(3 * time.Minute),
			}, now.Add(time.Minute), false),
		},
		{
			// Both alerts have the Timeout flag unset and are not resolved.
			// StartsAt is defined by Alert A.
			// EndsAt is defined by Alert B.
			A: New(model.Alert{
				StartsAt: now.Add(-time.Minute),
				EndsAt:   now.Add(3 * time.Minute),
			}, now, false),
			B: New(model.Alert{
				StartsAt: now.Add(-time.Minute),
				EndsAt:   now.Add(4 * time.Minute),
			}, now.Add(time.Minute), false),
			Res: New(model.Alert{
				StartsAt: now.Add(-time.Minute),
				EndsAt:   now.Add(4 * time.Minute),
			}, now.Add(time.Minute), false),
		},
		{
			// Both alerts have the Timeout flag unset, A is resolved while B isn't.
			// StartsAt is defined by Alert A.
			// EndsAt is defined by Alert B.
			A: New(model.Alert{
				StartsAt: now.Add(-3 * time.Minute),
				EndsAt:   now.Add(-time.Minute),
			}, now, false),
			B: New(model.Alert{
				StartsAt: now.Add(-2 * time.Minute),
				EndsAt:   now.Add(time.Minute),
			}, now.Add(time.Minute), false),
			Res: New(model.Alert{
				StartsAt: now.Add(-3 * time.Minute),
				EndsAt:   now.Add(time.Minute),
			}, now.Add(time.Minute), false),
		},
		{
			// Both alerts have the Timeout flag unset, B is resolved while A isn't.
			// StartsAt is defined by Alert A.
			// EndsAt is defined by Alert B.
			A: New(model.Alert{
				StartsAt: now.Add(-2 * time.Minute),
				EndsAt:   now.Add(3 * time.Minute),
			}, now, false),
			B: New(model.Alert{
				StartsAt: now.Add(-2 * time.Minute),
				EndsAt:   now,
			}, now.Add(time.Minute), false),
			Res: New(model.Alert{
				StartsAt: now.Add(-2 * time.Minute),
				EndsAt:   now,
			}, now.Add(time.Minute), false),
		},
		{
			// Both alerts are resolved (EndsAt < now).
			// StartsAt is defined by Alert B.
			// EndsAt is defined by Alert A.
			A: New(model.Alert{
				StartsAt: now.Add(-3 * time.Minute),
				EndsAt:   now.Add(-time.Minute),
			}, now.Add(-time.Minute), false),
			B: New(model.Alert{
				StartsAt: now.Add(-4 * time.Minute),
				EndsAt:   now.Add(-2 * time.Minute),
			}, now.Add(time.Minute), false),
			Res: New(model.Alert{
				StartsAt: now.Add(-4 * time.Minute),
				EndsAt:   now.Add(-1 * time.Minute),
			}, now.Add(time.Minute), false),
		},
	}

	for i, p := range pairs {
		t.Run(strconv.Itoa(i), func(t *testing.T) {
			b := p.B.Clone()
			b.MergeFrom(p.A, now)
			if !reflect.DeepEqual(p.Res, &b) {
				t.Errorf("unexpected merged alert %#v", &b)
			}
			a := p.A.Clone()
			a.MergeFrom(p.B, now)
			if !reflect.DeepEqual(p.Res, &a) {
				t.Errorf("unexpected merged alert %#v", &a)
			}
		})
	}
}

func TestAlertSliceSort(t *testing.T) {
	var (
		a1 = New(model.Alert{
			Labels: model.LabelSet{
				"job":       "j1",
				"instance":  "i1",
				"alertname": "an1",
			},
		}, time.Time{}, false)
		a2 = New(model.Alert{
			Labels: model.LabelSet{
				"job":       "j1",
				"instance":  "i1",
				"alertname": "an2",
			},
		}, time.Time{}, false)
		a3 = New(model.Alert{
			Labels: model.LabelSet{
				"job":       "j2",
				"instance":  "i1",
				"alertname": "an1",
			},
		}, time.Time{}, false)
		a4 = New(model.Alert{
			Labels: model.LabelSet{
				"alertname": "an1",
			},
		}, time.Time{}, false)
		a5 = New(model.Alert{
			Labels: model.LabelSet{
				"alertname": "an2",
			},
		}, time.Time{}, false)
	)

	cases := []struct {
		alerts AlertSlice
		exp    AlertSlice
	}{
		{
			alerts: AlertSlice{a2, a1},
			exp:    AlertSlice{a1, a2},
		},
		{
			alerts: AlertSlice{a3, a2, a1},
			exp:    AlertSlice{a1, a2, a3},
		},
		{
			alerts: AlertSlice{a4, a2, a4},
			exp:    AlertSlice{a2, a4, a4},
		},
		{
			alerts: AlertSlice{a5, a4},
			exp:    AlertSlice{a4, a5},
		},
	}

	for _, tc := range cases {
		sort.Stable(tc.alerts)
		if !reflect.DeepEqual(tc.alerts, tc.exp) {
			t.Fatalf("expected %v but got %v", tc.exp, tc.alerts)
		}
	}
}

func TestAlertSliceLogValue(t *testing.T) {
	makeAlert := func(name string) *Alert {
		return New(model.Alert{
			Labels: model.LabelSet{
				model.AlertNameLabel: model.LabelValue(name),
			},
		}, time.Time{}, false)
	}

	cases := []struct {
		name   string
		alerts AlertSlice
		want   string
	}{
		{
			name:   "empty",
			alerts: AlertSlice{},
			want:   "",
		},
		{
			name:   "single alert",
			alerts: AlertSlice{makeAlert("CPUHigh")},
			want:   "CPUHigh: 1",
		},
		{
			name: "multiple same name",
			alerts: AlertSlice{
				makeAlert("CPUHigh"),
				makeAlert("CPUHigh"),
				makeAlert("CPUHigh"),
			},
			want: "CPUHigh: 3",
		},
		{
			name: "multiple different names",
			alerts: AlertSlice{
				makeAlert("CPUHigh"),
				makeAlert("MemoryLow"),
				makeAlert("CPUHigh"),
				makeAlert("DiskFull"),
				makeAlert("MemoryLow"),
			},
			want: "CPUHigh: 2, MemoryLow: 2, DiskFull: 1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.alerts.LogValue().String()
			if got != tc.want {
				t.Errorf("LogValue() = %q, want %q", got, tc.want)
			}

			// Exercise through slog to see the actual log output.
			var buf bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
			logger.Debug("flushing", "numAlerts", len(tc.alerts), "alerts", tc.alerts)
			t.Logf("slog output: %s", buf.String())
		})
	}
}

func TestAlertFingerprint(t *testing.T) {
	labels := model.LabelSet{"alertname": "test", "instance": "a"}
	want := labels.Fingerprint()

	a := New(model.Alert{Labels: labels}, time.Time{}, false)
	if got := a.Fingerprint(); got != want {
		t.Fatalf("got %v, want %v", got, want)
	}
	if got := a.LabelSet().Fingerprint(); got != want {
		t.Fatalf("LabelSet: got %v, want %v", got, want)
	}

	// The fingerprint is carried over by MergeFrom, whichever side is younger.
	now := time.Now()
	older := New(model.Alert{Labels: labels, StartsAt: now.Add(-time.Hour), EndsAt: now}, now.Add(-time.Minute), false)
	younger := New(model.Alert{Labels: labels, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}, now, false)
	o := older.Clone()
	o.MergeFrom(younger, now)
	if got := o.Fingerprint(); got != want {
		t.Fatalf("merge (older receiver): got %v, want %v", got, want)
	}
	y := younger.Clone()
	y.MergeFrom(older, now)
	if got := y.Fingerprint(); got != want {
		t.Fatalf("merge (younger receiver): got %v, want %v", got, want)
	}
}

func BenchmarkAlertMerge(b *testing.B) {
	labels := model.LabelSet{"alertname": "test", "instance": "a"}
	now := time.Now()
	older := New(model.Alert{Labels: labels, StartsAt: now.Add(-time.Hour), EndsAt: now.Add(time.Hour)}, now.Add(-time.Minute), false)
	_ = older.NotificationHash()
	younger := New(model.Alert{Labels: labels, StartsAt: now.Add(-time.Minute), EndsAt: now.Add(2 * time.Hour)}, now, false)

	b.Run("older_into_younger", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			y := younger.Clone()
			y.MergeFrom(older, now)
		}
	})
	b.Run("younger_into_older", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			o := older.Clone()
			o.MergeFrom(younger, now)
		}
	})
}
