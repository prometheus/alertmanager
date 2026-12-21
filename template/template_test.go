// Copyright 2018 Prometheus Team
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

package template

import (
	"encoding/json"
	tmplhtml "html/template"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	tmpltext "text/template"
	"time"

	"github.com/prometheus/common/model"
	"github.com/stretchr/testify/require"

	"github.com/prometheus/alertmanager/alert"
)

func TestPairNames(t *testing.T) {
	pairs := Pairs{
		{"name1", "value1"},
		{"name2", "value2"},
		{"name3", "value3"},
	}

	expected := Strings{"name1", "name2", "name3"}
	require.Equal(t, expected, pairs.Names())
}

func TestPairValues(t *testing.T) {
	pairs := Pairs{
		{"name1", "value1"},
		{"name2", "value2"},
		{"name3", "value3"},
	}

	expected := Strings{"value1", "value2", "value3"}
	require.Equal(t, expected, pairs.Values())
}

func TestPairsString(t *testing.T) {
	pairs := Pairs{{"name1", "value1"}}
	require.Equal(t, "name1=value1", pairs.String())
	pairs = append(pairs, Pair{"name2", "value2"})
	require.Equal(t, "name1=value1, name2=value2", pairs.String())
}

func TestKVSortedPairs(t *testing.T) {
	kv := KV{"d": "dVal", "b": "bVal", "c": "cVal"}

	expectedPairs := Pairs{
		{"b", "bVal"},
		{"c", "cVal"},
		{"d", "dVal"},
	}

	for i, p := range kv.SortedPairs() {
		require.Equal(t, p.Name, expectedPairs[i].Name)
		require.Equal(t, p.Value, expectedPairs[i].Value)
	}

	// validates alertname always comes first
	kv = KV{"d": "dVal", "b": "bVal", "c": "cVal", "alertname": "alert", "a": "aVal"}

	expectedPairs = Pairs{
		{"alertname", "alert"},
		{"a", "aVal"},
		{"b", "bVal"},
		{"c", "cVal"},
		{"d", "dVal"},
	}

	for i, p := range kv.SortedPairs() {
		require.Equal(t, p.Name, expectedPairs[i].Name)
		require.Equal(t, p.Value, expectedPairs[i].Value)
	}
}

func TestKVRemove(t *testing.T) {
	kv := KV{
		"key1": "val1",
		"key2": "val2",
		"key3": "val3",
		"key4": "val4",
	}

	kv = kv.Remove([]string{"key2", "key4"})

	expected := Strings{"key1", "key3"}
	require.Equal(t, expected, kv.Names())
}

func TestAlertsFiring(t *testing.T) {
	alerts := Alerts{
		{Status: string(model.AlertFiring)},
		{Status: string(model.AlertResolved)},
		{Status: string(model.AlertFiring)},
		{Status: string(model.AlertResolved)},
		{Status: string(model.AlertResolved)},
	}

	for _, alrt := range alerts.Firing() {
		if alrt.Status != string(model.AlertFiring) {
			t.Errorf("unexpected status %q", alrt.Status)
		}
	}
}

func TestAlertsResolved(t *testing.T) {
	alerts := Alerts{
		{Status: string(model.AlertFiring)},
		{Status: string(model.AlertResolved)},
		{Status: string(model.AlertFiring)},
		{Status: string(model.AlertResolved)},
		{Status: string(model.AlertResolved)},
	}

	for _, alrt := range alerts.Resolved() {
		if alrt.Status != string(model.AlertResolved) {
			t.Errorf("unexpected status %q", alrt.Status)
		}
	}
}

