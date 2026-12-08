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
	"fmt"
	"io"
	"path/filepath"
	"time"
)

// Names of the states passed to a StateStore. They match the names of the
// snapshot files in DataDir.
const (
	StateNflog    = "nflog"
	StateSilences = "silences"
)

// stateSaveTimeout bounds how long Stop waits for a StateStore to save the
// final snapshots.
const stateSaveTimeout = 5 * time.Second

// StateStore keeps the snapshots of the notification log and the silences
// outside of DataDir, for example in a database or an object store.
//
// New calls Load once for each state. Save is called after each maintenance
// run (see MaintenanceInterval) and once more by Stop. The data has the same
// format as the snapshot files in DataDir. Those files are neither read nor
// written when a StateStore is set.
//
// Save can be called concurrently for different states, but not for the
// same state.
type StateStore interface {
	// Load returns the last saved snapshot of the named state, or empty data
	// and a nil error if nothing has been saved yet. An error makes New fail.
	// New takes no context, so ctx is never cancelled: an implementation that
	// can block should apply its own timeout.
	Load(ctx context.Context, name string) ([]byte, error)
	// Save replaces the saved snapshot of the named state. An error is
	// logged and counted like a failed snapshot file write. Stop cancels ctx
	// if the final snapshots are not saved within 5 seconds, and waits for
	// Save to return. Save may retain data.
	Save(ctx context.Context, name string, data []byte) error
}

// snapshotter is implemented by *nflog.Log and *silence.Silences.
type snapshotter interface {
	GC() (int, error)
	Snapshot(w io.Writer) (int64, error)
}

// loadState returns where the named state is loaded from at startup: the
// snapshot file in DataDir, or the data from the StateStore if one is set.
// Exactly one of the two is set.
func loadState(opts Options, name string) (string, io.Reader, error) {
	if opts.StateStore == nil {
		return filepath.Join(opts.DataDir, name), nil, nil
	}
	b, err := opts.StateStore.Load(context.Background(), name)
	if err != nil {
		return "", nil, fmt.Errorf("unable to load %s state: %w", name, err)
	}
	return "", bytes.NewReader(b), nil
}

// saveState returns the maintenance function for the named state. It returns
// nil without a StateStore, so the default maintenance writes the snapshot
// file. With a StateStore it does what the default does, except that the
// snapshot goes to the store.
func saveState(ctx context.Context, store StateStore, name string, s snapshotter) func() (int64, error) {
	if store == nil {
		return nil
	}
	return func() (int64, error) {
		if _, err := s.GC(); err != nil {
			return 0, err
		}
		var buf bytes.Buffer
		size, err := s.Snapshot(&buf)
		if err != nil {
			return size, err
		}
		if err := store.Save(ctx, name, buf.Bytes()); err != nil {
			return size, fmt.Errorf("unable to save %s state: %w", name, err)
		}
		return size, nil
	}
}
