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

package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/common/promslog"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"

	"github.com/prometheus/alertmanager/nflog"
	"github.com/prometheus/alertmanager/nflog/nflogpb"
	"github.com/prometheus/alertmanager/silence"
	pb "github.com/prometheus/alertmanager/silence/silencepb"
)

// memStateStore is a StateStore that keeps the snapshots in memory.
type memStateStore struct {
	// saveWait makes Save wait that long, or until its context is done.
	saveWait time.Duration

	mtx     sync.Mutex
	data    map[string][]byte
	saves   map[string]int
	loads   []string
	loadErr map[string]error
	saveErr error
	// saveCtxErrs records the context error that each Save saw after
	// waiting.
	saveCtxErrs []error
}

func newMemStateStore() *memStateStore {
	return &memStateStore{
		data:    map[string][]byte{},
		saves:   map[string]int{},
		loadErr: map[string]error{},
	}
}

func (s *memStateStore) Load(ctx context.Context, name string) ([]byte, error) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.loads = append(s.loads, name)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := s.loadErr[name]; err != nil {
		return nil, err
	}
	return s.data[name], nil
}

func (s *memStateStore) Save(ctx context.Context, name string, data []byte) error {
	if s.saveWait > 0 {
		select {
		case <-time.After(s.saveWait):
		case <-ctx.Done():
		}
	}
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.saveCtxErrs = append(s.saveCtxErrs, ctx.Err())
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.saveErr != nil {
		return s.saveErr
	}
	s.data[name] = data
	s.saves[name]++
	return nil
}

func (s *memStateStore) set(name string, data []byte) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	s.data[name] = data
}

func (s *memStateStore) get(name string) ([]byte, int) {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return s.data[name], s.saves[name]
}

func (s *memStateStore) ctxErrs() []error {
	s.mtx.Lock()
	defer s.mtx.Unlock()
	return append([]error(nil), s.saveCtxErrs...)
}

var testReceiver = &nflogpb.Receiver{GroupName: "default", Integration: "webhook", Idx: 0}

const testGroupKey = "{}:{}"

func newTestNflog(t *testing.T, snapshot []byte) *nflog.Log {
	t.Helper()
	l, err := nflog.New(nflog.Options{
		SnapshotReader: bytes.NewReader(snapshot),
		Retention:      time.Hour,
		Logger:         promslog.NewNopLogger(),
		Metrics:        prometheus.NewRegistry(),
	})
	require.NoError(t, err)
	return l
}

func newTestSilences(t *testing.T, snapshot []byte) *silence.Silences {
	t.Helper()
	s, err := silence.New(silence.Options{
		SnapshotReader: bytes.NewReader(snapshot),
		Retention:      time.Hour,
		Logger:         promslog.NewNopLogger(),
		Metrics:        prometheus.NewRegistry(),
	})
	require.NoError(t, err)
	return s
}

// testSnapshots returns a notification log snapshot with one entry and a
// silences snapshot with one active silence, and the ID of the silence.
func testSnapshots(t *testing.T) (nflogData, silencesData []byte, silenceID string) {
	t.Helper()

	l := newTestNflog(t, nil)
	require.NoError(t, l.Log(testReceiver, testGroupKey, []uint64{1}, nil, nil, nil, 0))
	var buf bytes.Buffer
	_, err := l.Snapshot(&buf)
	require.NoError(t, err)
	nflogData = bytes.Clone(buf.Bytes())

	s := newTestSilences(t, nil)
	sil := &pb.Silence{
		CreatedBy: "test",
		Comment:   "loaded at startup",
		EndsAt:    timestamppb.New(time.Now().Add(time.Hour)),
		MatcherSets: []*pb.MatcherSet{
			{Matchers: []*pb.Matcher{{Name: "job", Type: pb.Matcher_EQUAL, Pattern: "loaded"}}},
		},
	}
	require.NoError(t, s.Set(t.Context(), sil))
	buf.Reset()
	_, err = s.Snapshot(&buf)
	require.NoError(t, err)
	return nflogData, bytes.Clone(buf.Bytes()), sil.Id
}

// createSilence creates a silence through API v2 and returns its ID.
func createSilence(t *testing.T, addr, comment string) string {
	t.Helper()
	now := time.Now().UTC()
	body := fmt.Sprintf(`{"matchers":[{"name":"job","value":%q,"isRegex":false,"isEqual":true}],"startsAt":%q,"endsAt":%q,"createdBy":"test","comment":%q}`,
		comment, now.Format(time.RFC3339), now.Add(time.Hour).Format(time.RFC3339), comment)
	resp, err := http.Post("http://"+addr+"/api/v2/silences", "application/json", strings.NewReader(body))
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(b))
	var res struct {
		SilenceID string `json:"silenceID"`
	}
	require.NoError(t, json.Unmarshal(b, &res))
	require.NotEmpty(t, res.SilenceID)
	return res.SilenceID
}