func TestData(t *testing.T) {
	u, err := url.Parse("http://example.com/")
	require.NoError(t, err)
	tmpl := &Template{ExternalURL: u}
	startTime := time.Time{}.Add(1 * time.Second)
	endTime := time.Time{}.Add(2 * time.Second)

	for _, tc := range []struct {
		receiver    string
		groupLabels model.LabelSet
		routeLabels model.LabelSet
		alerts      []*alert.Alert

		exp *Data
	}{
		{
			receiver: "webhook",
			exp: &Data{
				Receiver:           "webhook",
				Status:             "resolved",
				Alerts:             Alerts{},
				NotificationReason: "first notification",
				GroupLabels:        KV{},
				CommonLabels:       KV{},
				CommonAnnotations:  KV{},
				ExternalURL:        u.String(),
			},
		},
		{
			receiver: "webhook",
			groupLabels: model.LabelSet{
				model.LabelName("job"): model.LabelValue("foo"),
			},
			alerts: []*alert.Alert{
				alert.New(model.Alert{
					StartsAt: startTime,
					Labels: model.LabelSet{
						model.LabelName("severity"): model.LabelValue("warning"),
						model.LabelName("job"):      model.LabelValue("foo"),
					},
					Annotations: model.LabelSet{
						model.LabelName("description"): model.LabelValue("something happened"),
						model.LabelName("runbook"):     model.LabelValue("foo"),
					},
				}, time.Time{}, false),
				alert.New(model.Alert{
					StartsAt: startTime,
					EndsAt:   endTime,
					Labels: model.LabelSet{
						model.LabelName("severity"): model.LabelValue("critical"),
						model.LabelName("job"):      model.LabelValue("foo"),
					},
					Annotations: model.LabelSet{
						model.LabelName("description"): model.LabelValue("something else happened"),
						model.LabelName("runbook"):     model.LabelValue("foo"),
					},
				}, time.Time{}, false),
			},
			exp: &Data{
				Receiver: "webhook",
				Status:   "firing",
				Alerts: Alerts{
					{
						Status:      "firing",
						Labels:      KV{"severity": "warning", "job": "foo"},
						Annotations: KV{"description": "something happened", "runbook": "foo"},
						StartsAt:    startTime,
						Fingerprint: "9266ef3da838ad95",
					},
					{
						Status:      "resolved",
						Labels:      KV{"severity": "critical", "job": "foo"},
						Annotations: KV{"description": "something else happened", "runbook": "foo"},
						StartsAt:    startTime,
						EndsAt:      endTime,
						Fingerprint: "3b15fd163d36582e",
					},
				},
				NotificationReason: "first notification",
				GroupLabels:        KV{"job": "foo"},
				CommonLabels:       KV{"job": "foo"},
				CommonAnnotations:  KV{"runbook": "foo"},
				ExternalURL:        u.String(),
			},
		},
		{
			receiver:    "webhook",
			groupLabels: model.LabelSet{},
			alerts: []*alert.Alert{
				alert.New(model.Alert{
					StartsAt: startTime,
					Labels: model.LabelSet{
						model.LabelName("severity"): model.LabelValue("warning"),
						model.LabelName("job"):      model.LabelValue("foo"),
					},
					Annotations: model.LabelSet{
						model.LabelName("description"): model.LabelValue("something happened"),
						model.LabelName("runbook"):     model.LabelValue("foo"),
					},
				}, time.Time{}, false),
				alert.New(model.Alert{
					StartsAt: startTime,
					EndsAt:   endTime,
					Labels: model.LabelSet{
						model.LabelName("severity"): model.LabelValue("critical"),
						model.LabelName("job"):      model.LabelValue("bar"),
					},
					Annotations: model.LabelSet{
						model.LabelName("description"): model.LabelValue("something else happened"),
						model.LabelName("runbook"):     model.LabelValue("bar"),
					},
				}, time.Time{}, false),
			},
			exp: &Data{
				Receiver: "webhook",
				Status:   "firing",
				Alerts: Alerts{
					{
						Status:      "firing",
						Labels:      KV{"severity": "warning", "job": "foo"},
						Annotations: KV{"description": "something happened", "runbook": "foo"},
						StartsAt:    startTime,
						Fingerprint: "9266ef3da838ad95",
					},
					{
						Status:      "resolved",
						Labels:      KV{"severity": "critical", "job": "bar"},
						Annotations: KV{"description": "something else happened", "runbook": "bar"},
						StartsAt:    startTime,
						EndsAt:      endTime,
						Fingerprint: "c7e68cb08e3e67f9",
					},
				},
				NotificationReason: "first notification",
				GroupLabels:        KV{},
				CommonLabels:       KV{},
				CommonAnnotations:  KV{},
				ExternalURL:        u.String(),
			},
		},
		{
			// test that route labels are passed through
			groupLabels: model.LabelSet{
				"label_a": "a",
				"label_b": "b",
			},
			routeLabels: model.LabelSet{
				"rlabel_a":     "rvalue a",
				"rlabel_plain": "plain {}",
			},
			exp: &Data{
				Status:             "resolved",
				Alerts:             Alerts{},
				NotificationReason: "first notification",
				GroupLabels: KV{
					"label_a": "a",
					"label_b": "b",
				},
				RouteLabels: KV{
					"rlabel_a":     "rvalue a",
					"rlabel_plain": "plain {}",
				},
				CommonLabels:      KV{},
				CommonAnnotations: KV{},
				ExternalURL:       u.String(),
			},
		},
	} {
		t.Run("", func(t *testing.T) {
			got := tmpl.Data(tc.receiver, tc.groupLabels, tc.routeLabels, "first notification", tc.alerts...)
			if tc.exp.RouteLabels == nil {
				tc.exp.RouteLabels = KV{}
			}
			require.Equal(t, tc.exp, got)
		})
	}
}

