// Copyright 2016 Prometheus Team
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

package nflog

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	pb "github.com/prometheus/alertmanager/nflog/nflogpb"
	"github.com/prometheus/alertmanager/statestore"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func TestLogGC(t *testing.T) {
	now := time.Now()
	// We only care about key names and expiration timestamps.
	newEntry := func(ts time.Time) *pb.MeshEntry {
		return &pb.MeshEntry{
			ExpiresAt: timestamppb.New(ts),
		}
	}

	l := &Log{
		st: state{
			"a1": newEntry(now),
			"a2": newEntry(now.Add(time.Second)),
			"a3": newEntry(now.Add(-time.Second)),
		},
		metrics: newMetrics(prometheus.NewRegistry()),
	}
	n, err := l.GC()
	require.NoError(t, err, "unexpected error in garbage collection")
	require.Equal(t, 2, n, "unexpected number of removed entries")

	expected := state{
		"a2": newEntry(now.Add(time.Second)),
	}
	require.Equal(t, expected, l.st, "unexpected state after garbage collection")
}

func TestLogSnapshot(t *testing.T) {
	// Check whether storing and loading the snapshot is symmetric.
	now := time.Now().UTC()

	cases := []struct {
		entries []*pb.MeshEntry
	}{
		{
			entries: []*pb.MeshEntry{
				{
					Entry: &pb.Entry{
						GroupKey:  []byte("d8e8fca2dc0f896fd7cb4cb0031ba249"),
						Receiver:  &pb.Receiver{GroupName: "abc", Integration: "test1", Idx: 1},
						GroupHash: []byte("126a8a51b9d1bbd07fddc65819a542c3"),
						Resolved:  false,
						Timestamp: timestamppb.New(now),
					},
					ExpiresAt: timestamppb.New(now),
				}, {
					Entry: &pb.Entry{
						GroupKey:  []byte("d8e8fca2dc0f8abce7cb4cb0031ba249"),
						Receiver:  &pb.Receiver{GroupName: "def", Integration: "test2", Idx: 29},
						GroupHash: []byte("122c2331b9d1bbd07fddc65819a542c3"),
						Resolved:  true,
						Timestamp: timestamppb.New(now),
					},
					ExpiresAt: timestamppb.New(now),
				}, {
					Entry: &pb.Entry{
						GroupKey:  []byte("aaaaaca2dc0f896fd7cb4cb0031ba249"),
						Receiver:  &pb.Receiver{GroupName: "ghi", Integration: "test3", Idx: 0},
						GroupHash: []byte("126a8a51b9d1bbd07fddc6e3e3e542c3"),
						Resolved:  false,
						Timestamp: timestamppb.New(now),
					},
					ExpiresAt: timestamppb.New(now),
				},
			},
		},
	}

	for _, c := range cases {
		f, err := os.CreateTemp(t.TempDir(), "snapshot")
		require.NoError(t, err, "creating temp file failed")

		l1 := &Log{
			st:      state{},
			metrics: newMetrics(nil),
		}
		// Setup internal state manually.
		for _, e := range c.entries {
			l1.st[stateKey(string(e.Entry.GroupKey), e.Entry.Receiver)] = e
		}
		_, err = l1.Snapshot(f)
		require.NoError(t, err, "creating snapshot failed")
		require.NoError(t, f.Close(), "closing snapshot file failed")

		f, err = os.Open(f.Name())
		require.NoError(t, err, "opening snapshot file failed")

		// Check again against new nlog instance.
		l2 := &Log{}
		err = l2.loadSnapshot(f)
		require.NoError(t, err, "error loading snapshot")

		for id, expected := range l1.st {
			actual, ok := l2.st[id]
			require.True(t, ok, "silence %s missing from decoded state", id)
			require.True(t, proto.Equal(expected, actual), "silence %s mismatch after decoding", id)
		}

		require.NoError(t, f.Close(), "closing snapshot file failed")
	}
}

