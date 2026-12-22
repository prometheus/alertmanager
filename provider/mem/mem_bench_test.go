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
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/eventrecorder"
)

func benchmarkAlert(id int, now time.Time) *alert.Alert {
	return alert.New(model.Alert{
		Labels: model.LabelSet{
			"alertname": "HighRequestLatency",
			"instance":  model.LabelValue(fmt.Sprintf("host-%d", id%256)),
			"job":       "api",
		},
		Annotations: model.LabelSet{
			"summary": "High latency detected",
		},
		StartsAt: now,
		EndsAt:   now.Add(time.Hour),
	}, now, false)
}

func BenchmarkPutParallelSingleAlert(b *testing.B) {
	for _, subscribers := range []int{0, 2} {
		b.Run(fmt.Sprintf("subscribers=%d", subscribers), func(b *testing.B) {
			reg := prometheus.NewRegistry()
			alerts, err := NewAlerts(b.Context(), time.Hour, 0, nil, promslog.NewNopLogger(), eventrecorder.NopRecorder(), reg, nil)
			if err != nil {
				b.Fatal(err)
			}
			b.Cleanup(alerts.Close)

			for s := range subscribers {
				it := alerts.Subscribe(fmt.Sprintf("sub-%d", s))
				drainDone := make(chan struct{})
				go func() {
					for {
						select {
						case <-drainDone:
							return
						case _, ok := <-it.Next():
							if !ok {
								return
							}
						}
					}
				}()
				b.Cleanup(func() {
					close(drainDone)
					it.Close()
				})
			}

			now := time.Now()
			pool := make([]*alert.Alert, 1024)
			for i := range pool {
				pool[i] = benchmarkAlert(i, now)
			}

			var seq atomic.Uint64
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				ctx := context.Background()
				for pb.Next() {
					idx := int(seq.Add(1)) % len(pool)
					if err := alerts.Put(ctx, pool[idx]); err != nil {
						b.Error(err)
						return
					}
				}
			})
		})
	}
}

func BenchmarkPutBatchAndConcurrentReaders(b *testing.B) {
	alerts, err := NewAlerts(b.Context(), time.Hour, 0, nil, promslog.NewNopLogger(), eventrecorder.NopRecorder(), prometheus.NewRegistry(), nil)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(alerts.Close)

	now := time.Now()
	batch := make([]*alert.Alert, 50)
	for i := range batch {
		batch[i] = benchmarkAlert(i, now)
	}
	if err := alerts.Put(context.Background(), batch...); err != nil {
		b.Fatal(err)
	}
	fp := batch[0].Fingerprint()

	stopReaders := make(chan struct{})
	go func() {
		for {
			select {
			case <-stopReaders:
				return
			default:
				_, _ = alerts.Get(fp)
			}
		}
	}()
	b.Cleanup(func() { close(stopReaders) })

	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		ctx := context.Background()
		for pb.Next() {
			if err := alerts.Put(ctx, batch...); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