func TestTemplateExpansion(t *testing.T) {
	tmpl, err := FromGlobs([]string{})
	require.NoError(t, err)

	for _, tc := range []struct {
		title string
		in    string
		data  any
		html  bool

		exp  string
		fail bool
	}{
		{
			title: "Template without action",
			in:    `abc`,
			exp:   "abc",
		},
		{
			title: "Template with simple action",
			in:    `{{ "abc" }}`,
			exp:   "abc",
		},
		{
			title: "Template with invalid syntax",
			in:    `{{ `,
			fail:  true,
		},
		{
			title: "Template using toUpper",
			in:    `{{ "abc" | toUpper }}`,
			exp:   "ABC",
		},
		{
			title: "Template using toLower",
			in:    `{{ "ABC" | toLower }}`,
			exp:   "abc",
		},
		{
			title: "Template using title",
			in:    `{{ "abc" | title }}`,
			exp:   "Abc",
		},
		{
			title: "Template using TrimSpace",
			in:    `{{ " a b c " | trimSpace }}`,
			exp:   "a b c",
		},
		{
			title: "Template using positive match",
			in:    `{{ if match "^a" "abc"}}abc{{ end }}`,
			exp:   "abc",
		},
		{
			title: "Template using negative match",
			in:    `{{ if match "abcd" "abc" }}abc{{ end }}`,
			exp:   "",
		},
		{
			title: "Template using join",
			in:    `{{ . | join "," }}`,
			data:  []string{"a", "b", "c"},
			exp:   "a,b,c",
		},
		{
			title: "Template using join with list",
			in:    `{{ list "a" "b" "c" | join "," }}`,
			exp:   "a,b,c",
		},
		{
			title: "Template using join with mixed types",
			in:    `{{ list 1 true "x" | join "," }}`,
			exp:   "1,true,x",
		},
		{
			title: "Text template without HTML escaping",
			in:    `{{ "<b>" }}`,
			exp:   "<b>",
		},
		{
			title: "HTML template with escaping",
			in:    `{{ "<b>" }}`,
			html:  true,
			exp:   "&lt;b&gt;",
		},
		{
			title: "HTML template using safeHTML",
			in:    `{{ "<b>" | safeHtml }}`,
			html:  true,
			exp:   "<b>",
		},
		{
			title: "URL template with escaping",
			in:    `<a href="/search?{{ "q=test%20foo" }}"></a>`,
			html:  true,
			exp:   `<a href="/search?q%3dtest%2520foo"></a>`,
		},
		{
			title: "URL template using safeUrl",
			in:    `<a href="/search?{{ "q=test%20foo" | safeUrl }}"></a>`,
			html:  true,
			exp:   `<a href="/search?q=test%20foo"></a>`,
		},
		{
			title: "Template using reReplaceAll",
			in:    `{{ reReplaceAll "ab" "AB" "abcdabcda"}}`,
			exp:   "ABcdABcda",
		},
		{
			title: "Template using urlUnescape",
			in:    `{{ "search?q=test%20foo" | urlUnescape }}`,
			exp:   "search?q=test foo",
		},
		{
			title: "Template using stringSlice",
			in:    `{{ with .GroupLabels }}{{ with .Remove (stringSlice "key1" "key3") }}{{ .SortedPairs.Values }}{{ end }}{{ end }}`,
			data: Data{
				GroupLabels: KV{
					"key1": "key1",
					"key2": "key2",
					"key3": "key3",
					"key4": "key4",
				},
			},
			exp: "[key2 key4]",
		},
		{
			title: "Template using toJson with string",
			in:    `{{ "test" | toJson }}`,
			exp:   `"test"`,
		},
		{
			title: "Template using toJson with number",
			in:    `{{ 42 | toJson }}`,
			exp:   `42`,
		},
		{
			title: "Template using toJson with boolean",
			in:    `{{ true | toJson }}`,
			exp:   `true`,
		},
		{
			title: "Template using toJson with map",
			in:    `{{ . | toJson }}`,
			data:  map[string]any{"key": "value", "number": 123},
			exp:   `{"key":"value","number":123}`,
		},
		{
			title: "Template using toJson with slice",
			in:    `{{ . | toJson }}`,
			data:  []string{"a", "b", "c"},
			exp:   `["a","b","c"]`,
		},
		{
			title: "Template using toJson with KV",
			in:    `{{ .CommonLabels | toJson }}`,
			data: Data{
				CommonLabels: KV{"severity": "critical", "job": "foo"},
			},
			exp: `{"job":"foo","severity":"critical"}`,
		},
		{
			title: "Template using toJson with Alerts",
			in:    `{{ .Alerts | toJson }}`,
			data: Data{
				Alerts: Alerts{
					{
						Status: "firing",
						Labels: KV{"alertname": "test"},
					},
				},
			},
			exp: `[{"status":"firing","labels":{"alertname":"test"},"annotations":null,"startsAt":"0001-01-01T00:00:00.000Z","endsAt":"0001-01-01T00:00:00.000Z","generatorURL":"","fingerprint":""}]`,
		},
		{
			title: "Template using toJson with Alerts.Firing()",
			in:    `{{ .Alerts.Firing | toJson }}`,
			data: Data{
				Alerts: Alerts{
					{Status: "firing"},
					{Status: "resolved"},
				},
			},
			exp: `[{"status":"firing","labels":null,"annotations":null,"startsAt":"0001-01-01T00:00:00.000Z","endsAt":"0001-01-01T00:00:00.000Z","generatorURL":"","fingerprint":""}]`,
		},
		{
			title: "Template using base64encode",
			in:    `{{ "test" | base64encode }}`,
			exp:   "dGVzdA==",
		},
		{
			title: "Template using base64encode produces a URL-safe alphabet",
			in:    `{{ "flush>>" | base64encode }}`,
			exp:   "Zmx1c2g-Pg==",
		},
		{
			title: "Template using base64decode",
			in:    `{{ "dGVzdA==" | base64decode }}`,
			exp:   "test",
		},
		{
			title: "Template using base64decode with invalid input",
			in:    `{{ "not-valid-base64!" | base64decode }}`,
			fail:  true,
		},
		{
			title: "Template creates empty dict when using dict on nil",
			in:    `{{- $test := dict -}}{{ $test }}`,
			exp:   "map[]",
		},
		{
			title: "Template creates dict with args",
			in:    `{{- $test := dict "a" 1 "b" 2 "c" 3 -}}{{ $test }}`,
			exp:   "map[a:1 b:2 c:3]",
		},
		{
			title: "Template using dict with odd number of arguments",
			in:    `{{ dict "a" }}`,
			fail:  true,
		},
		{
			title: "Template using dict with non-string key",
			in:    `{{ dict 1 "value" }}`,
			fail:  true,
		},
		{
			title: "Template creates empty list when using list on nil",
			in:    `{{- $test := list -}}{{ $test }}`,
			exp:   "[]",
		},
		{
			title: "Template creates list with args",
			in:    `{{- $test := list "a" "b" "c" -}}{{ $test }}`,
			exp:   "[a b c]",
		},
		{
			title: "Template appends to list",
			in:    `{{- $test := list "a" "b" -}}{{ $test = append $test "c" "d" -}}{{ $test }}`,
			exp:   "[a b c d]",
		},
		{
			title: "Compose json array using list and append",
			data: Data{
				Alerts: Alerts{
					{Status: "firing"},
					{Status: "resolved"},
				},
			},
			in:  `{{- $newList := list -}}{{ range .Alerts }}{{ $m := dict "status" .Status "labels" .Labels }}{{ $newList = append $newList $m }}{{ end }}{{ toJson $newList }}`,
			exp: `[{"labels":null,"status":"firing"},{"labels":null,"status":"resolved"}]`,
		},
		{
			title: "Template using routeLabels",
			in:    `Simple: {{ routeLabels "rl1" }} - Templated: {{ routeLabels "rl2" }} - Recursive: {{ routeLabels "rl3" }}`,
			data: Data{
				GroupLabels: KV{
					"key1": "key1",
					"key2": "key2",
					"key3": "key3",
					"key4": "key4",
				},
				RouteLabels: KV{
					"rl1": "rl1",
					"rl2": `{{ .GroupLabels.key1 }}`,
					"rl3": `{{ routeLabels "rl2" }} recursive`,
				},
			},
			exp: "Simple: rl1 - Templated: key1 - Recursive: key1 recursive",
		},
		{
			title: "routeLabels unknown name renders empty",
			in:    `[{{ routeLabels "nope" }}]`,
			data: Data{
				RouteLabels: KV{"rl1": "rl1"},
			},
			exp: "[]",
		},
		{
			title: "routeLabels direct cycle is detected, not a stack overflow",
			in:    `{{ routeLabels "rl1" }}`,
			data: Data{
				RouteLabels: KV{
					"rl1": `{{ routeLabels "rl2" }}`,
					"rl2": `{{ routeLabels "rl1" }}`,
				},
			},
			fail: true,
		},
		{
			title: "routeLabels self cycle is detected",
			in:    `{{ routeLabels "rl1" }}`,
			data: Data{
				RouteLabels: KV{
					"rl1": `{{ routeLabels "rl1" }}`,
				},
			},
			fail: true,
		},
		{
			title: "routeLabels diamond reference renders once per branch",
			in:    `{{ routeLabels "top" }}`,
			data: Data{
				GroupLabels: KV{"x": "v"},
				RouteLabels: KV{
					"top":  `{{ routeLabels "a" }}-{{ routeLabels "b" }}`,
					"a":    `{{ routeLabels "leaf" }}`,
					"b":    `{{ routeLabels "leaf" }}`,
					"leaf": `{{ .GroupLabels.x }}`,
				},
			},
			exp: "v-v",
		},
		{
			title: "Template StartsAt and EndsAt time formatting",
			in:    `{{ range .Alerts }}{{ .StartsAt }} - {{ .EndsAt }}{{ end }}`,
			data: Data{
				Alerts: Alerts{
					Alert{
						StartsAt: time.Date(2023, 11, 14, 15, 49, 0, 0, time.UTC),
						EndsAt:   time.Date(2023, 11, 14, 18, 22, 36, 2000000, time.UTC),
					},
				},
			},
			exp: "2023-11-14 15:49:00 +0000 UTC - 2023-11-14 18:22:36.002 +0000 UTC",
		},
		{
			title: "Template using time functions with StartsAt and EndsAt",
			in:    `{{ range .Alerts }}{{ .StartsAt | date "2006-01-02" }} {{ .EndsAt.Sub .StartsAt }}{{ end }}`,
			data: Data{
				Alerts: Alerts{
					Alert{
						StartsAt: time.Date(2023, 11, 14, 15, 49, 0, 0, time.UTC),
						EndsAt:   time.Date(2023, 11, 14, 15, 50, 0, 0, time.UTC),
					},
				},
			},
			exp: "2023-11-14 1m0s",
		},
	} {
		t.Run(tc.title, func(t *testing.T) {
			f := tmpl.ExecuteTextString
			if tc.html {
				f = tmpl.ExecuteHTMLString
			}
			got, err := f(tc.in, tc.data)
			if tc.fail {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.exp, got)
		})
	}
}