// memStore is a statestore.Store that keeps the snapshots in memory and
// records the contexts passed to Save.
type memStore struct {
	mtx     sync.Mutex
	data    map[string][]byte
	saves   int
	ctxs    []context.Context
	loadErr error
	saveErr error
}

func newMemStore() *memStore {
	return &memStore{data: map[string][]byte{}}
}

func (s *memStore) Load(_ context.Context, name string) ([]byte, error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	if s.loadErr != nil {
		return nil, s.loadErr
	}
	return s.data[name], nil
}

func (s *memStore) Save(ctx context.Context, name string, data []byte) error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.ctxs = append(s.ctxs, ctx)
	if s.saveErr != nil {
		return s.saveErr
	}
	s.data[name] = data
	s.saves++
	return nil
}

func (s *memStore) get() ([]byte, int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.data[statestore.NotificationLog], s.saves
}

type ctxKey struct{}

var testReceiver = &pb.Receiver{GroupName: "group", Integration: "webhook", Idx: 0}

// runMaintenance runs Maintenance with the given store for one interval and
// then stops it. It returns the number of saves after the first interval.
func runMaintenance(t *testing.T, l *Log, store *memStore) int {
	t.Helper()
	ctx := context.WithValue(t.Context(), ctxKey{}, "maintenance")
	stopc := make(chan struct{})
	var wg sync.WaitGroup
	wg.Go(func() {
		l.Maintenance(ctx, 100*time.Millisecond, stopc)
	})
	synctest.Wait()

	// Before the first tick, no maintenance executed.
	time.Sleep(99 * time.Millisecond)
	synctest.Wait()
	_, saves := store.get()
	require.Zero(t, saves)
	require.Zero(t, testutil.ToFloat64(l.metrics.maintenanceTotal))

	// Tick once.
	time.Sleep(1 * time.Millisecond)
	synctest.Wait()
	require.EqualValues(t, 1, testutil.ToFloat64(l.metrics.maintenanceTotal))
	_, saves = store.get()

	close(stopc)
	wg.Wait()
	for _, c := range store.ctxs {
		require.Equal(t, "maintenance", c.Value(ctxKey{}))
	}
	return saves
}

func TestMaintenance_SavesToStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := newMemStore()
		reg := prometheus.NewPedanticRegistry()
		l, err := New(Options{Metrics: reg, Store: store, Retention: time.Hour})
		require.NoError(t, err)
		require.NoError(t, l.Log(testReceiver, "key", []uint64{1}, nil, nil, nil, 0))

		require.Equal(t, 1, runMaintenance(t, l, store))

		// Stopping runs the maintenance once more.
		data, saves := store.get()
		require.Equal(t, 2, saves)
		var buf bytes.Buffer
		_, err = l.Snapshot(&buf)
		require.NoError(t, err)
		require.Equal(t, buf.Bytes(), data)

		require.NoError(t, testutil.GatherAndCompare(reg, bytes.NewBufferString(fmt.Sprintf(`
# HELP alertmanager_nflog_maintenance_errors_total How many maintenances were executed for the notification log that failed.
# TYPE alertmanager_nflog_maintenance_errors_total counter
alertmanager_nflog_maintenance_errors_total 0
# HELP alertmanager_nflog_maintenance_total How many maintenances were executed for the notification log.
# TYPE alertmanager_nflog_maintenance_total counter
alertmanager_nflog_maintenance_total 2
# HELP alertmanager_nflog_snapshot_size_bytes Size of the last notification log snapshot in bytes.
# TYPE alertmanager_nflog_snapshot_size_bytes gauge
alertmanager_nflog_snapshot_size_bytes %d
`, len(data))), "alertmanager_nflog_maintenance_total", "alertmanager_nflog_maintenance_errors_total", "alertmanager_nflog_snapshot_size_bytes"))

		// A new notification log loads the saved snapshot.
		l2, err := New(Options{Metrics: prometheus.NewRegistry(), Store: store})
		require.NoError(t, err)
		entries, err := l2.Query(QGroupKey("key"), QReceiver(testReceiver))
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, []uint64{1}, entries[0].FiringAlerts)
	})
}