// requireSilencesAPI checks that API v2 lists the silences with the given IDs.
func requireSilencesAPI(t *testing.T, addr string, ids ...string) {
	t.Helper()
	resp, err := http.Get("http://" + addr + "/api/v2/silences")
	require.NoError(t, err)
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode, string(b))
	for _, id := range ids {
		require.Contains(t, string(b), id)
	}
}

// requireSnapshots checks that the snapshots contain the test notification
// log entry and the silences with the given IDs.
func requireSnapshots(t *testing.T, nflogData, silencesData []byte, silenceIDs ...string) {
	t.Helper()
	entries, err := newTestNflog(t, nflogData).Query(nflog.QGroupKey(testGroupKey), nflog.QReceiver(testReceiver))
	require.NoError(t, err)
	require.Len(t, entries, 1)
	require.Equal(t, []uint64{1}, entries[0].FiringAlerts)

	s := newTestSilences(t, silencesData)
	for _, id := range silenceIDs {
		_, err := s.QueryOne(t.Context(), silence.QIDs(id))
		require.NoError(t, err, "silence %s is missing from the snapshot", id)
	}
}

// counterValue returns the value of the named counter, or -1 if it is not
// found.
func counterValue(reg *prometheus.Registry, name string) float64 {
	mfs, err := reg.Gather()
	if err != nil {
		return -1
	}
	for _, mf := range mfs {
		if mf.GetName() == name && len(mf.GetMetric()) == 1 {
			return mf.GetMetric()[0].GetCounter().GetValue()
		}
	}
	return -1
}

// TestApp_StateStore checks that the state is loaded from the store at
// startup and saved to it on shutdown, and that no snapshot files are read or
// written in DataDir.
func TestApp_StateStore(t *testing.T) {
	nflogData, silencesData, loadedID := testSnapshots(t)
	store := newMemStateStore()
	store.set(StateNflog, nflogData)
	store.set(StateSilences, silencesData)

	opts := testOptions(t)
	opts.StateStore = store
	// Snapshot files in DataDir must be ignored: these would fail to load.
	for _, name := range []string{StateNflog, StateSilences} {
		require.NoError(t, os.WriteFile(filepath.Join(opts.DataDir, name), []byte("not a snapshot"), 0o600))
	}

	a, err := New(opts)
	require.NoError(t, err)
	require.Equal(t, []string{StateNflog, StateSilences}, store.loads)
	require.NoError(t, a.Start())
	waitHealthy(t, a.Addr())

	requireSilencesAPI(t, a.Addr(), loadedID)
	createdID := createSilence(t, a.Addr(), "created")

	require.NoError(t, a.Stop(t.Context()))

	// Shutdown saves both states to the store.
	for _, name := range []string{StateNflog, StateSilences} {
		_, saves := store.get(name)
		require.Equal(t, 1, saves, "%s was not saved exactly once on shutdown", name)
		b, err := os.ReadFile(filepath.Join(opts.DataDir, name))
		require.NoError(t, err)
		require.Equal(t, "not a snapshot", string(b), "%s snapshot file was written", name)
	}
	for _, err := range store.ctxErrs() {
		require.NoError(t, err)
	}
	gotNflog, _ := store.get(StateNflog)
	gotSilences, _ := store.get(StateSilences)
	requireSnapshots(t, gotNflog, gotSilences, loadedID, createdID)

	// A new instance on another DataDir with the same store gets the state.
	opts2 := testOptions(t)
	opts2.StateStore = store
	b, err := New(opts2)
	require.NoError(t, err)
	require.NoError(t, b.Start())
	waitHealthy(t, b.Addr())
	requireSilencesAPI(t, b.Addr(), loadedID, createdID)
	require.NoError(t, b.Stop(t.Context()))
}

// TestApp_WithoutStateStore checks that without a StateStore the snapshots
// are still loaded from and saved to the files in DataDir.
func TestApp_WithoutStateStore(t *testing.T) {
	nflogData, silencesData, loadedID := testSnapshots(t)
	opts := testOptions(t)
	require.NoError(t, os.WriteFile(filepath.Join(opts.DataDir, StateNflog), nflogData, 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(opts.DataDir, StateSilences), silencesData, 0o600))

	a, err := New(opts)
	require.NoError(t, err)
	require.NoError(t, a.Start())
	waitHealthy(t, a.Addr())
	requireSilencesAPI(t, a.Addr(), loadedID)
	createdID := createSilence(t, a.Addr(), "created")
	require.NoError(t, a.Stop(t.Context()))

	gotNflog, err := os.ReadFile(filepath.Join(opts.DataDir, StateNflog))
	require.NoError(t, err)
	gotSilences, err := os.ReadFile(filepath.Join(opts.DataDir, StateSilences))
	require.NoError(t, err)
	requireSnapshots(t, gotNflog, gotSilences, loadedID, createdID)
}

