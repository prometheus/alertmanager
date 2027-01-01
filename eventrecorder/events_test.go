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

package eventrecorder

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/alert"
	events "github.com/prometheus/alertmanager/eventrecorder/events/v2"
	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/alertmanager/silence/silencepb"
)

func TestAlertEventSnapshotsLabels(t *testing.T) {
	a := alert.New(model.Alert{
		Labels: model.LabelSet{"alertname": "Down", "severity": "warning"}, Annotations: model.LabelSet{"summary": "test"},
		StartsAt: time.Now(), EndsAt: time.Now().Add(time.Hour),
	}, time.Time{}, false)
	fingerprint := a.Fingerprint()
	event := NewAlertCreatedEvent(a)

	a.Labels["severity"] = "critical"
	a.Annotations["summary"] = "changed"

	got := event.message.GetAlertCreated().Alert
	require.Equal(t, uint64(fingerprint), got.Fingerprint)
	require.Equal(t, "warning", got.Labels["severity"])
	require.Equal(t, "test", got.Annotations["summary"])
}

func TestGroupedAlertUsesAlertFingerprint(t *testing.T) {
	a := alert.New(model.Alert{Labels: model.LabelSet{"alertname": "Down", "instance": "api-1"}}, time.Time{}, false)
	fingerprint := a.Fingerprint()

	grouped := NewGroupedAlert(a)
	require.Equal(t, uint64(fingerprint), grouped.message.Fingerprint)
	require.Equal(t, uint64(fingerprint), grouped.message.Details.Fingerprint)

	reference := NewGroupedAlertReference(fingerprint)
	require.Equal(t, uint64(fingerprint), reference.message.Fingerprint)
	require.Nil(t, reference.message.Details)
}

func TestSilenceEventSnapshotsAnnotationsAndMatchers(t *testing.T) {
	silence := &silencepb.Silence{
		Annotations: map[string]string{"owner": "ops"},
		MatcherSets: []*silencepb.MatcherSet{{Matchers: []*silencepb.Matcher{{
			Type: silencepb.Matcher_EQUAL, Name: "service", Pattern: "api",
		}}}},
		ReceiverMatcherSets: []*silencepb.MatcherSet{{Matchers: []*silencepb.Matcher{{
			Type: silencepb.Matcher_EQUAL, Name: "team", Pattern: "platform",
		}}}},
	}
	event := NewSilenceCreatedEvent(silence)

	silence.Annotations["owner"] = "changed"
	silence.MatcherSets[0].Matchers[0].Pattern = "changed"
	silence.ReceiverMatcherSets[0].Matchers[0].Pattern = "changed"

	got := event.message.GetSilenceCreated().Silence
	require.Equal(t, "ops", got.Annotations["owner"])
	require.Equal(t, "api", got.Matchers[0].Pattern)
	require.Equal(t, "platform", got.ReceiverMatcherSets[0].Matchers[0].Pattern)
}

func TestInhibitRuleSnapshot(t *testing.T) {
	source, err := labels.NewMatcher(labels.MatchEqual, "severity", "critical")
	require.NoError(t, err)
	target, err := labels.NewMatcher(labels.MatchEqual, "severity", "warning")
	require.NoError(t, err)
	equal := []model.LabelName{"cluster", "alertname"}

	rule := NewInhibitRule("my-rule", labels.Matchers{source}, labels.Matchers{target}, equal)
	equal[0] = "changed"

	require.Equal(t, "my-rule", rule.message.Name)
	require.Equal(t, []string{"alertname", "cluster"}, rule.message.EqualLabels)
	require.Equal(t, "severity", rule.message.SourceMatchers[0].Name)
}

func TestEventTypeName(t *testing.T) {
	require.Equal(t, "unknown", (EventData{}).typeName())
	require.Equal(t, "unknown", (Event{}).typeName())
	require.Equal(t, "alert_created", NewAlertCreatedEvent(nil).typeName())
}