// TestMaintenance_WithoutStore checks that without a store the maintenance
// only garbage collects, and does not run again when it is stopped.
func TestMaintenance_WithoutStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l, err := New(Options{Metrics: prometheus.NewRegistry(), Retention: time.Millisecond})
		require.NoError(t, err)
		require.NoError(t, l.Log(testReceiver, "key", []uint64{1}, nil, nil, nil, 0))

		runMaintenance(t, l, newMemStore())
		require.EqualValues(t, 1, testutil.ToFloat64(l.metrics.maintenanceTotal))
		require.Zero(t, testutil.ToFloat64(l.metrics.maintenanceErrorsTotal))
		entries, err := l.Query(QGroupKey("key"), QReceiver(testReceiver))
		require.ErrorIs(t, err, ErrNotFound)
		require.Empty(t, entries)
	})
}

// TestMaintenance_Errors checks that a failed garbage collection or Save is
// counted as a failed maintenance run, and that a maintenance run with a
// failed garbage collection saves no snapshot.
func TestMaintenance_Errors(t *testing.T) {
	t.Run("save", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := newMemStore()
			store.saveErr = errors.New("save failed")
			l, err := New(Options{Metrics: prometheus.NewRegistry(), Store: store, Retention: time.Hour})
			require.NoError(t, err)
			require.NoError(t, l.Log(testReceiver, "key", []uint64{1}, nil, nil, nil, 0))

			runMaintenance(t, l, store)
			require.Len(t, store.ctxs, 2)
			require.EqualValues(t, 2, testutil.ToFloat64(l.metrics.maintenanceErrorsTotal))
			// The size of the snapshot that could not be saved.
			require.Positive(t, testutil.ToFloat64(l.metrics.snapshotSize))
		})
	})
	t.Run("gc", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			store := newMemStore()
			l, err := New(Options{Metrics: prometheus.NewRegistry(), Store: store, Retention: time.Hour})
			require.NoError(t, err)
			l.st["zero"] = &pb.MeshEntry{ExpiresAt: timestamppb.New(time.Time{})}

			runMaintenance(t, l, store)
			require.Empty(t, store.ctxs)
			require.EqualValues(t, 2, testutil.ToFloat64(l.metrics.maintenanceErrorsTotal))
		})
	})
}

func TestNewWithStore(t *testing.T) {
	t.Run("empty", func(t *testing.T) {
		l, err := New(Options{Metrics: prometheus.NewRegistry(), Store: newMemStore()})
		require.NoError(t, err)
		require.Empty(t, l.st)
	})
	t.Run("load error", func(t *testing.T) {
		store := newMemStore()
		store.loadErr = errors.New("load failed")
		_, err := New(Options{Metrics: prometheus.NewRegistry(), Store: store})
		require.ErrorIs(t, err, store.loadErr)
	})
	t.Run("corrupt", func(t *testing.T) {
		store := newMemStore()
		store.data[statestore.NotificationLog] = []byte("not a snapshot")
		_, err := New(Options{Metrics: prometheus.NewRegistry(), Store: store})
		require.Error(t, err)
	})
}