// TestRouteLabelsRenderedNotReExecuted checks that already-rendered route labels
// (the notification path) are returned verbatim, so a rendered value containing
// template metacharacters like {{ $value }} is not executed a second time.
func TestRouteLabelsRenderedNotReExecuted(t *testing.T) {
	tmpl, err := New()
	require.NoError(t, err)

	data := Data{
		RouteLabels: KV{
			// An already-rendered value containing template metacharacters.
			"desc": `disk usage is {{ $value | humanize }}`,
		},
	}
	MarkRouteLabelsRendered(&data)

	got, err := tmpl.ExecuteTextString(`[{{ routeLabels "desc" }}]`, data)
	require.NoError(t, err)
	require.Equal(t, `[disk usage is {{ $value | humanize }}]`, got)
}

// TestRouteLabelsUnrenderedExecuted checks the dispatch-time default:
// not-yet-rendered route label values are executed as templates.
func TestRouteLabelsUnrenderedExecuted(t *testing.T) {
	tmpl, err := New()
	require.NoError(t, err)

	data := Data{
		GroupLabels: KV{"x": "v"},
		RouteLabels: KV{"desc": `{{ .GroupLabels.x }}`},
	}

	got, err := tmpl.ExecuteTextString(`[{{ routeLabels "desc" }}]`, data)
	require.NoError(t, err)
	require.Equal(t, `[v]`, got)
}