// TestApp_StateStoreEmpty checks that a store with nothing saved yet starts
// with empty state, like a missing snapshot file.
func TestApp_StateStoreEmpty(t *testing.T) {
	store := newMemStateStore()
	opts := testOptions(t)
	opts.StateStore = store
	a, err := New(opts)
	require.NoError(t, err)
	require.NoError(t, a.Start())
	waitHealthy(t, a.Addr())
	require.NoError(t, a.Stop(t.Context()))

	for _, name := range []string{StateNflog, StateSilences} {
		data, saves := store.get(name)
		require.Equal(t, 1, saves)
		require.Empty(t, data)
	}
}

func TestApp_StateStoreLoadError(t *testing.T) {
	for _, name := range []string{StateNflog, StateSilences} {
		t.Run(name, func(t *testing.T) {
			store := newMemStateStore()
			store.loadErr[name] = errors.New("store unavailable")

			opts := testOptions(t)
			opts.StateStore = store
			_, err := New(opts)
			require.EqualError(t, err, "unable to load "+name+" state: store unavailable")
		})
	}
}

// TestApp_StateStoreCorruptState checks that corrupt data from the store
// fails New with the same error as a corrupt snapshot file.
func TestApp_StateStoreCorruptState(t *testing.T) {
	for _, name := range []string{StateNflog, StateSilences} {
		t.Run(name, func(t *testing.T) {
			corrupt := []byte("not a snapshot")

			opts := testOptions(t)
			require.NoError(t, os.WriteFile(filepath.Join(opts.DataDir, name), corrupt, 0o600))
			_, fileErr := New(opts)
			require.Error(t, fileErr)

			store := newMemStateStore()
			store.set(name, corrupt)
			opts = testOptions(t)
			opts.StateStore = store
			_, storeErr := New(opts)
			require.Error(t, storeErr)
			require.Equal(t, fileErr.Error(), storeErr.Error())
		})
	}
}

