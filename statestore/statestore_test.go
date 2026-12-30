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

package statestore

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// requireFiles checks that dir contains exactly the given files.
func requireFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	got := []string{}
	for _, e := range entries {
		got = append(got, e.Name())
	}
	require.ElementsMatch(t, names, got)
}

func TestFileStoreLoadMissing(t *testing.T) {
	s := NewFileStore(t.TempDir())
	b, err := s.Load(t.Context(), NotificationLog)
	require.NoError(t, err)
	require.Empty(t, b)
}

func TestFileStoreLoadError(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, Silences), 0o755))
	_, err := NewFileStore(dir).Load(t.Context(), Silences)
	require.Error(t, err)
}

func TestFileStoreSaveLoad(t *testing.T) {
	dir := t.TempDir()
	s := NewFileStore(dir)

	require.NoError(t, s.Save(t.Context(), NotificationLog, []byte("first")))
	require.NoError(t, s.Save(t.Context(), Silences, []byte("silences")))
	require.NoError(t, s.Save(t.Context(), NotificationLog, []byte("second")))

	b, err := s.Load(t.Context(), NotificationLog)
	require.NoError(t, err)
	require.Equal(t, "second", string(b))
	b, err = s.Load(t.Context(), Silences)
	require.NoError(t, err)
	require.Equal(t, "silences", string(b))

	// The snapshot files have the names of the snapshots, and no temporary
	// files are left.
	requireFiles(t, dir, NotificationLog, Silences)
	b, err = os.ReadFile(filepath.Join(dir, NotificationLog))
	require.NoError(t, err)
	require.Equal(t, "second", string(b))
}

// TestFileStoreSaveError checks that a failed Save returns an error and
// leaves no temporary file.
func TestFileStoreSaveError(t *testing.T) {
	dir := t.TempDir()
	s := NewFileStore(dir)

	// The rename fails because the snapshot file is a non-empty directory.
	require.NoError(t, os.MkdirAll(filepath.Join(dir, NotificationLog, "keep"), 0o755))
	require.Error(t, s.Save(t.Context(), NotificationLog, []byte("next")))
	requireFiles(t, dir, NotificationLog)
	requireFiles(t, filepath.Join(dir, NotificationLog), "keep")

	// The directory does not exist.
	missing := NewFileStore(filepath.Join(dir, "missing"))
	require.Error(t, missing.Save(t.Context(), Silences, []byte("data")))
	requireFiles(t, dir, NotificationLog)
}