// TestRouteLabelRendererSharesResolver checks that rendering a group's route
// labels through a single RouteLabelRenderer renders each label — and any label
// it cross-references — at most once, rather than re-rendering per label.
func TestRouteLabelRendererSharesResolver(t *testing.T) {
	var leafRenders int
	countLeaf := func() string {
		leafRenders++
		return "leaf"
	}
	tmpl, err := New(func(text *tmpltext.Template, html *tmplhtml.Template) {
		text.Funcs(tmpltext.FuncMap{"countLeaf": countLeaf})
		html.Funcs(tmplhtml.FuncMap{"countLeaf": countLeaf})
	})
	require.NoError(t, err)

	// a and b both reference leaf; leaf calls the counter once when rendered.
	data := &Data{
		RouteLabels: KV{
			"a":    `{{ routeLabels "leaf" }}`,
			"b":    `{{ routeLabels "leaf" }}`,
			"leaf": `{{ countLeaf }}`,
		},
	}

	render := tmpl.RouteLabelRenderer(data)
	out := map[string]string{}
	for name := range data.RouteLabels {
		v, err := render(name)
		require.NoError(t, err)
		out[name] = v
	}

	require.Equal(t, map[string]string{"a": "leaf", "b": "leaf", "leaf": "leaf"}, out)
	require.Equal(t, 1, leafRenders, "leaf should be rendered exactly once across all labels")
}

func TestTemplateExpansionWithOptions(t *testing.T) {
	testOptionWithAdditionalFuncs := func(funcs FuncMap) Option {
		return func(text *tmpltext.Template, html *tmplhtml.Template) {
			text.Funcs(tmpltext.FuncMap(funcs))
			html.Funcs(tmplhtml.FuncMap(funcs))
		}
	}
	for _, tc := range []struct {
		options []Option
		title   string
		in      string
		data    any
		html    bool

		exp  string
		fail bool
	}{
		{
			title:   "Test custom function",
			options: []Option{testOptionWithAdditionalFuncs(FuncMap{"printFoo": func() string { return "foo" }})},
			in:      `{{ printFoo }}`,
			exp:     "foo",
		},
		{
			title:   "Test Default function with additional function added",
			options: []Option{testOptionWithAdditionalFuncs(FuncMap{"printFoo": func() string { return "foo" }})},
			in:      `{{ toUpper "test" }}`,
			exp:     "TEST",
		},
		{
			title:   "Test custom function is overridden by the DefaultFuncs",
			options: []Option{testOptionWithAdditionalFuncs(FuncMap{"toUpper": func(s string) string { return "foo" }})},
			in:      `{{ toUpper "test" }}`,
			exp:     "TEST",
		},
		{
			title: "Test later Option overrides the previous",
			options: []Option{
				testOptionWithAdditionalFuncs(FuncMap{"printFoo": func() string { return "foo" }}),
				testOptionWithAdditionalFuncs(FuncMap{"printFoo": func() string { return "bar" }}),
			},
			in:  `{{ printFoo }}`,
			exp: "bar",
		},
	} {
		t.Run(tc.title, func(t *testing.T) {
			tmpl, err := FromGlobs([]string{}, tc.options...)
			require.NoError(t, err)
			f := tmpl.ExecuteTextString
			if tc.html {
				f = tmpl.ExecuteHTMLString
			}
			got, err := f(tc.in, tc.data)
			if tc.fail {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tc.exp, got)
		})
	}
}

