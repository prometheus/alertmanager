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
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	prom_testutil "github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/featurecontrol"
)

func TestMetricsInitializeFailedRecipients(t *testing.T) {
	t.Run("integration labels", func(t *testing.T) {
		metrics := NewMetrics(prometheus.NewRegistry(), featurecontrol.NoopFlags{})
		require.Zero(t, prom_testutil.CollectAndCount(metrics.numNotificationRecipientsFailedTotal))

		metrics.InitializeFor(nil)
		require.Positive(t, prom_testutil.CollectAndCount(metrics.numNotificationRecipientsFailedTotal))
		require.Zero(t, prom_testutil.ToFloat64(metrics.numNotificationRecipientsFailedTotal.WithLabelValues("email")))
	})

	t.Run("receiver name labels", func(t *testing.T) {
		ff, err := featurecontrol.NewFlags(promslog.NewNopLogger(), featurecontrol.FeatureReceiverNameInMetrics)
		require.NoError(t, err)
		metrics := NewMetrics(prometheus.NewRegistry(), ff)
		integrations := []Integration{{name: "email"}}

		metrics.InitializeFor(map[string][]Integration{"receiver-a": integrations})
		require.Equal(t, 1, prom_testutil.CollectAndCount(metrics.numNotificationRecipientsFailedTotal))
		metrics.numNotificationRecipientsFailedTotal.WithLabelValues("email", "receiver-a").Inc()

		metrics.InitializeFor(map[string][]Integration{"receiver-b": integrations})
		require.Equal(t, 1, prom_testutil.CollectAndCount(metrics.numNotificationRecipientsFailedTotal))
		require.Zero(t, prom_testutil.ToFloat64(metrics.numNotificationRecipientsFailedTotal.WithLabelValues("email", "receiver-b")))
	})
}