func TestConstructorsHandleNilMatchers(t *testing.T) {
	require.NotPanics(t, func() {
		group := NewAlertGroup("", nil, "", "", []labels.Matchers{{nil}}, "", "")
		require.Empty(t, group.message.Matchers)
		require.Empty(t, group.message.MatcherSets)
		event := NewSilenceCreatedEvent(&silencepb.Silence{
			Matchers:            []*silencepb.Matcher{nil},
			MatcherSets:         []*silencepb.MatcherSet{nil, {Matchers: []*silencepb.Matcher{nil}}},
			ReceiverMatcherSets: []*silencepb.MatcherSet{nil, {Matchers: []*silencepb.Matcher{nil}}},
		})
		silence := event.message.GetSilenceCreated().Silence
		require.Empty(t, silence.Matchers)
		require.Len(t, silence.MatcherSets, 1)
		require.Empty(t, silence.MatcherSets[0].Matchers)
		require.Len(t, silence.ReceiverMatcherSets, 1)
		require.Empty(t, silence.ReceiverMatcherSets[0].Matchers)
		enveloped := event.withMetadata(nil, "", 0)
		_, err := enveloped.MarshalJSON()
		require.NoError(t, err)
		_, err = enveloped.MarshalProtobuf()
		require.NoError(t, err)
	})
}

func TestSilenceEventPreservesLegacyMatchers(t *testing.T) {
	event := NewSilenceCreatedEvent(&silencepb.Silence{
		Matchers: []*silencepb.Matcher{{Type: silencepb.Matcher_REGEXP, Name: "service", Pattern: "api.*"}},
		MatcherSets: []*silencepb.MatcherSet{{Matchers: []*silencepb.Matcher{{
			Type: silencepb.Matcher_EQUAL, Name: "fallback", Pattern: "ignored",
		}}}},
	})

	got := event.message.GetSilenceCreated().Silence.Matchers
	require.Len(t, got, 1)
	require.Equal(t, "service", got[0].Name)
	require.Equal(t, "api.*", got[0].Pattern)
}

func TestSilenceMatcherToEvents(t *testing.T) {
	cases := []struct {
		in   *silencepb.Matcher
		want *events.Matcher
	}{
		{
			in:   &silencepb.Matcher{Type: silencepb.Matcher_EQUAL, Name: "service", Pattern: "api"},
			want: &events.Matcher{Type: events.Matcher_TYPE_EQUAL, Name: "service", Pattern: "api", Rendered: `service="api"`},
		},
		{
			in:   &silencepb.Matcher{Type: silencepb.Matcher_NOT_EQUAL, Name: "service", Pattern: `api"1`},
			want: &events.Matcher{Type: events.Matcher_TYPE_NOT_EQUAL, Name: "service", Pattern: `api"1`, Rendered: `service!="api\"1"`},
		},
		{
			in:   &silencepb.Matcher{Type: silencepb.Matcher_REGEXP, Name: "service", Pattern: "api.*"},
			want: &events.Matcher{Type: events.Matcher_TYPE_REGEXP, Name: "service", Pattern: "api.*", Rendered: `service=~"api.*"`},
		},
		{
			in:   &silencepb.Matcher{Type: silencepb.Matcher_NOT_REGEXP, Name: "a b", Pattern: "api.*"},
			want: &events.Matcher{Type: events.Matcher_TYPE_NOT_REGEXP, Name: "a b", Pattern: "api.*", Rendered: `"a b"!~"api.*"`},
		},
		{
			in:   &silencepb.Matcher{Type: silencepb.Matcher_Type(99), Name: "service", Pattern: "api"},
			want: &events.Matcher{Type: events.Matcher_TYPE_UNSPECIFIED, Name: "service", Pattern: "api"},
		},
	}
	for _, tc := range cases {
		require.Equal(t, tc.want, silenceMatcherToEvents(tc.in))
	}
}

