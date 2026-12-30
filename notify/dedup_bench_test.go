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

package notify

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/prometheus/alertmanager/nflog"
	"github.com/prometheus/alertmanager/nflog/nflogpb"
)

// BenchmarkDedupStage measures the steady-state cost of running a group of
// alerts through the dedup stage, which hashes every alert on every pipeline
// run to compare the group with its notification log entry. The entry is up
// to date, so no notification is due, the common case for a repeat run.
func BenchmarkDedupStage(b *testing.B) {
	const numAlerts = 1000
	alerts := newBenchAlerts(numAlerts)
	logger := promslog.NewNopLogger()
	recv := &nflogpb.Receiver{GroupName: "bench", Integration: "webhook"}
	l := &testNflog{
		logFunc: func(*nflogpb.Receiver, string, []uint64, []uint64, []uint64, *nflog.Store, time.Duration) error {
			return nil
		},
	}
	stage := NewDedupStage(sendResolved(true), l, recv)
	ctx := WithGroupKey(context.Background(), "bench")
	ctx = WithRepeatInterval(ctx, time.Hour)

	// Record the group once so that the timed runs find a current entry.
	ctx, _, err := stage.Exec(ctx, logger, alerts...)
	require.NoError(b, err)
	firing, _ := FiringAlerts(ctx)
	l.qres = []*nflogpb.Entry{{Receiver: recv, FiringAlerts: firing, Timestamp: timestamppb.Now()}}

	b.Run("alerts="+strconv.Itoa(numAlerts), func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			_, out, err := stage.Exec(ctx, logger, alerts...)
			require.NoError(b, err)
			require.Nil(b, out)
		}
	})
}
