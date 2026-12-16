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
	"bytes"
	"fmt"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"

	pb "github.com/prometheus/alertmanager/silence/silencepb"
)

func checkErr(t *testing.T, expected string, got error) {
	t.Helper()

	if expected == "" {
		require.NoError(t, got)
		return
	}

	if got == nil {
		t.Errorf("expected error containing %q but got none", expected)
		return
	}

	require.Contains(t, got.Error(), expected)
}

// requireStatesEqual compares two silence states using proto.Equal for proper protobuf comparison.
func requireStatesEqual(t *testing.T, expected, actual state, msgAndArgs ...any) {
	t.Helper()
	require.Len(t, actual, len(expected), msgAndArgs...)
	for id, expectedSil := range expected {
		actualSil, ok := actual[id]
		require.True(t, ok, "silence %s missing from actual state", id)
		require.True(t, proto.Equal(expectedSil, actualSil), "silence %s mismatch: expected %v, got %v", id, expectedSil, actualSil)
	}
}

func TestOptionsValidate(t *testing.T) {
	cases := []struct {
		options *Options
		err     string
	}{
		{
			options: &Options{
				Metrics:        prometheus.NewRegistry(),
				SnapshotReader: &bytes.Buffer{},
			},
		},
		{
			options: &Options{
				Metrics:      prometheus.NewRegistry(),
				SnapshotFile: "test.bkp",
			},
		},
		{
			options: &Options{
				Metrics:        prometheus.NewRegistry(),
				SnapshotFile:   "test bkp",
				SnapshotReader: &bytes.Buffer{},
			},
			err: "only one of SnapshotFile and SnapshotReader must be set",
		},
	}

	for _, c := range cases {
		checkErr(t, c.err, c.options.validate())
	}
}

func TestLogSilence(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buf, nil))
	s := &Silences{
		logger: logger,
	}

	now := s.nowUTC()

	silence := &pb.Silence{
		Id:        "test-silence-id",
		CreatedBy: "test-user",
		Comment:   "Test silence comment",
		StartsAt:  timestamppb.New(now),
		EndsAt:    timestamppb.New(now.Add(time.Hour)),
		MatcherSets: []*pb.MatcherSet{
			{Matchers: []*pb.Matcher{
				{Name: "job", Type: pb.Matcher_EQUAL, Pattern: "test-job"},
				{Name: "instance", Type: pb.Matcher_REGEXP, Pattern: ".*example.*"},
				{Name: "severity", Type: pb.Matcher_NOT_EQUAL, Pattern: "info"},
				{Name: "alertname", Type: pb.Matcher_NOT_REGEXP, Pattern: "Test.*"},
			}},
		},
	}

	s.logSilence("test message", silence)
	logOutput := buf.String()

	require.Contains(t, logOutput, "msg=\"test message\"")
	require.Contains(t, logOutput, "Id=test-silence-id")
	require.Contains(t, logOutput, "CreatedBy=test-user")
	require.Contains(t, logOutput, "Comment=\"Test silence comment\"")
	require.Contains(t, logOutput, fmt.Sprintf("StartsAt=%s", now.Format(time.RFC3339)))
	require.Contains(t, logOutput, fmt.Sprintf("EndsAt=%s", now.Add(time.Hour).Format(time.RFC3339)))
	require.Contains(t, logOutput, "Matchers=\"job=test-job,instance=~.*example.*,severity!=info,alertname!~Test.*\"")
}