// This test asserts that template functions are thread-safe.
func TestTemplateFuncs(t *testing.T) {
	tmpl, err := FromGlobs([]string{})
	require.NoError(t, err)

	for _, tc := range []struct {
		title  string
		in     string
		data   any
		exp    string
		expErr string
	}{{
		title: "Template using toUpper",
		in:    `{{ "abc" | toUpper }}`,
		exp:   "ABC",
	}, {
		title: "Template using toLower",
		in:    `{{ "ABC" | toLower }}`,
		exp:   "abc",
	}, {
		title: "Template using title",
		in:    `{{ "abc" | title }}`,
		exp:   "Abc",
	}, {
		title: "Template using trimSpace",
		in:    `{{ " abc " | trimSpace }}`,
		exp:   "abc",
	}, {
		title: "Template using join",
		in:    `{{ . | join "," }}`,
		data:  []string{"abc", "def"},
		exp:   "abc,def",
	}, {
		title: "Template using join with list",
		in:    `{{ list "abc" "def" | join "," }}`,
		exp:   "abc,def",
	}, {
		title:  "Template using join with unsupported type",
		in:     `{{ "" | join ","}}`,
		expErr: "template: :1:8: executing \"\" at <join \",\">: error calling join: join expects a slice or array, got string",
	}, {
		title: "Template using join with invalid value",
		data:  nil,
		in:    `{{ . | join ","}}`,
		exp:   "",
	}, {
		title: "Template using match",
		in:    `{{ match "[a-z]+" "abc" }}`,
		exp:   "true",
	}, {
		title: "Template using reReplaceAll",
		in:    `{{ reReplaceAll "ab" "AB" "abc" }}`,
		exp:   "ABc",
	}, {
		title: "Template using date",
		in:    `{{ . | date "2006-01-02" }}`,
		data:  time.Date(2024, 1, 1, 8, 15, 30, 0, time.UTC),
		exp:   "2024-01-01",
	}, {
		title: "Template using tz",
		in:    `{{ . | tz "Europe/Paris" }}`,
		data:  time.Date(2024, 1, 1, 8, 15, 30, 0, time.UTC),
		exp:   "2024-01-01 09:15:30 +0100 CET",
	}, {
		title:  "Template using invalid tz",
		in:     `{{ . | tz "Invalid/Timezone" }}`,
		data:   time.Date(2024, 1, 1, 8, 15, 30, 0, time.UTC),
		expErr: "template: :1:7: executing \"\" at <tz \"Invalid/Timezone\">: error calling tz: unknown time zone Invalid/Timezone",
	}, {
		title: "Template using HumanizeDuration - seconds - float64",
		in:    "{{ range . }}{{ humanizeDuration . }}:{{ end }}",
		data:  []float64{0, 1, 60, 3600, 86400, 86400 + 3600, -(86400*2 + 3600*3 + 60*4 + 5), 899.99},
		exp:   "0s:1s:1m 0s:1h 0m 0s:1d 0h 0m 0s:1d 1h 0m 0s:-2d 3h 4m 5s:14m 59s:",
	}, {
		title: "Template using HumanizeDuration - seconds - string.",
		in:    "{{ range . }}{{ humanizeDuration . }}:{{ end }}",
		data:  []string{"0", "1", "60", "3600", "86400"},
		exp:   "0s:1s:1m 0s:1h 0m 0s:1d 0h 0m 0s:",
	}, {
		title: "Template using HumanizeDuration - subsecond and fractional seconds - float64.",
		in:    "{{ range . }}{{ humanizeDuration . }}:{{ end }}",
		data:  []float64{.1, .0001, .12345, 60.1, 60.5, 1.2345, 12.345},
		exp:   "100ms:100us:123.5ms:1m 0s:1m 0s:1.234s:12.35s:",
	}, {
		title: "Template using HumanizeDuration - subsecond and fractional seconds - string.",
		in:    "{{ range . }}{{ humanizeDuration . }}:{{ end }}",
		data:  []string{".1", ".0001", ".12345", "60.1", "60.5", "1.2345", "12.345"},
		exp:   "100ms:100us:123.5ms:1m 0s:1m 0s:1.234s:12.35s:",
	}, {
		title:  "Template using HumanizeDuration - string with error.",
		in:     `{{ humanizeDuration "one" }}`,
		expErr: "template: :1:3: executing \"\" at <humanizeDuration \"one\">: error calling humanizeDuration: strconv.ParseFloat: parsing \"one\": invalid syntax",
	}, {
		title: "Template using HumanizeDuration - int.",
		in:    "{{ range . }}{{ humanizeDuration . }}:{{ end }}",
		data:  []int{0, -1, 1, 1234567},
		exp:   "0s:-1s:1s:14d 6h 56m 7s:",
	}, {
		title: "Template using HumanizeDuration - uint.",
		in:    "{{ range . }}{{ humanizeDuration . }}:{{ end }}",
		data:  []uint{0, 1, 1234567},
		exp:   "0s:1s:14d 6h 56m 7s:",
	}, {
		title: "Template using since",
		in:    "{{ . | since | humanizeDuration }}",
		data:  time.Now().Add(-1 * time.Hour),
		exp:   "1h 0m 0s",
	}, {
		title: "Template using toJson with string",
		in:    `{{ "hello" | toJson }}`,
		exp:   `"hello"`,
	}, {
		title: "Template using toJson with map",
		in:    `{{ . | toJson }}`,
		data:  map[string]string{"key": "value"},
		exp:   `{"key":"value"}`,
	}, {
		title: "Template using toJson with Alerts.Firing()",
		in:    `{{ .Alerts.Firing | toJson }}`,
		data: Data{
			Alerts: Alerts{
				{Status: "firing", Labels: KV{"alertname": "test"}},
				{Status: "resolved"},
			},
		},
		exp: `[{"status":"firing","labels":{"alertname":"test"},"annotations":null,"startsAt":"0001-01-01T00:00:00.000Z","endsAt":"0001-01-01T00:00:00.000Z","generatorURL":"","fingerprint":""}]`,
	}, {
		title: "Template using toDate with valid input",
		in:    `{{ toDate "2006-01-02" "2024-03-15" | date "02 Jan 2006" }}`,
		exp:   "15 Mar 2024",
	}, {
		title: "Template using toDate with invalid input returns zero time",
		in:    `{{ toDate "2006-01-02" "not-a-date" | date "2006" }}`,
		exp:   "0001",
	}, {
		title: "Template using mustToDate with valid input",
		in:    `{{ mustToDate "2006-01-02" "2024-03-15" | date "02 Jan 2006" }}`,
		exp:   "15 Mar 2024",
	}, {
		title:  "Template using mustToDate with invalid input returns error",
		in:     `{{ mustToDate "2006-01-02" "not-a-date" }}`,
		expErr: `template: :1:3: executing "" at <mustToDate "2006-01-02" "not-a-date">: error calling mustToDate: parsing time "not-a-date" as "2006-01-02": cannot parse "not-a-date" as "2006"`,
	}, {
		title: "Template using addDuration with valid input",
		in:    `{{ addDuration "90m" . }}`,
		data:  time.Unix(0, 0).UTC(),
		exp:   "5400000",
	}, {
		title: "Template using addDuration with pipeline",
		in:    `{{ . | addDuration "90m" }}`,
		data:  time.Unix(0, 0).UTC(),
		exp:   "5400000",
	}, {
		title:  "Template using addDuration with invalid input returns error",
		in:     `{{ addDuration "not-a-duration" . }}`,
		data:   time.Unix(0, 0).UTC(),
		expErr: `template: :1:3: executing "" at <addDuration "not-a-duration" .>: error calling addDuration: time: invalid duration "not-a-duration"`,
	}} {
		t.Run(tc.title, func(t *testing.T) {
			wg := sync.WaitGroup{}
			for range 10 {
				wg.Go(func() {
					got, err := tmpl.ExecuteTextString(tc.in, tc.data)
					if tc.expErr == "" {
						require.NoError(t, err)
						require.Equal(t, tc.exp, got)
					} else {
						require.EqualError(t, err, tc.expErr)
						require.Empty(t, got)
					}
				})
			}
			wg.Wait()
		})
	}
}