func BenchmarkSilenceMatcherToEvents(b *testing.B) {
	b.Run("equal", func(b *testing.B) {
		m := &silencepb.Matcher{Type: silencepb.Matcher_EQUAL, Name: "service", Pattern: "api"}
		b.ReportAllocs()
		for b.Loop() {
			_ = silenceMatcherToEvents(m)
		}
	})
	b.Run("regexp", func(b *testing.B) {
		m := &silencepb.Matcher{Type: silencepb.Matcher_REGEXP, Name: "service", Pattern: "api-(staging|prod)-[0-9]+"}
		b.ReportAllocs()
		for b.Loop() {
			_ = silenceMatcherToEvents(m)
		}
	})
}

func TestNilMatchersAreAbsentFromJSON(t *testing.T) {
	event := NewAlertGroupedEvent(NewAlertGroup("", nil, "", "", []labels.Matchers{{nil}}, "", ""), NewGroupedAlertReference(1)).withMetadata(nil, "", 0)
	data, err := event.MarshalJSON()
	require.NoError(t, err)

	var decoded map[string]any
	require.NoError(t, json.Unmarshal(data, &decoded))
	groupInfo := decoded["data"].(map[string]any)["alertGrouped"].(map[string]any)["groupInfo"].(map[string]any)
	require.NotContains(t, groupInfo, "matchers")
	require.NotContains(t, groupInfo, "matcherSets")
}

func TestEventConstructors(t *testing.T) {
	group := NewAlertGroup("", nil, "", "", nil, "", "")
	grouped := NewGroupedAlertReference(1)
	rule := NewInhibitRule("", nil, nil, nil)
	constructed := []EventData{
		NewAlertmanagerStartupEvent("", ""),
		NewAlertmanagerShutdownEvent(),
		NewAlertCreatedEvent(nil),
		NewAlertGroupedEvent(group, grouped),
		NewAlertResolvedEvent(group, grouped),
		NewNotificationEvent(Notification{Group: group}),
		NewSilenceMutedAlertEvent(nil, 0, nil),
		NewSilenceCreatedEvent(nil),
		NewSilenceUpdatedEvent(nil),
		NewInhibitionMutedAlertEvent([]InhibitRule{rule}, 0, nil, nil),
	}

	for _, event := range constructed {
		require.NotNil(t, event.message.EventType)
	}
}

func TestNewAlertGroupAggregation(t *testing.T) {
	api, err := labels.NewMatcher(labels.MatchEqual, "service", "api")
	require.NoError(t, err)
	db, err := labels.NewMatcher(labels.MatchEqual, "service", "db")
	require.NoError(t, err)

	single := NewAlertGroup("key", nil, "id", "receiver", []labels.Matchers{{api}}, "uuid", "aggregation-1")
	require.Equal(t, "aggregation-1", single.message.GetAggregation())
	require.Equal(t, "uuid", single.message.GetGroupUuid())
	require.Len(t, single.message.GetMatchers(), 1)
	require.Equal(t, `service="api"`, single.message.GetMatchers()[0].GetRendered())
	require.Len(t, single.message.GetMatcherSets(), 1)
	require.Equal(t, single.message.GetMatchers(), single.message.GetMatcherSets()[0].GetMatchers())

	multi := NewAlertGroup("key", nil, "id", "receiver", []labels.Matchers{{api}, {db}}, "uuid", "pages")
	require.Empty(t, multi.message.GetMatchers())
	require.Len(t, multi.message.GetMatcherSets(), 2)
	require.Equal(t, `service="api"`, multi.message.GetMatcherSets()[0].GetMatchers()[0].GetRendered())
	require.Equal(t, `service="db"`, multi.message.GetMatcherSets()[1].GetMatchers()[0].GetRendered())

	withRoot := NewAlertGroup("key", nil, "id", "receiver", []labels.Matchers{nil, {db}}, "uuid", "pages")
	require.Empty(t, withRoot.message.GetMatchers())
	require.Len(t, withRoot.message.GetMatcherSets(), 2)
	require.Empty(t, withRoot.message.GetMatcherSets()[0].GetMatchers())
	require.Equal(t, `service="db"`, withRoot.message.GetMatcherSets()[1].GetMatchers()[0].GetRendered())
}