// TestApp_StateStoreMaintenance checks that each maintenance run saves both
// states while the instance is running.
func TestApp_StateStoreMaintenance(t *testing.T) {
	store := newMemStateStore()
	opts := testOptions(t)
	opts.StateStore = store
	opts.MaintenanceInterval = 10 * time.Millisecond
	a, err := New(opts)
	require.NoError(t, err)
	require.NoError(t, a.Start())
	waitHealthy(t, a.Addr())

	require.Eventually(t, func() bool {
		_, n := store.get(StateNflog)
		_, s := store.get(StateSilences)
		return n >= 2 && s >= 2
	}, 5*time.Second, 10*time.Millisecond)

	id := createSilence(t, a.Addr(), "created")
	require.Eventually(t, func() bool {
		data, _ := store.get(StateSilences)
		s, err := silence.New(silence.Options{
			SnapshotReader: bytes.NewReader(data),
			Metrics:        prometheus.NewRegistry(),
		})
		if err != nil {
			return false
		}
		_, err = s.QueryOne(context.Background(), silence.QIDs(id))
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "a maintenance run did not save the new silence")

	for _, err := range store.ctxErrs() {
		require.NoError(t, err)
	}
	require.NoError(t, a.Stop(t.Context()))
}

// TestApp_StateStoreSaveError checks that a failing Save is counted as a
// failed maintenance run and does not stop the instance, like a failing
// snapshot file write.
func TestApp_StateStoreSaveError(t *testing.T) {
	store := newMemStateStore()
	store.saveErr = errors.New("store unavailable")
	reg := prometheus.NewRegistry()
	opts := testOptions(t)
	opts.StateStore = store
	opts.Registerer = reg
	opts.MaintenanceInterval = 10 * time.Millisecond
	a, err := New(opts)
	require.NoError(t, err)
	require.NoError(t, a.Start())
	waitHealthy(t, a.Addr())

	require.Eventually(t, func() bool {
		return counterValue(reg, "alertmanager_nflog_maintenance_errors_total") >= 2 &&
			counterValue(reg, "alertmanager_silences_maintenance_errors_total") >= 2
	}, 5*time.Second, 10*time.Millisecond)

	waitHealthy(t, a.Addr())
	createSilence(t, a.Addr(), "created")
	require.NoError(t, a.Stop(t.Context()))
}

// TestApp_StateStoreStopWaitsForSave checks that Stop waits for a slow Save
// without cancelling its context.
func TestApp_StateStoreStopWaitsForSave(t *testing.T) {
	store := newMemStateStore()
	store.saveWait = 500 * time.Millisecond
	opts := testOptions(t)
	opts.StateStore = store
	a, err := New(opts)
	require.NoError(t, err)
	require.NoError(t, a.Start())
	waitHealthy(t, a.Addr())
	createSilence(t, a.Addr(), "created")

	require.NoError(t, a.Stop(t.Context()))
	for _, name := range []string{StateNflog, StateSilences} {
		_, saves := store.get(name)
		require.Equal(t, 1, saves, "%s was not saved", name)
	}
	errs := store.ctxErrs()
	require.Len(t, errs, 2)
	for _, err := range errs {
		require.NoError(t, err)
	}
}

// TestApp_StateStoreStopTimeout checks that Stop cancels the context of a
// Save that does not finish within stateSaveTimeout and then returns.
func TestApp_StateStoreStopTimeout(t *testing.T) {
	store := newMemStateStore()
	store.saveWait = time.Hour
	opts := testOptions(t)
	opts.StateStore = store
	a, err := New(opts)
	require.NoError(t, err)
	require.NoError(t, a.Start())
	waitHealthy(t, a.Addr())

	start := time.Now()
	require.NoError(t, a.Stop(t.Context()))
	elapsed := time.Since(start)
	require.GreaterOrEqual(t, elapsed, stateSaveTimeout)
	require.Less(t, elapsed, stateSaveTimeout+2*time.Second)

	errs := store.ctxErrs()
	require.Len(t, errs, 2)
	for _, err := range errs {
		require.ErrorIs(t, err, context.Canceled)
	}
}

type fakeSnapshotter struct {
	calls   []string
	gcErr   error
	snapErr error
}

func (f *fakeSnapshotter) GC() (int, error) {
	f.calls = append(f.calls, "gc")
	return 0, f.gcErr
}

func (f *fakeSnapshotter) Snapshot(w io.Writer) (int64, error) {
	f.calls = append(f.calls, "snapshot")
	if f.snapErr != nil {
		return 2, f.snapErr
	}
	n, err := w.Write([]byte("snap"))
	return int64(n), err
}

type ctxKey struct{}

// TestSaveState checks that the maintenance with a StateStore does what the
// default maintenance does: GC, then a snapshot, which is not written if GC
// or the snapshot fails.
func TestSaveState(t *testing.T) {
	require.Nil(t, saveState(t.Context(), nil, StateNflog, &fakeSnapshotter{}))

	errGC := errors.New("gc failed")
	errSnap := errors.New("snapshot failed")
	errSave := errors.New("save failed")
	for _, tc := range []struct {
		name      string
		gcErr     error
		snapErr   error
		saveErr   error
		wantCalls []string
		wantSize  int64
		wantErr   error
		wantSaved bool
	}{
		{name: "ok", wantCalls: []string{"gc", "snapshot"}, wantSize: 4, wantSaved: true},
		{name: "gc error", gcErr: errGC, wantCalls: []string{"gc"}, wantErr: errGC},
		{name: "snapshot error", snapErr: errSnap, wantCalls: []string{"gc", "snapshot"}, wantSize: 2, wantErr: errSnap},
		{name: "save error", saveErr: errSave, wantCalls: []string{"gc", "snapshot"}, wantSize: 4, wantErr: errSave},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newMemStateStore()
			store.saveErr = tc.saveErr
			snap := &fakeSnapshotter{gcErr: tc.gcErr, snapErr: tc.snapErr}
			ctx := context.WithValue(t.Context(), ctxKey{}, "maintenance")
			var gotCtx context.Context
			fn := saveState(ctx, saveCtxRecorder{store, &gotCtx}, StateSilences, snap)
			require.NotNil(t, fn)

			size, err := fn()
			require.Equal(t, tc.wantCalls, snap.calls)
			require.Equal(t, tc.wantSize, size)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
			} else {
				require.NoError(t, err)
			}
			if tc.saveErr != nil {
				require.EqualError(t, err, "unable to save silences state: save failed")
			}
			data, saves := store.get(StateSilences)
			if tc.wantSaved {
				require.Equal(t, 1, saves)
				require.Equal(t, "snap", string(data))
				require.Equal(t, "maintenance", gotCtx.Value(ctxKey{}))
			} else {
				require.Zero(t, saves)
			}
		})
	}
}

// saveCtxRecorder records the context passed to Save.
type saveCtxRecorder struct {
	*memStateStore
	ctx *context.Context
}

func (r saveCtxRecorder) Save(ctx context.Context, name string, data []byte) error {
	*r.ctx = ctx
	return r.memStateStore.Save(ctx, name, data)
}