func TestStateMerge(t *testing.T) {
	now := time.Now()

	// We only care about key names and timestamps for the
	// merging logic.
	newEntry := func(name string, ts, exp time.Time) *pb.MeshEntry {
		return &pb.MeshEntry{
			Entry: &pb.Entry{
				Timestamp: timestamppb.New(ts),
				GroupKey:  []byte("key"),
				Receiver: &pb.Receiver{
					GroupName:   name,
					Idx:         1,
					Integration: "integr",
				},
			},
			ExpiresAt: timestamppb.New(exp),
		}
	}

	exp := now.Add(time.Minute)

	cases := []struct {
		a, b  state
		final state
	}{
		{
			a: state{
				"key:a1/integr/1": newEntry("a1", now, exp),
				"key:a2/integr/1": newEntry("a2", now, exp),
				"key:a3/integr/1": newEntry("a3", now, exp),
			},
			b: state{
				"key:b1/integr/1": newEntry("b1", now, exp),                                          // new key, should be added
				"key:b2/integr/1": newEntry("b2", now.Add(-time.Minute), now.Add(-time.Millisecond)), // new key, expired, should not be added
				"key:a2/integr/1": newEntry("a2", now.Add(-time.Minute), exp),                        // older timestamp, should be dropped
				"key:a3/integr/1": newEntry("a3", now.Add(time.Minute), exp),                         // newer timestamp, should overwrite
			},
			final: state{
				"key:a1/integr/1": newEntry("a1", now, exp),
				"key:a2/integr/1": newEntry("a2", now, exp),
				"key:a3/integr/1": newEntry("a3", now.Add(time.Minute), exp),
				"key:b1/integr/1": newEntry("b1", now, exp),
			},
		},
	}

	for _, c := range cases {
		ca, cb := c.a.clone(), c.b.clone()

		res := c.a.clone()
		for _, e := range cb {
			res.merge(e, now)
		}
		require.Equal(t, c.final, res, "Merge result should match expectation")
		require.Equal(t, c.b, cb, "Merged state should remain unmodified")
		require.NotEqual(t, c.final, ca, "Merge should not change original state")
	}
}

func TestStateDataCoding(t *testing.T) {
	// Check whether encoding and decoding the data is symmetric.
	now := time.Now().UTC()

	cases := []struct {
		entries []*pb.MeshEntry
	}{
		{
			entries: []*pb.MeshEntry{
				{
					Entry: &pb.Entry{
						GroupKey:  []byte("d8e8fca2dc0f896fd7cb4cb0031ba249"),
						Receiver:  &pb.Receiver{GroupName: "abc", Integration: "test1", Idx: 1},
						GroupHash: []byte("126a8a51b9d1bbd07fddc65819a542c3"),
						Resolved:  false,
						Timestamp: timestamppb.New(now),
					},
					ExpiresAt: timestamppb.New(now),
				}, {
					Entry: &pb.Entry{
						GroupKey:  []byte("d8e8fca2dc0f8abce7cb4cb0031ba249"),
						Receiver:  &pb.Receiver{GroupName: "def", Integration: "test2", Idx: 29},
						GroupHash: []byte("122c2331b9d1bbd07fddc65819a542c3"),
						Resolved:  true,
						Timestamp: timestamppb.New(now),
					},
					ExpiresAt: timestamppb.New(now),
				}, {
					Entry: &pb.Entry{
						GroupKey:  []byte("aaaaaca2dc0f896fd7cb4cb0031ba249"),
						Receiver:  &pb.Receiver{GroupName: "ghi", Integration: "test3", Idx: 0},
						GroupHash: []byte("126a8a51b9d1bbd07fddc6e3e3e542c3"),
						Resolved:  false,
						Timestamp: timestamppb.New(now),
					},
					ExpiresAt: timestamppb.New(now),
				},
			},
		},
	}

	for _, c := range cases {
		// Create gossip data from input.
		in := state{}
		for _, e := range c.entries {
			in[stateKey(string(e.Entry.GroupKey), e.Entry.Receiver)] = e
		}
		msg, err := in.MarshalBinary()
		require.NoError(t, err)

		out, err := decodeState(bytes.NewReader(msg))
		require.NoError(t, err, "decoding message failed")

		for id, expected := range in {
			actual, ok := out[id]
			require.True(t, ok, "silence %s missing from decoded state", id)
			require.True(t, proto.Equal(expected, actual), "silence %s mismatch after decoding", id)
		}
	}
}

