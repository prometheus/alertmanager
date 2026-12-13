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

package format

import (
	"fmt"
	"os"
	"sort"
	"text/tabwriter"

	"github.com/prometheus/alertmanager/api/v2/models"
)

type groupFormatter struct {
	SimpleFormatter
}

func init() {
	Formatters["group"] = &groupFormatter{SimpleFormatter{writer: os.Stdout}}
}

func (formatter *groupFormatter) FormatAlerts(alerts []*models.GettableAlert) error {
	counts := make(map[string]int)
	for _, alrt := range alerts {
		counts[alrt.Labels["alertname"]]++
	}

	names := make([]string, 0, len(counts))
	for name := range counts {
		names = append(names, name)
	}
	sort.Strings(names)

	w := tabwriter.NewWriter(formatter.writer, 0, 0, 2, ' ', 0)
	fmt.Fprintln(w, "Alertname\tCount")
	for _, name := range names {
		if _, err := fmt.Fprintf(w, "%s\t%d\n", name, counts[name]); err != nil {
			return err
		}
	}
	return w.Flush()
}
