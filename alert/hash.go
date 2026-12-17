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

package alert

import (
	"slices"
	"sync/atomic"

	"github.com/cespare/xxhash/v2"
	"github.com/prometheus/common/model"
)

// notificationHashSeparator follows each label name and value in the hashed
// encoding. The notification log persists the hashes, so the encoding must
// not change.
const notificationHashSeparator = "\xff"

// notificationHashNames is the number of label names hashed from the stack.
const notificationHashNames = 32

// NotificationHash returns the xxHash of the alert's labels that identifies it
// in the notification log, computed on first use and cached. Copies of the
// alert share the value, which stays valid because the labels never change.
// A hash of exactly 0 is recomputed on every call.
func (a *Alert) NotificationHash() uint64 {
	if h := atomic.LoadUint64(&a.notificationHash); h != 0 {
		return h
	}
	h := notificationHash(a.Labels)
	atomic.StoreUint64(&a.notificationHash, h)
	return h
}

// notificationHash hashes the labels sorted by name, each name and value
// followed by the separator, streaming them into the digest.
func notificationHash(labels model.LabelSet) uint64 {
	var buf [notificationHashNames]model.LabelName
	names := buf[:0]
	if len(labels) > len(buf) {
		names = make([]model.LabelName, 0, len(labels))
	}
	for name := range labels {
		names = append(names, name)
	}
	slices.Sort(names)

	var d xxhash.Digest
	d.Reset()
	for _, name := range names {
		// Digest writes cannot fail.
		_, _ = d.WriteString(string(name))
		_, _ = d.WriteString(notificationHashSeparator)
		_, _ = d.WriteString(string(labels[name]))
		_, _ = d.WriteString(notificationHashSeparator)
	}
	return d.Sum64()
}