func TestSilenceAnnotations(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, err := New(Options{
			Metrics:   prometheus.NewRegistry(),
			Retention: time.Hour,
		})
		require.NoError(t, err)

		now := s.nowUTC()

		// Create a silence with annotations
		sil1 := &pb.Silence{
			Matchers: []*pb.Matcher{{Name: "job", Pattern: "test"}},
			StartsAt: timestamppb.New(now),
			EndsAt:   timestamppb.New(now.Add(time.Hour)),
			Annotations: map[string]string{
				"ticket": "JIRA-123",
				"type":   "planned",
				"test":   "integration",
			},
		}

		// Set the silence via the API
		require.NoError(t, s.Set(t.Context(), sil1))
		require.NotEmpty(t, sil1.Id)

		// Query the silence back by ID
		queriedSil, err := s.QueryOne(t.Context(), QIDs(sil1.Id))
		require.NoError(t, err)

		// Verify all annotations are returned correctly
		require.NotNil(t, queriedSil.Annotations)
		require.Equal(t, "JIRA-123", queriedSil.Annotations["ticket"])
		require.Equal(t, "planned", queriedSil.Annotations["type"])
		require.Equal(t, "integration", queriedSil.Annotations["test"])

		// Test querying all silences
		allSils, _, err := s.Query(t.Context())
		require.NoError(t, err)
		require.Len(t, allSils, 1)
		require.Equal(t, queriedSil.Annotations, allSils[0].Annotations)

		// Create a second silence with different annotations
		sil2 := &pb.Silence{
			Matchers: []*pb.Matcher{{Name: "job", Pattern: "frontend"}},
			StartsAt: timestamppb.New(now),
			EndsAt:   timestamppb.New(now.Add(time.Hour)),
			Annotations: map[string]string{
				"ticket": "JIRA-456",
			},
		}
		require.NoError(t, s.Set(t.Context(), sil2))

		// Query by state and verify both silences have their annotations
		activeSils, _, err := s.Query(t.Context(), QState(SilenceStateActive))
		require.NoError(t, err)
		require.Len(t, activeSils, 2)

		for _, sil := range activeSils {
			require.NotNil(t, sil.Annotations)
			switch sil.Id {
			case sil1.Id:
				require.Len(t, sil.Annotations, 3)
				require.Equal(t, "JIRA-123", sil.Annotations["ticket"])
			case sil2.Id:
				require.Len(t, sil.Annotations, 1)
				require.Equal(t, "JIRA-456", sil.Annotations["ticket"])
			default:
				t.Fatalf("unexpected silence ID: %s", sil.Id)
			}
		}

		// Test updating a silence with new annotations
		time.Sleep(time.Minute)
		sil1Updated := &pb.Silence{
			Id:       sil1.Id,
			Matchers: []*pb.Matcher{{Name: "job", Pattern: "test"}},
			StartsAt: sil1.StartsAt,
			EndsAt:   sil1.EndsAt,
			Annotations: map[string]string{
				"ticket": "JIRA-123",
				"type":   "emergency", // changed
				"test":   "load",      // changed
			},
		}
		require.NoError(t, s.Set(t.Context(), sil1Updated))

		// Query back and verify annotations were updated
		queriedUpdated, err := s.QueryOne(t.Context(), QIDs(sil1.Id))
		require.NoError(t, err)
		require.Len(t, queriedUpdated.Annotations, 3)
		require.Equal(t, "emergency", queriedUpdated.Annotations["type"])
		require.Equal(t, "load", queriedUpdated.Annotations["test"])

		// Test silence with nil annotations
		sil3 := &pb.Silence{
			Matchers:    []*pb.Matcher{{Name: "job", Pattern: "backend"}},
			StartsAt:    timestamppb.New(now),
			EndsAt:      timestamppb.New(now.Add(time.Hour)),
			Annotations: nil,
		}
		require.NoError(t, s.Set(t.Context(), sil3))
		queriedSil3, err := s.QueryOne(t.Context(), QIDs(sil3.Id))
		require.NoError(t, err)
		// nil annotations should be preserved or converted to empty map
		if queriedSil3.Annotations != nil {
			require.Empty(t, queriedSil3.Annotations)
		}

		// Test silence with empty annotations map
		sil4 := &pb.Silence{
			Matchers:    []*pb.Matcher{{Name: "job", Pattern: "database"}},
			StartsAt:    timestamppb.New(now),
			EndsAt:      timestamppb.New(now.Add(time.Hour)),
			Annotations: map[string]string{},
		}
		require.NoError(t, s.Set(t.Context(), sil4))
		queriedSil4, err := s.QueryOne(t.Context(), QIDs(sil4.Id))
		require.NoError(t, err)
		if queriedSil4.Annotations != nil {
			require.Empty(t, queriedSil4.Annotations)
		}
	})
}

