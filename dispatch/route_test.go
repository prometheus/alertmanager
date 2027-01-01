// Copyright 2015 Prometheus Team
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

package dispatch

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"
	"go.yaml.in/yaml/v2"

	"github.com/prometheus/alertmanager/config"
	"github.com/prometheus/alertmanager/pkg/labels"
)

func TestRouteMatch(t *testing.T) {
	in := `
receiver: 'notify-def'

routes:
- match:
    owner: 'team-A'

  receiver: 'notify-A'

  routes:
  - match:
      env: 'testing'

    receiver: 'notify-testing'
    group_by: [...]

  - match:
      env: "production"

    receiver: 'notify-productionA'
    group_wait: 1m

    continue: true

  - match_re:
      env: "produ.*"
      job: ".*"

    receiver: 'notify-productionB'
    group_wait: 30s
    group_interval: 5m
    repeat_interval: 1h
    group_by: ['job']

- match_re:
    owner: 'team-(B|C)'

  group_by: ['foo', 'bar']
  group_wait: 2m
  receiver: 'notify-BC'

- match:
    group_by: 'role'
  group_by: ['role']

  routes:
  - match:
      env: 'testing'
    receiver: 'notify-testing'
    routes:
    - match:
        wait: 'long'
      group_wait: 2m
`

	var ctree config.Route
	if err := yaml.UnmarshalStrict([]byte(in), &ctree); err != nil {
		t.Fatal(err)
	}
	var (
		def  = DefaultRouteOpts
		tree = NewRoute(&ctree, nil)
	)
	lset := func(labels ...string) map[model.LabelName]struct{} {
		s := map[model.LabelName]struct{}{}
		for _, ls := range labels {
			s[model.LabelName(ls)] = struct{}{}
		}
		return s
	}

	tests := []struct {
		input  model.LabelSet
		result []*RouteOpts
		keys   []string
	}{
		{
			input: model.LabelSet{
				"owner": "team-A",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-A",
					GroupBy:        def.GroupBy,
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{owner=\"team-A\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "unset",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-A",
					GroupBy:        def.GroupBy,
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{owner=\"team-A\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-C",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-BC",
					GroupBy:        lset("foo", "bar"),
					GroupByAll:     false,
					GroupWait:      2 * time.Minute,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{owner=~\"^(?:team-(B|C))$\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "testing",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-testing",
					GroupBy:        lset(),
					GroupByAll:     true,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{owner=\"team-A\"}/{env=\"testing\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "production",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-productionA",
					GroupBy:        def.GroupBy,
					GroupByAll:     false,
					GroupWait:      1 * time.Minute,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
				{
					Receiver:       "notify-productionB",
					GroupBy:        lset("job"),
					GroupByAll:     false,
					GroupWait:      30 * time.Second,
					GroupInterval:  5 * time.Minute,
					RepeatInterval: 1 * time.Hour,
					Labels:         def.Labels,
				},
			},
			keys: []string{
				"{}/{owner=\"team-A\"}/{env=\"production\"}",
				"{}/{owner=\"team-A\"}/{env=~\"^(?:produ.*)$\",job=~\"^(?:.*)$\"}",
			},
		},
		{
			input: model.LabelSet{
				"group_by": "role",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-def",
					GroupBy:        lset("role"),
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{group_by=\"role\"}"},
		},
		{
			input: model.LabelSet{
				"env":      "testing",
				"group_by": "role",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-testing",
					GroupBy:        lset("role"),
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{group_by=\"role\"}/{env=\"testing\"}"},
		},
		{
			input: model.LabelSet{
				"env":      "testing",
				"group_by": "role",
				"wait":     "long",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-testing",
					GroupBy:        lset("role"),
					GroupByAll:     false,
					GroupWait:      2 * time.Minute,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{group_by=\"role\"}/{env=\"testing\"}/{wait=\"long\"}"},
		},
	}

	for _, test := range tests {
		var matches []*RouteOpts
		var keys []string

		for _, r := range tree.Match(test.input) {
			matches = append(matches, &r.RouteOpts)
			keys = append(keys, r.Key())
		}

		if !reflect.DeepEqual(matches, test.result) {
			t.Errorf("\nexpected:\n%v\ngot:\n%v", test.result, matches)
		}

		if !reflect.DeepEqual(keys, test.keys) {
			t.Errorf("\nexpected:\n%v\ngot:\n%v", test.keys, keys)
		}
	}
}

func TestRouteWalk(t *testing.T) {
	in := `
receiver: 'notify-def'

routes:
- match:
    owner: 'team-A'

  receiver: 'notify-A'

  routes:
  - match:
      env: 'testing'

    receiver: 'notify-testing'
    group_by: [...]

  - match:
      env: "production"

    receiver: 'notify-productionA'
    group_wait: 1m

    continue: true

  - match_re:
      env: "produ.*"
      job: ".*"

    receiver: 'notify-productionB'
    group_wait: 30s
    group_interval: 5m
    repeat_interval: 1h
    group_by: ['job']


- match_re:
    owner: 'team-(B|C)'

  group_by: ['foo', 'bar']
  group_wait: 2m
  receiver: 'notify-BC'

- match:
    group_by: 'role'
  group_by: ['role']

  routes:
  - match:
      env: 'testing'
    receiver: 'notify-testing'
    routes:
    - match:
        wait: 'long'
      group_wait: 2m
`

	var ctree config.Route
	if err := yaml.UnmarshalStrict([]byte(in), &ctree); err != nil {
		t.Fatal(err)
	}
	tree := NewRoute(&ctree, nil)

	expected := []string{
		"notify-def",
		"notify-A",
		"notify-testing",
		"notify-productionA",
		"notify-productionB",
		"notify-BC",
		"notify-def",
		"notify-testing",
		"notify-testing",
	}

	var got []string
	tree.Walk(func(r *Route) {
		got = append(got, r.RouteOpts.Receiver)
	})

	if !reflect.DeepEqual(got, expected) {
		t.Errorf("\nexpected:\n%v\ngot:\n%v", expected, got)
	}
}

func TestInheritParentGroupByAll(t *testing.T) {
	in := `
routes:
- match:
    env: 'parent'
  group_by: ['...']

  routes:
  - match:
      env: 'child1'

  - match:
      env: 'child2'
    group_by: ['foo']
`

	var ctree config.Route
	if err := yaml.UnmarshalStrict([]byte(in), &ctree); err != nil {
		t.Fatal(err)
	}

	tree := NewRoute(&ctree, nil)
	parent := tree.Routes[0]
	child1 := parent.Routes[0]
	child2 := parent.Routes[1]
	require.True(t, parent.RouteOpts.GroupByAll)
	require.True(t, child1.RouteOpts.GroupByAll)
	require.False(t, child2.RouteOpts.GroupByAll)
}

func TestRouteMatchers(t *testing.T) {
	in := `
receiver: 'notify-def'

routes:
- matchers: ['{owner="team-A"}', '{level!="critical"}']

  receiver: 'notify-A'

  routes:
  - matchers: ['{env="testing"}', '{baz!~".*quux"}']

    receiver: 'notify-testing'
    group_by: [...]

  - matchers: ['{env="production"}']

    receiver: 'notify-productionA'
    group_wait: 1m

    continue: true

  - matchers: [ env=~"produ.*", job=~".*"]

    receiver: 'notify-productionB'
    group_wait: 30s
    group_interval: 5m
    repeat_interval: 1h
    group_by: ['job']


- matchers: [owner=~"team-(B|C)"]

  group_by: ['foo', 'bar']
  group_wait: 2m
  receiver: 'notify-BC'

- matchers: [group_by="role"]
  group_by: ['role']

  routes:
  - matchers: ['{env="testing"}']
    receiver: 'notify-testing'
    routes:
    - matchers: [wait="long"]
      group_wait: 2m
`

	var ctree config.Route
	if err := yaml.UnmarshalStrict([]byte(in), &ctree); err != nil {
		t.Fatal(err)
	}
	var (
		def  = DefaultRouteOpts
		tree = NewRoute(&ctree, nil)
	)
	lset := func(labels ...string) map[model.LabelName]struct{} {
		s := map[model.LabelName]struct{}{}
		for _, ls := range labels {
			s[model.LabelName(ls)] = struct{}{}
		}
		return s
	}

	tests := []struct {
		input  model.LabelSet
		result []*RouteOpts
		keys   []string
	}{
		{
			input: model.LabelSet{
				"owner": "team-A",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-A",
					GroupBy:        def.GroupBy,
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{level!=\"critical\",owner=\"team-A\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "unset",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-A",
					GroupBy:        def.GroupBy,
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{level!=\"critical\",owner=\"team-A\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-C",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-BC",
					GroupBy:        lset("foo", "bar"),
					GroupByAll:     false,
					GroupWait:      2 * time.Minute,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{owner=~\"team-(B|C)\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "testing",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-testing",
					GroupBy:        lset(),
					GroupByAll:     true,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{level!=\"critical\",owner=\"team-A\"}/{baz!~\".*quux\",env=\"testing\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "production",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-productionA",
					GroupBy:        def.GroupBy,
					GroupByAll:     false,
					GroupWait:      1 * time.Minute,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
				{
					Receiver:       "notify-productionB",
					GroupBy:        lset("job"),
					GroupByAll:     false,
					GroupWait:      30 * time.Second,
					GroupInterval:  5 * time.Minute,
					RepeatInterval: 1 * time.Hour,
					Labels:         def.Labels,
				},
			},
			keys: []string{
				"{}/{level!=\"critical\",owner=\"team-A\"}/{env=\"production\"}",
				"{}/{level!=\"critical\",owner=\"team-A\"}/{env=~\"produ.*\",job=~\".*\"}",
			},
		},
		{
			input: model.LabelSet{
				"group_by": "role",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-def",
					GroupBy:        lset("role"),
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{group_by=\"role\"}"},
		},
		{
			input: model.LabelSet{
				"env":      "testing",
				"group_by": "role",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-testing",
					GroupBy:        lset("role"),
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{group_by=\"role\"}/{env=\"testing\"}"},
		},
		{
			input: model.LabelSet{
				"env":      "testing",
				"group_by": "role",
				"wait":     "long",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-testing",
					GroupBy:        lset("role"),
					GroupByAll:     false,
					GroupWait:      2 * time.Minute,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{group_by=\"role\"}/{env=\"testing\"}/{wait=\"long\"}"},
		},
	}

	for _, test := range tests {
		var matches []*RouteOpts
		var keys []string

		for _, r := range tree.Match(test.input) {
			matches = append(matches, &r.RouteOpts)
			keys = append(keys, r.Key())
		}

		if !reflect.DeepEqual(matches, test.result) {
			t.Errorf("\nexpected:\n%v\ngot:\n%v", test.result, matches)
		}

		if !reflect.DeepEqual(keys, test.keys) {
			t.Errorf("\nexpected:\n%v\ngot:\n%v", test.keys, keys)
		}
	}
}

func TestRouteMatchersAndMatch(t *testing.T) {
	in := `
receiver: 'notify-def'

routes:
- matchers: ['{owner="team-A"}', '{level!="critical"}']

  receiver: 'notify-A'

  routes:
  - matchers: ['{env="testing"}', '{baz!~".*quux"}']

    receiver: 'notify-testing'
    group_by: [...]

  - match:
      env: "production"

    receiver: 'notify-productionA'
    group_wait: 1m

    continue: true

  - matchers: [ env=~"produ.*", job=~".*"]

    receiver: 'notify-productionB'
    group_wait: 30s
    group_interval: 5m
    repeat_interval: 1h
    group_by: ['job']

- match_re:
    owner: 'team-(B|C)'

  group_by: ['foo', 'bar']
  group_wait: 2m
  receiver: 'notify-BC'

- matchers: [group_by="role"]
  group_by: ['role']

  routes:
  - matchers: ['{env="testing"}']
    receiver: 'notify-testing'
    routes:
    - matchers: [wait="long"]
      group_wait: 2m
`

	var ctree config.Route
	if err := yaml.UnmarshalStrict([]byte(in), &ctree); err != nil {
		t.Fatal(err)
	}
	var (
		def  = DefaultRouteOpts
		tree = NewRoute(&ctree, nil)
	)
	lset := func(labels ...string) map[model.LabelName]struct{} {
		s := map[model.LabelName]struct{}{}
		for _, ls := range labels {
			s[model.LabelName(ls)] = struct{}{}
		}
		return s
	}

	tests := []struct {
		input  model.LabelSet
		result []*RouteOpts
		keys   []string
	}{
		{
			input: model.LabelSet{
				"owner": "team-A",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-A",
					GroupBy:        def.GroupBy,
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{level!=\"critical\",owner=\"team-A\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "unset",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-A",
					GroupBy:        def.GroupBy,
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{level!=\"critical\",owner=\"team-A\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-C",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-BC",
					GroupBy:        lset("foo", "bar"),
					GroupByAll:     false,
					GroupWait:      2 * time.Minute,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{owner=~\"^(?:team-(B|C))$\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "testing",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-testing",
					GroupBy:        lset(),
					GroupByAll:     true,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{level!=\"critical\",owner=\"team-A\"}/{baz!~\".*quux\",env=\"testing\"}"},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "production",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-productionA",
					GroupBy:        def.GroupBy,
					GroupByAll:     false,
					GroupWait:      1 * time.Minute,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
				{
					Receiver:       "notify-productionB",
					GroupBy:        lset("job"),
					GroupByAll:     false,
					GroupWait:      30 * time.Second,
					GroupInterval:  5 * time.Minute,
					RepeatInterval: 1 * time.Hour,
					Labels:         def.Labels,
				},
			},
			keys: []string{
				"{}/{level!=\"critical\",owner=\"team-A\"}/{env=\"production\"}",
				"{}/{level!=\"critical\",owner=\"team-A\"}/{env=~\"produ.*\",job=~\".*\"}",
			},
		},
		{
			input: model.LabelSet{
				"group_by": "role",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-def",
					GroupBy:        lset("role"),
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{group_by=\"role\"}"},
		},
		{
			input: model.LabelSet{
				"env":      "testing",
				"group_by": "role",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-testing",
					GroupBy:        lset("role"),
					GroupByAll:     false,
					GroupWait:      def.GroupWait,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{group_by=\"role\"}/{env=\"testing\"}"},
		},
		{
			input: model.LabelSet{
				"env":      "testing",
				"group_by": "role",
				"wait":     "long",
			},
			result: []*RouteOpts{
				{
					Receiver:       "notify-testing",
					GroupBy:        lset("role"),
					GroupByAll:     false,
					GroupWait:      2 * time.Minute,
					GroupInterval:  def.GroupInterval,
					RepeatInterval: def.RepeatInterval,
					Labels:         def.Labels,
				},
			},
			keys: []string{"{}/{group_by=\"role\"}/{env=\"testing\"}/{wait=\"long\"}"},
		},
	}

	for _, test := range tests {
		var matches []*RouteOpts
		var keys []string

		for _, r := range tree.Match(test.input) {
			matches = append(matches, &r.RouteOpts)
			keys = append(keys, r.Key())
		}

		if !reflect.DeepEqual(matches, test.result) {
			t.Errorf("\nexpected:\n%v\ngot:\n%v", test.result, matches)
		}

		if !reflect.DeepEqual(keys, test.keys) {
			t.Errorf("\nexpected:\n%v\ngot:\n%v", test.keys, keys)
		}
	}
}

func TestRouteLabelsLoading(t *testing.T) {
	in := `
receiver: "notify-def"

routes:
  - matchers: ['{owner="team-A"}', '{level!="critical"}']
    labels:
      team: "team-A"
    receiver: "notify-A"

    routes:
      - matchers: ['{env="testing"}', '{baz!~".*quux"}']
        labels:
          team: "team-A-testing"

      - matchers: ['{env="production"}']
        labels:
          severity: "production"
  - matchers: ['{owner="team-B"}']
    receiver: "notify-B"
`

	var ctree config.Route
	if err := yaml.UnmarshalStrict([]byte(in), &ctree); err != nil {
		t.Logf("original yaml:\n%s", in)
		t.Fatal(err)
	}
	tree := NewRoute(&ctree, nil)

	tests := []struct {
		input               model.LabelSet
		expectedRouteLabels model.LabelSet
	}{
		{
			input: model.LabelSet{
				"owner": "team-A",
			},
			expectedRouteLabels: model.LabelSet{
				"team": "team-A",
			},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "testing",
			},
			expectedRouteLabels: model.LabelSet{
				"team": "team-A-testing",
			},
		},
		{
			input: model.LabelSet{
				"owner": "team-A",
				"env":   "production",
			},
			expectedRouteLabels: model.LabelSet{
				"team":     "team-A",
				"severity": "production",
			},
		},
		{
			input: model.LabelSet{
				"owner": "team-B",
				"env":   "production",
			},
			expectedRouteLabels: model.LabelSet{},
		},
	}

	for _, test := range tests {
		var matches []*RouteOpts

		for _, r := range tree.Match(test.input) {
			matches = append(matches, &r.RouteOpts)
		}

		// This is just to simplify the tests: we construct the tests with only
		// one route matching on purpose. In general we can have multiple matches
		// and multiple route labels, and that is tested in previous unit tests.
		if len(matches) != 1 {
			t.Errorf("expected one route, got %d", len(matches))
			continue
		}

		if !reflect.DeepEqual(matches[0].Labels, test.expectedRouteLabels) {
			t.Errorf("\nexpected:\n%v\ngot:\n%v", test.expectedRouteLabels, matches[0].Labels)
		}
	}
}

func TestRouteID(t *testing.T) {
	in := `
receiver: default
routes:
- continue: true
  matchers:
  - foo=bar
  receiver: test1
  routes:
  - matchers:
    - bar=baz
- continue: true
  matchers:
  - foo=bar
  receiver: test1
  routes:
  - matchers:
    - bar=baz
- continue: true
  matchers:
  - foo=bar
  receiver: test2
  routes:
  - matchers:
    - bar=baz
- continue: true
  matchers:
  - bar=baz
  receiver: test3
  routes:
  - matchers:
    - baz=qux
  - matchers:
    - qux=corge
- continue: true
  matchers:
  - qux=~"[a-zA-Z0-9]+"
- continue: true
  matchers:
  - corge!~"[0-9]+"
`
	cr := config.Route{}
	require.NoError(t, yaml.Unmarshal([]byte(in), &cr))
	r := NewRoute(&cr, nil)

	expected := []string{
		"{}",
		"{}/{foo=\"bar\"}/0",
		"{}/{foo=\"bar\"}/0/{bar=\"baz\"}/0",
		"{}/{foo=\"bar\"}/1",
		"{}/{foo=\"bar\"}/1/{bar=\"baz\"}/0",
		"{}/{foo=\"bar\"}/2",
		"{}/{foo=\"bar\"}/2/{bar=\"baz\"}/0",
		"{}/{bar=\"baz\"}/3",
		"{}/{bar=\"baz\"}/3/{baz=\"qux\"}/0",
		"{}/{bar=\"baz\"}/3/{qux=\"corge\"}/1",
		"{}/{qux=~\"[a-zA-Z0-9]+\"}/4",
		"{}/{corge!~\"[0-9]+\"}/5",
	}

	var actual []string
	r.Walk(func(r *Route) {
		actual = append(actual, r.ID())
	})
	require.ElementsMatch(t, actual, expected)
}

func TestRouteIndices(t *testing.T) {
	in := `
receiver: 'notify-def'

routes:
- match:
    owner: 'team-A'

  receiver: 'notify-A'

  routes:
  - match:
      env: 'testing'

    receiver: 'notify-testing'
    group_by: [...]

  - match:
      env: "production"

    receiver: 'notify-productionA'
    group_wait: 1m

    continue: true

  - match_re:
      env: "produ.*"
      job: ".*"

    receiver: 'notify-productionB'
    group_wait: 30s
    group_interval: 5m
    repeat_interval: 1h
    group_by: ['job']

- match_re:
    owner: 'team-(B|C)'

  group_by: ['foo', 'bar']
  group_wait: 2m
  receiver: 'notify-BC'

- match:
    group_by: 'role'
  group_by: ['role']

  routes:
  - match:
      env: 'testing'
    receiver: 'notify-testing'
    routes:
    - match:
        wait: 'long'
      group_wait: 2m
`

	var ctree config.Route
	if err := yaml.UnmarshalStrict([]byte(in), &ctree); err != nil {
		t.Fatal(err)
	}
	tree := NewRoute(&ctree, nil)

	// Collect all indices
	var indices []int
	var totalNodes int
	tree.Walk(func(r *Route) {
		indices = append(indices, r.Idx)
		totalNodes++
	})

	// All indices are unique
	seenIndices := make(map[int]bool)
	for _, idx := range indices {
		require.False(t, seenIndices[idx], "Index %d appears more than once", idx)
		seenIndices[idx] = true
	}

	// Root index equals total nodes - 1
	require.Equal(t, totalNodes-1, tree.Idx, "Root index should equal total nodes - 1")

	// All indices are in range [0, totalNodes)
	for _, idx := range indices {
		require.GreaterOrEqual(t, idx, 0, "Index should be >= 0")
		require.Less(t, idx, totalNodes, "Index should be < total nodes")
	}
}

func TestAggregations(t *testing.T) {
	in := `
receiver: 'default'
group_by: ['alertname']
routes:
- matchers: [team=a]
  receiver: 'team-a'
  continue: true
- matchers: [team=a]
  receiver: 'team-a'
- matchers: [team=b]
  receiver: 'team-b'
  routes:
  - matchers: [env=~"prod.*"]
  - matchers: [env=~"prod.*"]
    group_wait: 1m
  - matchers: [env=~"prod.*"]
    group_by: [alertname, env]
- matchers: [team=c]
  receiver: 'team-b'
`
	var ctree config.Route
	require.NoError(t, yaml.UnmarshalStrict([]byte(in), &ctree))
	tree := NewRoute(&ctree, nil)

	// root, team=a (shared by two routes), team=b, team=b/env=prod (two routes
	// with different timings), team=b/env=prod with another group_by, team=c.
	aggs := tree.Aggregations()
	require.Len(t, aggs, 6)
	ids := map[string]struct{}{}
	for _, agg := range aggs {
		require.NotEmpty(t, agg.Routes)
		for _, r := range agg.Routes {
			require.Same(t, agg, r.Aggregation)
			require.Equal(t, agg.Key, r.Key())
			require.Equal(t, agg.Receiver, r.RouteOpts.Receiver)
		}
		ids[agg.ID] = struct{}{}
	}
	require.Len(t, ids, len(aggs), "aggregation IDs must be unique")

	// Identical siblings share one aggregation.
	require.Same(t, tree.Routes[0].Aggregation, tree.Routes[1].Aggregation)
	require.Equal(t, []*Route{tree.Routes[0], tree.Routes[1]}, tree.Routes[0].Aggregation.Routes)
	require.Equal(t, []labels.Matchers{tree.Routes[0].Matchers}, tree.Routes[0].Aggregation.MatcherSets)

	// Siblings with the same key, receiver and group_by but different timings
	// share the aggregation.
	b := tree.Routes[2]
	require.Equal(t, b.Routes[0].Key(), b.Routes[1].Key())
	require.Same(t, b.Routes[0].Aggregation, b.Routes[1].Aggregation)
	require.Equal(t, []labels.Matchers{b.Routes[0].Matchers}, b.Routes[0].Aggregation.MatcherSets)

	// A different group_by makes a different aggregation.
	require.NotSame(t, b.Routes[0].Aggregation, b.Routes[2].Aggregation)

	// Routes with the same options on different paths do not share.
	require.NotSame(t, b.Aggregation, tree.Routes[3].Aggregation)

	// IDs only depend on the configuration.
	again := NewRoute(&ctree, nil)
	for i, agg := range again.Aggregations() {
		require.Equal(t, aggs[i].ID, agg.ID)
	}

	// Only the root knows the aggregations.
	require.Nil(t, b.Aggregations())

	// Route and Aggregation marshal to JSON without cycling through Routes.
	_, err := json.Marshal(tree)
	require.NoError(t, err)
}

func TestAggregationID(t *testing.T) {
	base := func() RouteOpts {
		return RouteOpts{
			Receiver:            "r",
			GroupBy:             map[model.LabelName]struct{}{"a": {}, "b": {}},
			GroupWait:           time.Second,
			GroupInterval:       time.Minute,
			RepeatInterval:      time.Hour,
			MuteTimeIntervals:   []string{"m1", "m2"},
			ActiveTimeIntervals: []string{"a1"},
			Labels:              model.LabelSet{"x": "1", "y": "2"},
		}
	}
	id := func(o RouteOpts) string {
		return aggregationKey{key: "{}", receiver: o.Receiver, groupBy: o.groupByKey()}.id()
	}
	ref := id(base())
	// The ID is exposed in the API, webhooks and events; do not change the hash.
	require.Equal(t, "9e31fa06d017b797", ref)

	// group_by is ignored under group_by_all.
	all, allNoGroupBy := base(), base()
	all.GroupByAll = true
	allNoGroupBy.GroupByAll = true
	allNoGroupBy.GroupBy = nil
	require.Equal(t, id(all), id(allNoGroupBy))
	require.NotEqual(t, ref, id(all))

	// The receiver, group_by and the key change the ID.
	grouping := map[string]func(o *RouteOpts){
		"receiver": func(o *RouteOpts) { o.Receiver = "other" },
		"group_by": func(o *RouteOpts) { delete(o.GroupBy, "b") },
	}
	for name, change := range grouping {
		o := base()
		change(&o)
		require.NotEqual(t, ref, id(o), name)
	}
	o := base()
	require.NotEqual(t, ref, aggregationKey{key: `{}/{a="1"}`, receiver: o.Receiver, groupBy: o.groupByKey()}.id())

	// The other options do not.
	others := map[string]func(o *RouteOpts){
		"group_wait":            func(o *RouteOpts) { o.GroupWait = 2 * time.Second },
		"group_interval":        func(o *RouteOpts) { o.GroupInterval = 2 * time.Minute },
		"repeat_interval":       func(o *RouteOpts) { o.RepeatInterval = 2 * time.Hour },
		"mute_time_intervals":   func(o *RouteOpts) { o.MuteTimeIntervals = []string{"m1"} },
		"active_time_intervals": func(o *RouteOpts) { o.ActiveTimeIntervals = nil },
		"label name":            func(o *RouteOpts) { o.Labels = model.LabelSet{"x": "1", "z": "2"} },
		"label value":           func(o *RouteOpts) { o.Labels["x"] = "2" },
	}
	for name, change := range others {
		o := base()
		change(&o)
		require.Equal(t, ref, id(o), name)
	}
}

type routeKeyCases struct {
	Receivers string `yaml:"receivers"`
	Cases     []struct {
		Name    string `yaml:"name"`
		Warning string `yaml:"warning"`
		Config  string `yaml:"config"`
	} `yaml:"cases"`
}

// TestRouteWarnings checks the warning about routes with the same key and
// receiver but different options against the trees in testdata, and that it
// agrees with the slots: routes it does not report share their groups.
func TestRouteWarnings(t *testing.T) {
	t.Parallel()

	data, err := os.ReadFile("testdata/route_keys.yaml")
	require.NoError(t, err)
	var cases routeKeyCases
	require.NoError(t, yaml.UnmarshalStrict(data, &cases))
	require.NotEmpty(t, cases.Cases)

	for _, tc := range cases.Cases {
		t.Run(tc.Name, func(t *testing.T) {
			t.Parallel()
			conf, err := config.Load(tc.Config + cases.Receivers)
			require.NoError(t, err)
			tree := NewRoute(conf.Route, conf.Aggregations)

			warnings := tree.Warnings()
			if tc.Warning == "" {
				require.Empty(t, warnings)
			} else {
				require.Len(t, warnings, 1)
				require.Contains(t, warnings[0], tc.Warning)
			}

			// Routes whose groups share a key prefix and receiver share a slot
			// exactly when no option differs.
			d := &Dispatcher{route: tree}
			d.assignSlots()
			var routes []*Route
			tree.Walk(func(r *Route) { routes = append(routes, r) })
			for i, a := range routes {
				for _, b := range routes[i+1:] {
					if a.Aggregation.Key != b.Aggregation.Key || a.RouteOpts.Receiver != b.RouteOpts.Receiver {
						continue
					}
					require.Equal(t, len(differingOptions(&a.RouteOpts, &b.RouteOpts)) == 0, a.slot == b.slot, "%s and %s", a.ID(), b.ID())
				}
			}
		})
	}
}

func TestNamedAggregations(t *testing.T) {
	conf, err := config.Load(`
receivers:
- name: default
- name: pages
- name: tickets
time_intervals:
- name: weekends
  time_intervals:
  - weekdays: ['saturday', 'sunday']
aggregations:
- name: pages
  receiver: pages
  group_by: [alertname]
  mute_time_intervals: [weekends]
  labels:
    team: x
route:
  receiver: default
  group_by: [service]
  group_wait: 1s
  routes:
  - matchers: [team=a]
    aggregation: pages
    continue: true
    routes:
    - matchers: [severity=low]
      receiver: tickets
  - matchers: [team=b]
    aggregation: pages
  - matchers: [team=c]
    receiver: pages
    group_by: [alertname]
  - matchers: [team=d]
    aggregation: team-d
    group_wait: 5s
`)
	require.NoError(t, err)
	tree := NewRoute(conf.Route, conf.Aggregations)
	a, b, c, dRoute := tree.Routes[0], tree.Routes[1], tree.Routes[2], tree.Routes[3]

	// Routes with different keys referencing the same name feed one aggregation.
	require.Same(t, a.Aggregation, b.Aggregation)
	agg := a.Aggregation
	require.Equal(t, "pages", agg.ID)
	require.Equal(t, "pages", agg.Name)
	require.Equal(t, "pages", agg.Key)
	require.Equal(t, []*Route{a, b}, agg.Routes)
	require.Equal(t, []labels.Matchers{a.Matchers, b.Matchers}, agg.MatcherSets)

	// The options come from the aggregation, not from the parent route.
	require.Equal(t, "pages", a.RouteOpts.Receiver)
	require.Equal(t, map[model.LabelName]struct{}{"alertname": {}}, a.RouteOpts.GroupBy)
	require.Equal(t, DefaultRouteOpts.GroupWait, a.RouteOpts.GroupWait, "the root's group_wait is not inherited")
	require.Equal(t, []string{"weekends"}, a.RouteOpts.MuteTimeIntervals)
	require.Equal(t, model.LabelSet{"team": "x"}, a.RouteOpts.Labels)
	require.Equal(t, "pages", agg.Receiver)
	d := &Dispatcher{route: tree}
	d.assignSlots()
	require.Equal(t, a.RouteOpts, a.slot.opts)
	require.Same(t, a.slot, b.slot, "routes of a named aggregation share a slot whatever their matchers")

	// A route without a name gets a derived aggregation of its own.
	require.NotSame(t, agg, c.Aggregation)
	require.Empty(t, c.Aggregation.Name)
	require.Equal(t, c.Key(), c.Aggregation.Key)

	// Children inherit the options of the aggregation and may override them.
	low := a.Routes[0]
	require.Equal(t, "tickets", low.RouteOpts.Receiver)
	require.Equal(t, a.RouteOpts.GroupBy, low.RouteOpts.GroupBy)
	require.Equal(t, a.RouteOpts.Labels, low.RouteOpts.Labels)
	require.Empty(t, low.Aggregation.Name)
	require.Equal(t, low.Key(), low.Aggregation.Key)

	// A single route with an implicit aggregation name keeps its inherited and
	// inline options while using the name as its aggregation ID and key.
	require.Equal(t, "team-d", dRoute.Aggregation.ID)
	require.Equal(t, "team-d", dRoute.Aggregation.Name)
	require.Equal(t, "team-d", dRoute.Aggregation.Key)
	require.Equal(t, []labels.Matchers{dRoute.Matchers}, dRoute.Aggregation.MatcherSets)
	require.Equal(t, "default", dRoute.RouteOpts.Receiver)
	require.Equal(t, map[model.LabelName]struct{}{"service": {}}, dRoute.RouteOpts.GroupBy)
	require.Equal(t, 5*time.Second, dRoute.RouteOpts.GroupWait)
}
