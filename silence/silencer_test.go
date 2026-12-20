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

package silence

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/model"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/prometheus/alertmanager/alert"
	"github.com/prometheus/alertmanager/eventrecorder"
	"github.com/prometheus/alertmanager/labelset"
	"github.com/prometheus/alertmanager/marker"
	pb "github.com/prometheus/alertmanager/silence/silencepb"
)

// checkMutes checks that the marker recorded the expected silenced state
// for the given target after a Mutes() call.
func checkMutes(t *testing.T, m marker.AlertMarker, target model.LabelSet, wantSilenced bool, msgAndArgs ...any) {
	t.Helper()
	fp := target.Fingerprint()
	status := m.Status(fp)
	if wantSilenced {
		require.Equal(t, alert.AlertStateSuppressed, status.State, msgAndArgs...)
		require.NotEmpty(t, status.SilencedBy, msgAndArgs...)
	} else {
		require.Empty(t, status.SilencedBy, msgAndArgs...)
	}
}

func TestSilencer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ss, err := New(Options{Metrics: prometheus.NewRegistry(), Retention: time.Hour})
		require.NoError(t, err)

		now := ss.nowUTC()

		s := NewSilencer(ss, promslog.NewNopLogger(), eventrecorder.NopRecorder())

		m := marker.NewAlertMarker()
		ctx := marker.WithContext(t.Context(), m)

		require.False(t, s.Mutes(ctx, labelset.FromModel(model.LabelSet{"foo": "bar"})), "expected alert not silenced without any silences")
		checkMutes(t, m, model.LabelSet{"foo": "bar"}, false, "expected marker not silenced without any silences")

		sil1 := &pb.Silence{
			MatcherSets: []*pb.MatcherSet{{
				Matchers: []*pb.Matcher{{Name: "foo", Pattern: "baz"}},
			}},
			StartsAt: timestamppb.New(now.Add(-time.Hour)),
			EndsAt:   timestamppb.New(now.Add(5 * time.Minute)),
		}
		require.NoError(t, ss.Set(t.Context(), sil1))

		m = marker.NewAlertMarker()
		ctx = marker.WithContext(t.Context(), m)
		require.False(t, s.Mutes(ctx, labelset.FromModel(model.LabelSet{"foo": "bar"})), "expected alert not silenced by non-matching silence")
		checkMutes(t, m, model.LabelSet{"foo": "bar"}, false, "expected marker not silenced by non-matching silence")

		sil2 := &pb.Silence{
			MatcherSets: []*pb.MatcherSet{{
				Matchers: []*pb.Matcher{{Name: "foo", Pattern: "bar"}},
			}},
			StartsAt: timestamppb.New(now.Add(-time.Hour)),
			EndsAt:   timestamppb.New(now.Add(5 * time.Minute)),
		}
		require.NoError(t, ss.Set(t.Context(), sil2))
		require.NotEmpty(t, sil2.Id)

		m = marker.NewAlertMarker()
		ctx = marker.WithContext(t.Context(), m)
		require.True(t, s.Mutes(ctx, labelset.FromModel(model.LabelSet{"foo": "bar"})), "expected alert silenced by matching silence")
		checkMutes(t, m, model.LabelSet{"foo": "bar"}, true, "expected marker silenced by matching silence")

		// One hour passes, silence expires.
		time.Sleep(time.Hour)
		now = ss.nowUTC()

		m = marker.NewAlertMarker()
		ctx = marker.WithContext(t.Context(), m)
		require.False(t, s.Mutes(ctx, labelset.FromModel(model.LabelSet{"foo": "bar"})), "expected alert not silenced by expired silence")
		checkMutes(t, m, model.LabelSet{"foo": "bar"}, false, "expected marker not silenced by expired silence")

		// Update silence to start in the future.
		err = ss.Set(t.Context(), &pb.Silence{
			Id: sil2.Id,
			MatcherSets: []*pb.MatcherSet{{
				Matchers: []*pb.Matcher{{Name: "foo", Pattern: "bar"}},
			}},
			StartsAt: timestamppb.New(now.Add(time.Hour)),
			EndsAt:   timestamppb.New(now.Add(3 * time.Hour)),
		})
		require.NoError(t, err)

		m = marker.NewAlertMarker()
		ctx = marker.WithContext(t.Context(), m)
		require.False(t, s.Mutes(ctx, labelset.FromModel(model.LabelSet{"foo": "bar"})), "expected alert not silenced by future silence")
		checkMutes(t, m, model.LabelSet{"foo": "bar"}, false, "expected marker not silenced by future silence")

		// Two hours pass, silence becomes active.
		time.Sleep(2 * time.Hour)
		now = ss.nowUTC()

		// Exposes issue #2426.
		m = marker.NewAlertMarker()
		ctx = marker.WithContext(t.Context(), m)
		require.True(t, s.Mutes(ctx, labelset.FromModel(model.LabelSet{"foo": "bar"})), "expected alert silenced by activated silence")
		checkMutes(t, m, model.LabelSet{"foo": "bar"}, true, "expected marker silenced by activated silence")

		err = ss.Set(t.Context(), &pb.Silence{
			MatcherSets: []*pb.MatcherSet{{
				Matchers: []*pb.Matcher{{Name: "foo", Pattern: "b..", Type: pb.Matcher_REGEXP}},
			}},
			StartsAt: timestamppb.New(now.Add(time.Hour)),
			EndsAt:   timestamppb.New(now.Add(3 * time.Hour)),
		})
		require.NoError(t, err)

		// Note that issue #2426 doesn't apply anymore because we added a new silence.
		m = marker.NewAlertMarker()
		ctx = marker.WithContext(t.Context(), m)
		require.True(t, s.Mutes(ctx, labelset.FromModel(model.LabelSet{"foo": "bar"})), "expected alert still silenced by activated silence")
		checkMutes(t, m, model.LabelSet{"foo": "bar"}, true, "expected marker still silenced by activated silence")

		// Two hours pass, first silence expires, overlapping second silence becomes active.
		time.Sleep(2 * time.Hour)

		// Another variant of issue #2426 (overlapping silences).
		m = marker.NewAlertMarker()
		ctx = marker.WithContext(t.Context(), m)
		require.True(t, s.Mutes(ctx, labelset.FromModel(model.LabelSet{"foo": "bar"})), "expected alert silenced by activated second silence")
		checkMutes(t, m, model.LabelSet{"foo": "bar"}, true, "expected marker silenced by activated second silence")
	})
}