func TestQuery(t *testing.T) {
	opts := Options{Metrics: prometheus.NewRegistry(), Retention: time.Second}
	nl, err := New(opts)
	if err != nil {
		require.NoError(t, err, "constructing nflog failed")
	}

	recv := new(pb.Receiver)

	// no key param
	_, err = nl.Query(QGroupKey("key"))
	require.EqualError(t, err, "no query parameters specified")

	// no recv param
	_, err = nl.Query(QReceiver(recv))
	require.EqualError(t, err, "no query parameters specified")

	// no entry
	_, err = nl.Query(QGroupKey("nonexistentkey"), QReceiver(recv))
	require.EqualError(t, err, "not found")

	// existing entry
	firingAlerts := []uint64{1, 2, 3}
	resolvedAlerts := []uint64{4, 5}
	mutedAlerts := []uint64{6, 7}

	err = nl.Log(recv, "key", firingAlerts, resolvedAlerts, mutedAlerts, nil, 0)
	require.NoError(t, err, "logging notification failed")

	entries, err := nl.Query(QGroupKey("key"), QReceiver(recv))
	require.NoError(t, err, "querying nflog failed")
	entry := entries[0]
	require.Equal(t, firingAlerts, entry.FiringAlerts)
	require.Equal(t, resolvedAlerts, entry.ResolvedAlerts)
	require.Equal(t, mutedAlerts, entry.MutedAlerts)
}

// TestLogMutedAlerts checks that muted alerts survive a round trip through the
// wire format, and that an entry logged without them decodes with the field
// unset, as it does for an entry written by a peer that does not know the
// field.
func TestLogMutedAlerts(t *testing.T) {
	now := time.Now().UTC()

	cases := []struct {
		name  string
		muted []uint64
	}{
		{name: "with muted alerts", muted: []uint64{6, 7}},
		{name: "without muted alerts", muted: nil},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := state{
				"key:abc/test/1": &pb.MeshEntry{
					Entry: &pb.Entry{
						GroupKey:       []byte("key"),
						Receiver:       &pb.Receiver{GroupName: "abc", Integration: "test", Idx: 1},
						Timestamp:      timestamppb.New(now),
						FiringAlerts:   []uint64{1, 2, 3},
						ResolvedAlerts: []uint64{4, 5},
						MutedAlerts:    c.muted,
					},
					ExpiresAt: timestamppb.New(now.Add(time.Minute)),
				},
			}

			msg, err := in.MarshalBinary()
			require.NoError(t, err)

			out, err := decodeState(bytes.NewReader(msg))
			require.NoError(t, err, "decoding message failed")

			for id, expected := range in {
				actual, ok := out[id]
				require.True(t, ok, "entry %s missing from decoded state", id)
				require.True(t, proto.Equal(expected, actual), "entry %s mismatch after decoding", id)
				require.Equal(t, c.muted, actual.Entry.MutedAlerts)
			}
		})
	}
}

// TestStateMergeMutedAlerts checks that merging stays timestamp-based: the
// newer entry replaces the older one wholesale, muted alerts included, with no
// per-field merging of the alert lists.
func TestStateMergeMutedAlerts(t *testing.T) {
	now := time.Now()

	newEntry := func(ts time.Time, muted []uint64) *pb.MeshEntry {
		return &pb.MeshEntry{
			Entry: &pb.Entry{
				Timestamp:   timestamppb.New(ts),
				GroupKey:    []byte("key"),
				Receiver:    &pb.Receiver{GroupName: "a1", Idx: 1, Integration: "integr"},
				MutedAlerts: muted,
			},
			ExpiresAt: timestamppb.New(now.Add(time.Minute)),
		}
	}

	const key = "key:a1/integr/1"

	// A newer entry without muted alerts replaces an older one that has them.
	res := state{key: newEntry(now, []uint64{1, 2})}
	res.merge(newEntry(now.Add(time.Minute), nil), now)
	require.Empty(t, res[key].Entry.MutedAlerts)

	// An older entry is dropped, so its muted alerts do not resurface.
	res = state{key: newEntry(now, nil)}
	res.merge(newEntry(now.Add(-time.Minute), []uint64{1, 2}), now)
	require.Empty(t, res[key].Entry.MutedAlerts)
}

func TestStateDecodingError(t *testing.T) {
	// Check whether decoding copes with erroneous data.
	s := state{"": &pb.MeshEntry{}}

	msg, err := s.MarshalBinary()
	require.NoError(t, err)

	_, err = decodeState(bytes.NewReader(msg))
	require.Equal(t, ErrInvalidState, err)
}
