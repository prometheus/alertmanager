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

package receiver

import (
	"testing"

	commoncfg "github.com/prometheus/common/config"
	"github.com/stretchr/testify/require"

	amcommoncfg "github.com/prometheus/alertmanager/config/common"
	"github.com/prometheus/alertmanager/notify/webhook"

	"github.com/prometheus/alertmanager/config"
	"github.com/prometheus/alertmanager/notify"
)

type sendResolved bool

func (s sendResolved) SendResolved() bool { return bool(s) }

func TestBuildReceiverIntegrations(t *testing.T) {
	for _, tc := range []struct {
		receiver config.Receiver
		err      bool
		exp      []notify.Integration
	}{
		{
			receiver: config.Receiver{
				Name: "foo",
				WebhookConfigs: []*webhook.WebhookConfig{
					{
						HTTPConfig: &commoncfg.HTTPClientConfig{},
					},
					{
						HTTPConfig: &commoncfg.HTTPClientConfig{},
						NotifierConfig: amcommoncfg.NotifierConfig{
							VSendResolved: true,
						},
					},
				},
			},
			exp: []notify.Integration{
				notify.NewIntegration(nil, sendResolved(false), "webhook", 0, "foo"),
				notify.NewIntegration(nil, sendResolved(true), "webhook", 1, "foo"),
			},
		},
		{
			receiver: config.Receiver{
				Name: "foo",
				WebhookConfigs: []*webhook.WebhookConfig{
					{
						HTTPConfig: &commoncfg.HTTPClientConfig{
							TLSConfig: commoncfg.TLSConfig{
								CAFile: "not_existing",
							},
						},
					},
				},
			},
			err: true,
		},
	} {
		t.Run("", func(t *testing.T) {
			integrations, err := BuildReceiverIntegrations(tc.receiver, nil, nil)
			if tc.err {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Len(t, integrations, len(tc.exp))
			for i := range tc.exp {
				require.Equal(t, tc.exp[i].SendResolved(), integrations[i].SendResolved())
				require.Equal(t, tc.exp[i].Name(), integrations[i].Name())
				require.Equal(t, tc.exp[i].Index(), integrations[i].Index())
			}
		})
	}
}

func TestBuildReceiverIntegrationResults(t *testing.T) {
	t.Parallel()

	receiver := config.Receiver{
		Name: "foo",
		WebhookConfigs: []*webhook.WebhookConfig{
			{
				HTTPConfig: &commoncfg.HTTPClientConfig{},
			},
			{
				HTTPConfig: &commoncfg.HTTPClientConfig{
					TLSConfig: commoncfg.TLSConfig{
						CAFile: "not_existing",
					},
				},
			},
			{
				HTTPConfig: &commoncfg.HTTPClientConfig{},
				NotifierConfig: amcommoncfg.NotifierConfig{
					VSendResolved: true,
				},
			},
		},
	}

	results := BuildReceiverIntegrationResults(receiver, nil, nil)
	require.Len(t, results, 3)

	for i, r := range results {
		require.Equal(t, "webhook", r.Integration.Name())
		require.Equal(t, i, r.Integration.Index())
	}
	require.NoError(t, results[0].Err)
	require.Error(t, results[1].Err)
	require.NoError(t, results[2].Err)
	require.True(t, results[2].Integration.SendResolved())

	// BuildReceiverIntegrations drops the integration that failed to build
	// and reports its error.
	integrations, err := BuildReceiverIntegrations(receiver, nil, nil)
	require.Error(t, err)
	require.ErrorContains(t, err, results[1].Err.Error())
	require.Len(t, integrations, 2)
	require.Equal(t, 0, integrations[0].Index())
	require.Equal(t, 2, integrations[1].Index())
}