// TestSilenceWriteAfterPeerClockAhead checks that expiring or updating a
// silence last written by a peer whose clock is ahead takes effect, locally
// and on the peers it is gossiped to.
func TestSilenceWriteAfterPeerClockAhead(t *testing.T) {
	m := &pb.Matcher{Type: pb.Matcher_EQUAL, Name: "a", Pattern: "b"}
	cases := []struct {
		name  string
		write func(t *testing.T, s *Silences, sil *pb.Silence) string
		check func(t *testing.T, s *Silences, now time.Time, newID string)
	}{
		{
			name: "expire",
			write: func(t *testing.T, s *Silences, _ *pb.Silence) string {
				require.NoError(t, s.Expire(t.Context(), "a"))
				return ""
			},
			check: func(t *testing.T, s *Silences, now time.Time, _ string) {
				sil, err := s.QueryOne(t.Context(), QIDs("a"))
				require.NoError(t, err)
				require.Equal(t, now, sil.EndsAt.AsTime())
				require.Equal(t, SilenceStateExpired, StateFromProtoAt(sil, now))
			},
		},
		{
			name: "update in place",
			write: func(t *testing.T, s *Silences, sil *pb.Silence) string {
				sil.Comment = "updated"
				sil.EndsAt = timestamppb.New(sil.EndsAt.AsTime().Add(-30 * time.Minute))
				require.NoError(t, s.Set(t.Context(), sil))
				require.Equal(t, "a", sil.Id)
				return ""
			},
			check: func(t *testing.T, s *Silences, now time.Time, _ string) {
				sil, err := s.QueryOne(t.Context(), QIDs("a"))
				require.NoError(t, err)
				require.Equal(t, "updated", sil.Comment)
				require.Equal(t, now.Add(30*time.Minute), sil.EndsAt.AsTime())
			},
		},
		{
			name: "replace",
			write: func(t *testing.T, s *Silences, sil *pb.Silence) string {
				sil.MatcherSets = []*pb.MatcherSet{{Matchers: []*pb.Matcher{{Type: pb.Matcher_EQUAL, Name: "a", Pattern: "c"}}}}
				require.NoError(t, s.Set(t.Context(), sil))
				require.NotEqual(t, "a", sil.Id)
				return sil.Id
			},
			check: func(t *testing.T, s *Silences, now time.Time, newID string) {
				sil, err := s.QueryOne(t.Context(), QIDs("a"))
				require.NoError(t, err)
				require.Equal(t, now, sil.EndsAt.AsTime())
				require.Equal(t, SilenceStateExpired, StateFromProtoAt(sil, now))
				sil, err = s.QueryOne(t.Context(), QIDs(newID))
				require.NoError(t, err)
				require.Equal(t, SilenceStateActive, StateFromProtoAt(sil, now))
				require.Equal(t, now, sil.UpdatedAt.AsTime())
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				local, err := New(Options{Metrics: prometheus.NewRegistry(), Retention: time.Hour})
				require.NoError(t, err)
				peer, err := New(Options{Metrics: prometheus.NewRegistry(), Retention: time.Hour})
				require.NoError(t, err)

				now := local.nowUTC()
				ahead := now.Add(10 * time.Second)
				// Written by a replica whose clock is 10s ahead.
				b, err := marshalMeshSilence(&pb.MeshSilence{
					Silence: &pb.Silence{
						Id:          "a",
						MatcherSets: []*pb.MatcherSet{{Matchers: []*pb.Matcher{m}}},
						StartsAt:    timestamppb.New(now.Add(-time.Minute)),
						EndsAt:      timestamppb.New(now.Add(time.Hour)),
						UpdatedAt:   timestamppb.New(ahead),
						Comment:     "maintenance",
					},
					ExpiresAt: timestamppb.New(now.Add(2 * time.Hour)),
				})
				require.NoError(t, err)
				require.NoError(t, local.Merge(b))
				require.NoError(t, peer.Merge(b))

				var sent [][]byte
				local.SetBroadcast(func(b []byte) { sent = append(sent, b) })

				sil, err := local.QueryOne(t.Context(), QIDs("a"))
				require.NoError(t, err)
				newID := tc.write(t, local, cloneSilence(sil))

				for _, b := range sent {
					require.NoError(t, peer.Merge(b))
				}
				for _, s := range []*Silences{local, peer} {
					tc.check(t, s, now, newID)
					sil, err := s.QueryOne(t.Context(), QIDs("a"))
					require.NoError(t, err)
					require.Equal(t, ahead.Add(time.Nanosecond), sil.UpdatedAt.AsTime())
				}
			})
		})
	}
}

// TestSilenceConcurrentWritesAfterPeerClockAhead checks that two replicas
// writing to the same future-stamped silence at the same time, which gives
// both writes the same UpdatedAt, converge on the same version.
func TestSilenceConcurrentWritesAfterPeerClockAhead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, err := New(Options{Metrics: prometheus.NewRegistry(), Retention: time.Hour})
		require.NoError(t, err)
		b, err := New(Options{Metrics: prometheus.NewRegistry(), Retention: time.Hour})
		require.NoError(t, err)

		now := a.nowUTC()
		ahead := now.Add(10 * time.Second)
		msg, err := marshalMeshSilence(&pb.MeshSilence{
			Silence: &pb.Silence{
				Id:          "a",
				MatcherSets: []*pb.MatcherSet{{Matchers: []*pb.Matcher{{Type: pb.Matcher_EQUAL, Name: "a", Pattern: "b"}}}},
				StartsAt:    timestamppb.New(now.Add(-time.Minute)),
				EndsAt:      timestamppb.New(now.Add(time.Hour)),
				UpdatedAt:   timestamppb.New(ahead),
				Comment:     "maintenance",
			},
			ExpiresAt: timestamppb.New(now.Add(2 * time.Hour)),
		})
		require.NoError(t, err)
		require.NoError(t, a.Merge(msg))
		require.NoError(t, b.Merge(msg))

		var sentA, sentB [][]byte
		a.SetBroadcast(func(m []byte) { sentA = append(sentA, m) })
		b.SetBroadcast(func(m []byte) { sentB = append(sentB, m) })

		// a expires the silence while b edits its comment.
		require.NoError(t, a.Expire(t.Context(), "a"))
		sil, err := b.QueryOne(t.Context(), QIDs("a"))
		require.NoError(t, err)
		sil = cloneSilence(sil)
		sil.Comment = "updated"
		require.NoError(t, b.Set(t.Context(), sil))
		require.Equal(t, "a", sil.Id)

		for _, m := range sentA {
			require.NoError(t, b.Merge(m))
		}
		for _, m := range sentB {
			require.NoError(t, a.Merge(m))
		}

		silA, err := a.QueryOne(t.Context(), QIDs("a"))
		require.NoError(t, err)
		silB, err := b.QueryOne(t.Context(), QIDs("a"))
		require.NoError(t, err)
		require.Equal(t, ahead.Add(time.Nanosecond), silA.UpdatedAt.AsTime())
		require.True(t, proto.Equal(silA, silB), "replicas diverged:\n%v\n%v", silA, silB)
	})
}
