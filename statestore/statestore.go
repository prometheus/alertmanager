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

// Package statestore defines where the notification log and the silences
// keep their snapshots between restarts.
package statestore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
)

// Names of the snapshots that the notification log and the silences load
// from and save to a Store. They are also the names of the snapshot files in
// the data directory of Alertmanager.
const (
	NotificationLog = "nflog"
	Silences        = "silences"
)

// Store keeps named snapshots.
//
// Save can be called concurrently for different names, but not for the same
// name.
type Store interface {
	// Load returns the last snapshot saved under name, or empty data and a
	// nil error if nothing has been saved under name yet.
	Load(ctx context.Context, name string) ([]byte, error)
	// Save replaces the snapshot saved under name. Save may retain data.
	Save(ctx context.Context, name string, data []byte) error
}

// FileStore is a Store that keeps each snapshot in a file named after the
// snapshot in a directory.
type FileStore struct {
	dir string
}

// NewFileStore returns a FileStore that keeps the snapshot files in dir. The
// directory must exist.
func NewFileStore(dir string) *FileStore {
	return &FileStore{dir: dir}
}

// Load reads the snapshot file. A missing file is not an error. The context
// is not used.
func (s *FileStore) Load(_ context.Context, name string) ([]byte, error) {
	b, err := os.ReadFile(filepath.Join(s.dir, name))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	return b, err
}

// Save writes data to a temporary file in the same directory and then renames
// it to the snapshot file, so the snapshot file is replaced only when data
// has been written completely. The context is not used.
func (s *FileStore) Save(_ context.Context, name string, data []byte) error {
	filename := filepath.Join(s.dir, name)
	tmpFilename := fmt.Sprintf("%s.%x", filename, uint64(rand.Int63()))

	f, err := os.Create(tmpFilename)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(tmpFilename, filename)
	}
	if err != nil {
		_ = os.Remove(tmpFilename)
	}
	return err
}