func TestSilencerQueryErrorsPreserveCacheAndMarker(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name   string
		cached bool
		cancel bool
	}{
		{name: "canceled old-silence query", cached: true, cancel: true},
		{name: "failed new-silence query with empty cache"},
		{name: "failed new-silence query with cached matches", cached: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			ss, err := New(Options{Metrics: prometheus.NewRegistry()})
			require.NoError(t, err)
			s := NewSilencer(ss, promslog.NewNopLogger(), eventrecorder.NopRecorder())
			lset := labelset.FromModel(model.LabelSet{"alertname": "Foo"})
			now := ss.nowUTC()
			sil := newStateTestSilence(now, now.Add(time.Hour))
			if !tc.cached {
				sil.MatcherSets[0].Matchers[0].Pattern = "Other"
			}
			require.NoError(t, ss.Set(t.Context(), sil))
			require.Equal(t, tc.cached, s.Mutes(t.Context(), lset))
			entry := s.cache.get(lset.Fingerprint())
			wantIDs := append([]string(nil), entry.silenceIDs...)
			m := marker.NewAlertMarker()
			if tc.cached {
				m.SetSilenced(lset.Fingerprint(), wantIDs)
			}
			wantStatus := m.Status(lset.Fingerprint())

			ctx, cancel := context.WithCancel(marker.WithContext(t.Context(), m))
			t.Cleanup(cancel)
			if tc.cancel {
				cancel()
			} else {
				sil = newStateTestSilence(now, now.Add(time.Hour))
				require.NoError(t, ss.Set(t.Context(), sil))
				wantIDs = append(wantIDs, sil.Id)
				// A missing matcher index entry makes the new-silence query fail.
				delete(ss.mi, sil.Id)
			}

			require.Equal(t, tc.cached && !tc.cancel, s.Mutes(ctx, lset))
			require.Same(t, entry, s.cache.get(lset.Fingerprint()))
			require.Equal(t, wantStatus, m.Status(lset.Fingerprint()))
			if !tc.cancel {
				_, err := ss.mi.add(sil)
				require.NoError(t, err)
			}

			require.True(t, s.Mutes(marker.WithContext(t.Context(), m), lset))
			updated := s.cache.get(lset.Fingerprint())
			require.Equal(t, ss.Version(), updated.version)
			require.ElementsMatch(t, wantIDs, updated.silenceIDs)
			require.ElementsMatch(t, wantIDs, m.Status(lset.Fingerprint()).SilencedBy)
		})
	}
}

func TestSilencerPostDeleteEvictsCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ss, err := New(Options{Metrics: prometheus.NewRegistry(), Retention: time.Hour})
		require.NoError(t, err)

		now := ss.nowUTC()

		s := NewSilencer(ss, promslog.NewNopLogger(), eventrecorder.NopRecorder())

		lset := model.LabelSet{"foo": "bar"}
		fp := lset.Fingerprint()

		// Create a matching silence.
		sil := &pb.Silence{
			MatcherSets: []*pb.MatcherSet{{
				Matchers: []*pb.Matcher{{Name: "foo", Pattern: "bar"}},
			}},
			StartsAt: timestamppb.New(now.Add(-time.Hour)),
			EndsAt:   timestamppb.New(now.Add(5 * time.Minute)),
		}
		require.NoError(t, ss.Set(t.Context(), sil))

		// Mutes populates the cache.
		m := marker.NewAlertMarker()
		ctx := marker.WithContext(t.Context(), m)
		require.True(t, s.Mutes(ctx, labelset.FromModel(lset)))
		checkMutes(t, m, lset, true, "expected marker silenced after initial Mutes")
		entry := s.cache.get(fp)
		require.Positive(t, entry.count(), "cache should have entries after Mutes()")

		// PostGC evicts the cache entry for this fingerprint.
		s.PostGC(model.Fingerprints{fp})
		entry = s.cache.get(fp)
		require.Equal(t, 0, entry.count(), "cache should be empty after PostGC()")
		require.Equal(t, 0, entry.version, "version should be zero for evicted entry")

		// Mutes re-evaluates from scratch (cache miss) and still finds the silence.
		m = marker.NewAlertMarker()
		ctx = marker.WithContext(t.Context(), m)
		require.True(t, s.Mutes(ctx, labelset.FromModel(lset)), "expected alert still silenced after cache eviction")
		checkMutes(t, m, lset, true, "expected marker silenced after cache eviction")
		entry = s.cache.get(fp)
		require.Positive(t, entry.count(), "cache should be repopulated after Mutes()")

		// Expire the silence, advance time so it's truly expired.
		time.Sleep(time.Hour)

		// PostGC for a different fingerprint should not affect this entry.
		otherLset := model.LabelSet{"other": "alert"}
		s.PostGC(model.Fingerprints{otherLset.Fingerprint()})
		entry = s.cache.get(fp)
		require.Positive(t, entry.count(), "unrelated PostGC should not evict other entries")
	})
}

func TestSilencerMergeInPlaceUpdateInvalidatesNegativeCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		nodeA, err := New(Options{Metrics: prometheus.NewRegistry(), Retention: time.Hour})
		require.NoError(t, err)
		nodeB, err := New(Options{Metrics: prometheus.NewRegistry(), Retention: time.Hour})
		require.NoError(t, err)

		t0 := nodeA.nowUTC()
		sil := &pb.Silence{
			MatcherSets: []*pb.MatcherSet{{
				Matchers: []*pb.Matcher{{Name: "foo", Pattern: "bar"}},
			}},
			StartsAt: timestamppb.New(t0),
			EndsAt:   timestamppb.New(t0.Add(10 * time.Second)),
		}
		require.NoError(t, nodeA.Set(t.Context(), sil))
		initialID := sil.Id

		b, err := nodeA.MarshalBinary()
		require.NoError(t, err)
		require.NoError(t, nodeB.Merge(b))

		silencerB := NewSilencer(nodeB, promslog.NewNopLogger(), eventrecorder.NopRecorder())
		lset := model.LabelSet{"foo": "bar"}
		lbls := labelset.FromModel(lset)

		m := marker.NewAlertMarker()
		require.True(t, silencerB.Mutes(marker.WithContext(t.Context(), m), lbls))
		checkMutes(t, m, lset, true)

		// Extend the silence in-place on nodeA before its original EndsAt.
		time.Sleep(9 * time.Second)
		extended := cloneSilence(sil)
		extended.EndsAt = timestamppb.New(t0.Add(time.Hour))
		require.NoError(t, nodeA.Set(t.Context(), extended))
		require.Equal(t, initialID, extended.Id)

		updatedBytes, err := nodeA.MarshalBinary()
		require.NoError(t, err)

		// Advance past the original EndsAt before nodeB receives the gossip update.
		// silencerB observes the expired silence and drops its ID at the current version.
		time.Sleep(2 * time.Second)
		m = marker.NewAlertMarker()
		require.False(t, silencerB.Mutes(marker.WithContext(t.Context(), m), lbls))
		checkMutes(t, m, lset, false)

		// Merging the extended silence keeps the existing ID while updating EndsAt.
		// silencerB must see the new version and resume muting the alert.
		require.NoError(t, nodeB.Merge(updatedBytes))

		m = marker.NewAlertMarker()
		require.True(t, silencerB.Mutes(marker.WithContext(t.Context(), m), lbls), "expected extended merged silence to invalidate negative cache")
		checkMutes(t, m, lset, true)
		require.Equal(t, []string{initialID}, m.Status(lset.Fingerprint()).SilencedBy)

		// In-place re-indexing must preserve a single index entry per silence ID
		// across CountState, unfiltered Query, and post-expiry GC.
		count, err := nodeB.CountState(t.Context(), SilenceStateActive)
		require.NoError(t, err)
		require.Equal(t, 1, count)

		all, _, err := nodeB.Query(t.Context())
		require.NoError(t, err)
		require.Len(t, all, 1)
		require.Equal(t, initialID, all[0].Id)

		time.Sleep(2 * time.Hour)
		gcCount, err := nodeB.GC()
		require.NoError(t, err)
		require.Equal(t, 1, gcCount)
		require.Empty(t, nodeB.vi)
	})
}