func TestTemplateNow(t *testing.T) {
	tmpl, err := FromGlobs([]string{})
	require.NoError(t, err)

	const (
		layout   = "2006-01-02T15:04:05-0700"
		tmplExpr = `{{ now | date "2006-01-02T15:04:05-0700" }}`
		window   = 3 * time.Second
	)

	wg := sync.WaitGroup{}
	for range 10 {
		wg.Go(func() {
			before := time.Now()
			got, err := tmpl.ExecuteTextString(tmplExpr, nil)
			require.NoError(t, err)

			parsed, parseErr := time.Parse(layout, got)
			require.NoError(t, parseErr)

			// The rendered value is second-precision; allow up to 1s behind
			// the captured start time, plus a forward execution window.
			lowerBound := before.Add(-1 * time.Second)
			upperBound := before.Add(window)
			require.False(t, parsed.Before(lowerBound), "parsed now %v is before lower bound %v", parsed, lowerBound)
			require.False(t, parsed.After(upperBound), "parsed now %v is after upper bound %v", parsed, upperBound)
		})
	}
	wg.Wait()
}

func TestDeepCopyWithTemplate(t *testing.T) {
	identity := TemplateFunc(func(s string) (string, error) { return s, nil })
	withSuffix := TemplateFunc(func(s string) (string, error) { return s + "-templated", nil })

	for _, tc := range []struct {
		title   string
		input   any
		fn      TemplateFunc
		want    any
		wantErr string
	}{
		{
			title: "string keeps templated value",
			input: "hello",
			fn:    withSuffix,
			want:  "hello-templated",
		},
		{
			title: "quoted numeric string stays string",
			input: "hello",
			fn: TemplateFunc(func(string) (string, error) {
				return "\"123\"", nil
			}),
			want: "123",
		},
		{
			title: "plain string containing YAML comment syntax stays unchanged",
			input: "issue # 1234",
			fn:    identity,
			want:  "issue # 1234",
		},
		{
			title: "numeric value is rendered as integer",
			input: "hello",
			fn: TemplateFunc(func(string) (string, error) {
				return "1234", nil
			}),
			want: 1234,
		},
		{
			title: "quoted numeric string stays string in nested map",
			input: map[string]any{
				"customfield_11209": map[string]any{
					"id": "TOKEN",
				},
			},
			fn: TemplateFunc(func(s string) (string, error) {
				if s == "TOKEN" {
					return "\"15129\"", nil
				}
				return s, nil
			}),
			want: map[string]any{
				"customfield_11209": map[string]any{
					"id": "15129",
				},
			},
		},
		{
			title: "string parsed as YAML map",
			input: "foo: bar",
			fn:    identity,
			want:  map[string]any{"foo": "bar"},
		},
		{
			title: "slice templating applied recursively",
			input: []any{"foo", 42},
			fn:    withSuffix,
			want:  []any{"foo-templated", 42},
		},
		{
			title: "map converts keys and drops non-string",
			input: map[any]any{
				"foo":    "bar",
				42:       "ignore",
				"nested": []any{"baz"},
			},
			fn: withSuffix,
			want: map[string]any{
				"foo-templated":    "bar-templated",
				"nested-templated": []any{"baz-templated"},
			},
		},
		{
			title: "non string value returned as-is",
			input: 123,
			fn:    identity,
			want:  123,
		},
		{
			title: "nil input",
			input: nil,
			fn:    identity,
			want:  nil,
		},
		{
			// Regression test for #5302: a rendered JSON document must be taken
			// as-is. String leaves that look like YAML (e.g. ending with a colon)
			// must not be reinterpreted into maps/scalars.
			title: "rendered JSON keeps string leaves verbatim",
			input: `[{"alertname":"test1","id":"value1:"}]`,
			fn:    identity,
			want: []any{
				map[string]any{"alertname": "test1", "id": "value1:"},
			},
		},
		{
			title: "rendered JSON keeps YAML-like scalar strings as strings",
			input: `{"num":"123","truthy":"true","empty":"null","when":"2026-01-01"}`,
			fn:    identity,
			want: map[string]any{
				"num":    "123",
				"truthy": "true",
				"empty":  "null",
				"when":   "2026-01-01",
			},
		},
		{
			title: "rendered JSON preserves real scalar types",
			input: `{"num":123,"truthy":true,"empty":null}`,
			fn:    identity,
			want: map[string]any{
				"num":    123,
				"truthy": true,
				"empty":  nil,
			},
		},
	} {
		t.Run(tc.title, func(t *testing.T) {
			got, err := DeepCopyWithTemplate(tc.input, tc.fn)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

func BenchmarkTemplateData(b *testing.B) {
	u, _ := url.Parse("http://example.com/")
	tmpl := &Template{ExternalURL: u}

	now := time.Now()
	alerts := make([]*alert.Alert, 50)
	for i := range alerts {
		alerts[i] = alert.New(model.Alert{
			Labels:      model.LabelSet{"alertname": "test", "job": "bench"},
			Annotations: model.LabelSet{"summary": "test alert"},
			StartsAt:    now,
			EndsAt:      now.Add(time.Hour),
		}, time.Time{}, false)
	}
	groupLabels := model.LabelSet{"alertname": "test"}

	b.ResetTimer()
	for b.Loop() {
		tmpl.Data("receiver", groupLabels, nil, "firing", alerts...)
	}
}

func BenchmarkTypesAlerts(b *testing.B) {
	now := time.Now()
	alerts := make([]*alert.Alert, 50)
	for i := range alerts {
		alerts[i] = alert.New(model.Alert{
			Labels:      model.LabelSet{"alertname": "test", "job": "bench"},
			Annotations: model.LabelSet{"summary": "test alert"},
			StartsAt:    now,
			EndsAt:      now.Add(time.Hour),
		}, time.Time{}, false)
	}

	b.Run("SingleCall", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			typed := alert.Alerts(alerts...)
			_ = typed.Status()
			for range typed {
			}
		}
	})

	b.Run("DuplicateCall", func(b *testing.B) {
		for i := 0; i < b.N; i++ {
			_ = alert.Alerts(alerts...).Status()
			for range alert.Alerts(alerts...) {
			}
		}
	})
}

func TestTemplateDataJSONFormat(t *testing.T) {
	t.Parallel()

	data := Data{
		Receiver: "some-receiver",
		Status:   "resolved",
		Alerts: Alerts{
			Alert{
				Status:       "resolved",
				Labels:       KV{"testAlertLabel": "testAlertLabelValue"},
				Annotations:  KV{"testAlertAnnotation": "testAlertAnnotationValue"},
				StartsAt:     time.Date(2023, 11, 14, 15, 49, 0, 0, time.UTC),
				EndsAt:       time.Date(2023, 11, 14, 18, 22, 36, 2000000, time.UTC),
				GeneratorURL: "localhost:9090",
				Fingerprint:  "someFingerprint",
			},
		},
		GroupLabels:       KV{"testGroupLabel": "testGroupLabelValue"},
		CommonLabels:      KV{"testCommonLabel": "testCommonLabelValue"},
		CommonAnnotations: KV{"testCommonAnnotation": "testCommonAnnotationValue"},
		ExternalURL:       "localhost:9090",
	}

	jsonBytes, err := json.Marshal(data)

	require.NoError(t, err)
	require.JSONEq(
		t,
		`{
			"receiver":"some-receiver",
			"status":"resolved",
			"alerts":[
				{
					"status":"resolved",
					"labels":{"testAlertLabel":"testAlertLabelValue"},
					"annotations":{"testAlertAnnotation":"testAlertAnnotationValue"},
					"startsAt":"2023-11-14T15:49:00.000Z",
					"endsAt":"2023-11-14T18:22:36.002Z",
					"generatorURL":"localhost:9090",
					"fingerprint":"someFingerprint"
				}
			],
			"groupLabels":{"testGroupLabel":"testGroupLabelValue"},
			"commonLabels":{"testCommonLabel":"testCommonLabelValue"},
			"commonAnnotations":{"testCommonAnnotation":"testCommonAnnotationValue"},
			"externalURL":"localhost:9090",
			"notification_reason":"",
			"routeLabels":null
		}`,
		string(jsonBytes),
	)
}

func TestAlertMarshalJSONTime(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		title string
		in    time.Time
		exp   string
	}{
		{
			title: "zero fraction is kept",
			in:    time.Date(2023, 11, 14, 15, 49, 0, 0, time.UTC),
			exp:   "2023-11-14T15:49:00.000Z",
		},
		{
			title: "milliseconds are padded",
			in:    time.Date(2023, 11, 14, 15, 49, 0, 20000000, time.UTC),
			exp:   "2023-11-14T15:49:00.020Z",
		},
		{
			title: "sub-millisecond precision is truncated",
			in:    time.Date(2023, 11, 14, 15, 49, 0, 123987654, time.UTC),
			exp:   "2023-11-14T15:49:00.123Z",
		},
		{
			title: "zone offset is kept",
			in:    time.Date(2023, 11, 14, 15, 49, 0, 0, time.FixedZone("", 3600)),
			exp:   "2023-11-14T15:49:00.000+01:00",
		},
	} {
		t.Run(tc.title, func(t *testing.T) {
			t.Parallel()

			b, err := json.Marshal(Alert{StartsAt: tc.in})
			require.NoError(t, err)
			var got map[string]any
			require.NoError(t, json.Unmarshal(b, &got))
			require.Equal(t, tc.exp, got["startsAt"])
		})
	}
}

func TestAlertMarshalJSONKeepsAllFields(t *testing.T) {
	t.Parallel()

	b, err := json.Marshal(Alert{})
	require.NoError(t, err)
	var got map[string]any
	require.NoError(t, json.Unmarshal(b, &got))

	typ := reflect.TypeFor[Alert]()
	require.Len(t, got, typ.NumField())
	for f := range typ.Fields() {
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		require.Contains(t, got, name)
	}
}
