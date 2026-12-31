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

package template

import (
	"bytes"
	"embed"
	"encoding/base64"
	"encoding/json"
	"fmt"
	tmplhtml "html/template"
	"io"
	"net/url"
	"path/filepath"
	"reflect"
	"regexp"
	"sort"
	"strings"
	tmpltext "text/template"
	"time"

	"github.com/go-openapi/strfmt"
	commonTemplates "github.com/prometheus/common/helpers/templates"
	"github.com/prometheus/common/model"
	"go.yaml.in/yaml/v2"
	"golang.org/x/text/cases"
	"golang.org/x/text/language"

	"github.com/prometheus/alertmanager/alert"
)

//go:embed default.tmpl email.tmpl
var asset embed.FS

// Template bundles a text and a html template instance.
type Template struct {
	text *tmpltext.Template
	html *tmplhtml.Template

	ExternalURL *url.URL
}

// Option is generic modifier of the text and html templates used by a Template.
type Option func(text *tmpltext.Template, html *tmplhtml.Template)

// New returns a new Template with the DefaultFuncs added. The DefaultFuncs
// have precedence over any added custom functions. Options allow customization
// of the text and html templates in given order.
func New(options ...Option) (*Template, error) {
	t := &Template{
		text: tmpltext.New("").Option("missingkey=zero"),
		html: tmplhtml.New("").Option("missingkey=zero"),
	}

	for _, o := range options {
		o(t.text, t.html)
	}

	t.text.Funcs(tmpltext.FuncMap(DefaultFuncs))
	t.html.Funcs(tmplhtml.FuncMap(DefaultFuncs))

	return t, nil
}

// FromGlobs calls ParseGlob on all path globs provided and returns the
// resulting Template.
func FromGlobs(paths []string, options ...Option) (*Template, error) {
	t, err := New(options...)
	if err != nil {
		return nil, err
	}

	defaultTemplates := []string{"default.tmpl", "email.tmpl"}

	for _, file := range defaultTemplates {
		f, err := asset.Open(file)
		if err != nil {
			return nil, err
		}
		if err := t.Parse(f); err != nil {
			f.Close()
			return nil, err
		}
		f.Close()
	}

	for _, tp := range paths {
		if err := t.FromGlob(tp); err != nil {
			return nil, err
		}
	}
	return t, nil
}

// Parse parses the given text into the template.
func (t *Template) Parse(r io.Reader) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if t.text, err = t.text.Parse(string(b)); err != nil {
		return err
	}
	if t.html, err = t.html.Parse(string(b)); err != nil {
		return err
	}
	return nil
}

// FromGlob calls ParseGlob on given path glob provided and parses into the
// template.
func (t *Template) FromGlob(path string) error {
	// ParseGlob in the template packages errors if not at least one file is
	// matched. We want to allow empty matches that may be populated later on.
	p, err := filepath.Glob(path)
	if err != nil {
		return err
	}
	if len(p) > 0 {
		if t.text, err = t.text.ParseGlob(path); err != nil {
			return err
		}
		if t.html, err = t.html.ParseGlob(path); err != nil {
			return err
		}
	}
	return nil
}

// routeLabelsOf extracts the route labels from template data, which may be
// passed either by value or by pointer, along with whether those values are
// already rendered (and so must be returned verbatim rather than executed).
func routeLabelsOf(data any) (labels KV, rendered bool) {
	switch d := data.(type) {
	case *Data:
		return d.RouteLabels, d.routeLabelsRendered
	case Data:
		return d.RouteLabels, d.routeLabelsRendered
	default:
		return nil, false
	}
}

// routeLabelResolver backs the routeLabels template function for a single
// top-level render. A route label value may itself be a template that
// references group labels, other route labels, etc., so resolving one can
// recurse. The resolver renders each label at most once (memo) and tracks which
// labels are currently being rendered (inProgress) so that a cyclic reference
// returns a descriptive error instead of recursing until the goroutine stack
// overflows (which is a fatal, unrecoverable runtime error in Go).
type routeLabelResolver struct {
	raw        KV   // raw (possibly templated) label values
	rendered   bool // if true, raw values are already rendered; return verbatim
	data       any  // data to render label values against
	exec       func(text string, data any, r *routeLabelResolver) (string, error)
	memo       map[string]string
	inProgress map[string]struct{}
	stack      []string // labels currently being rendered, for the cycle error
}

func newRouteLabelResolver(data any, exec func(string, any, *routeLabelResolver) (string, error)) *routeLabelResolver {
	// memo and inProgress are allocated lazily on the first resolve() call, so a
	// template that never references routeLabels (the common case) pays nothing.
	labels, rendered := routeLabelsOf(data)
	return &routeLabelResolver{
		raw:      labels,
		rendered: rendered,
		data:     data,
		exec:     exec,
	}
}

// resolve renders the named route label, recursing through any routeLabels
// references it contains. Unknown labels render to the empty string. If the
// values are already rendered, they are returned verbatim without a second
// execution.
func (r *routeLabelResolver) resolve(name string) (string, error) {
	raw, ok := r.raw[name]
	if !ok {
		return "", nil
	}
	if r.rendered {
		return raw, nil
	}
	if v, ok := r.memo[name]; ok {
		return v, nil
	}
	if _, busy := r.inProgress[name]; busy {
		cycle := strings.Join(append(append([]string{}, r.stack...), name), " -> ")
		return "", fmt.Errorf("route label cycle detected: %s", cycle)
	}

	if r.memo == nil {
		r.memo = map[string]string{}
		r.inProgress = map[string]struct{}{}
	}

	r.inProgress[name] = struct{}{}
	r.stack = append(r.stack, name)
	v, err := r.exec(raw, r.data, r)
	r.stack = r.stack[:len(r.stack)-1]
	delete(r.inProgress, name)
	if err != nil {
		return "", err
	}

	r.memo[name] = v
	return v, nil
}

// RouteLabelRenderer returns a function that renders a route label by name from
// data.RouteLabels. All returned renders share a single resolver, so each label
// — and any label it cross-references via {{ routeLabels "x" }} — is rendered at
// most once per call to RouteLabelRenderer (and cycles are still detected).
// It is used by the dispatch-time expansion of a group's route labels, where
// many labels are rendered against the same data and may reference each other.
func (t *Template) RouteLabelRenderer(data *Data) func(name string) (string, error) {
	return newRouteLabelResolver(data, t.execText).resolve
}

// ExecuteTextString needs a meaningful doc comment (TODO(fabxc)).
func (t *Template) ExecuteTextString(text string, data any) (string, error) {
	if text == "" {
		return "", nil
	}
	return t.execText(text, data, newRouteLabelResolver(data, t.execText))
}

// ParseText parses text on a copy of t the way ExecuteTextString does.
func (t *Template) ParseText(text string) (*tmpltext.Template, error) {
	tmpl, err := t.text.Clone()
	if err != nil {
		return nil, err
	}
	return tmpl.New("").Option("missingkey=zero").Parse(text)
}

func (t *Template) execText(text string, data any, r *routeLabelResolver) (string, error) {
	tmpl, err := t.ParseText(text)
	if err != nil {
		return "", err
	}
	// Execution looks functions up by name, so this replaces the parse-time placeholder.
	tmpl.Funcs(tmpltext.FuncMap{"routeLabels": r.resolve})
	var buf bytes.Buffer
	err = tmpl.Execute(&buf, data)
	return buf.String(), err
}

// ExecuteHTMLString needs a meaningful doc comment (TODO(fabxc)).
func (t *Template) ExecuteHTMLString(html string, data any) (string, error) {
	if html == "" {
		return "", nil
	}
	return t.execHTML(html, data, newRouteLabelResolver(data, t.execHTML))
}

func (t *Template) execHTML(html string, data any, r *routeLabelResolver) (string, error) {
	tmpl, err := t.html.Clone()
	if err != nil {
		return "", err
	}

	funcs := tmplhtml.FuncMap{"routeLabels": r.resolve}

	tmpl, err = tmpl.New("").Option("missingkey=zero").Funcs(funcs).Parse(html)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	err = tmpl.Execute(&buf, data)
	return buf.String(), err
}

type FuncMap map[string]any

var DefaultFuncs = FuncMap{
	"toUpper": strings.ToUpper,
	"toLower": strings.ToLower,
	"title": func(text string) string {
		// Casers should not be shared between goroutines, instead
		// create a new caser each time this function is called.
		return cases.Title(language.AmericanEnglish).String(text)
	},
	"trimSpace": strings.TrimSpace,
	// join is equal to strings.Join but inverts the argument order
	// for easier pipelining in templates.
	"join": func(sep string, v any) (string, error) {
		if s, ok := v.([]string); ok {
			return strings.Join(s, sep), nil
		}

		value := reflect.ValueOf(v)
		switch {
		case !value.IsValid():
			return "", nil
		case value.Kind() == reflect.Slice, value.Kind() == reflect.Array:
			parts := make([]string, 0, value.Len())
			for _, elem := range value.Seq2() {
				parts = append(parts, fmt.Sprint(elem.Interface()))
			}
			return strings.Join(parts, sep), nil
		default:
			return "", fmt.Errorf("join expects a slice or array, got %T", v)
		}
	},
	"match": regexp.MatchString,
	"safeHtml": func(text string) tmplhtml.HTML {
		return tmplhtml.HTML(text)
	},
	"safeUrl": func(text string) tmplhtml.URL {
		return tmplhtml.URL(text)
	},
	"urlUnescape": url.QueryUnescape,
	"reReplaceAll": func(pattern, repl, text string) string {
		re := regexp.MustCompile(pattern)
		return re.ReplaceAllString(text, repl)
	},
	"stringSlice": func(s ...string) []string {
		return s
	},
	// routeLabels is a placeholder needed so templates referencing it parse
	// successfully. It is replaced dynamically with the real implementation in
	// ExecuteTextString and ExecuteHTMLString.
	"routeLabels": func(name string) (string, error) {
		return "", nil
	},
	// date returns the text representation of the time in the specified format.
	"date": func(fmt string, t time.Time) string {
		return t.Format(fmt)
	},
	// tz returns the time in the timezone.
	"tz": func(name string, t time.Time) (time.Time, error) {
		loc, err := time.LoadLocation(name)
		if err != nil {
			return time.Time{}, err
		}
		return t.In(loc), nil
	},
	"now":              time.Now,
	"since":            time.Since,
	"humanizeDuration": commonTemplates.HumanizeDuration,
	// toDate parses s into a time.Time using the given layout, returning zero time on failure.
	"toDate": func(layout, s string) time.Time {
		t, _ := time.ParseInLocation(layout, s, time.UTC)
		return t
	},
	// mustToDate parses s into a time.Time using the given layout, returning an error on failure.
	"mustToDate": func(layout, s string) (time.Time, error) {
		return time.ParseInLocation(layout, s, time.UTC)
	},
	// addDuration parses ds as a Go duration, adds it to t, and returns the resulting Unix milliseconds.
	"addDuration": func(ds string, t time.Time) (int64, error) {
		d, err := time.ParseDuration(ds)
		if err != nil {
			return 0, err
		}
		return t.Add(d).UnixMilli(), nil
	},
	"toJson": func(v any) (string, error) {
		bytes, err := json.Marshal(v)
		if err != nil {
			return "", err
		}
		return string(bytes), nil
	},
	// base64encode and base64decode use the URL-safe alphabet so the result
	// can be embedded directly in a URL query parameter, e.g. to build a
	// silence link for an external dashboard.
	"base64encode": func(text string) string {
		return base64.URLEncoding.EncodeToString([]byte(text))
	},
	"base64decode": func(text string) (string, error) {
		decoded, err := base64.URLEncoding.DecodeString(text)
		if err != nil {
			return "", err
		}
		return string(decoded), nil
	},
	"list": func(args ...any) ([]any, error) {
		if args == nil {
			return []any{}, nil
		}
		return args, nil
	},
	"append": func(slice []any, args ...any) []any {
		return append(slice, args...)
	},
	"dict": func(values ...any) (map[string]any, error) {
		if len(values)%2 != 0 {
			return nil, fmt.Errorf("dict requires an even number of arguments")
		}

		res := make(map[string]any, len(values)/2)
		for i := 0; i < len(values); i += 2 {
			key, ok := values[i].(string)
			if !ok {
				return nil, fmt.Errorf("dict keys must be strings")
			}
			res[key] = values[i+1]
		}

		return res, nil
	},
}

// Pair is a key/value string pair.
type Pair struct {
	Name, Value string
}

// Pairs is a list of key/value string pairs.
type Pairs []Pair

// Names returns a list of names of the pairs.
func (ps Pairs) Names() Strings {
	ns := make([]string, 0, len(ps))
	for _, p := range ps {
		ns = append(ns, p.Name)
	}
	return Strings(ns)
}

// Values returns a list of values of the pairs.
func (ps Pairs) Values() Strings {
	vs := make([]string, 0, len(ps))
	for _, p := range ps {
		vs = append(vs, p.Value)
	}
	return Strings(vs)
}

func (ps Pairs) String() string {
	b := strings.Builder{}
	for i, p := range ps {
		b.WriteString(p.Name)
		b.WriteRune('=')
		b.WriteString(p.Value)
		if i < len(ps)-1 {
			b.WriteString(", ")
		}
	}
	return b.String()
}

// Strings is a list of strings exposed to templates.
type Strings []string

// Join makes strings.Join accessible from templates, e.g.
// {{ .GroupLabels.Values.Join ":" }}.
func (s Strings) Join(sep string) string {
	return strings.Join(s, sep)
}

// KV is a set of key/value string pairs.
type KV map[string]string

// SortedPairs returns a sorted list of key/value pairs.
func (kv KV) SortedPairs() Pairs {
	var (
		pairs     = make([]Pair, 0, len(kv))
		keys      = make([]string, 0, len(kv))
		sortStart = 0
	)
	for k := range kv {
		if k == string(model.AlertNameLabel) {
			keys = append([]string{k}, keys...)
			sortStart = 1
		} else {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys[sortStart:])

	for _, k := range keys {
		pairs = append(pairs, Pair{k, kv[k]})
	}
	return pairs
}

// Remove returns a copy of the key/value set without the given keys.
func (kv KV) Remove(keys []string) KV {
	keySet := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		keySet[k] = struct{}{}
	}

	res := KV{}
	for k, v := range kv {
		if _, ok := keySet[k]; !ok {
			res[k] = v
		}
	}
	return res
}

// Names returns the names of the label names in the LabelSet.
func (kv KV) Names() Strings {
	return kv.SortedPairs().Names()
}

// Values returns a list of the values in the LabelSet.
func (kv KV) Values() Strings {
	return kv.SortedPairs().Values()
}

func (kv KV) String() string {
	return kv.SortedPairs().String()
}

// Data is the data passed to notification templates and webhook pushes.
//
// End-users should not be exposed to Go's type system, as this will confuse them and prevent
// simple things like simple equality checks to fail. Map everything to float64/string.
type Data struct {
	Receiver string `json:"receiver"`
	Status   string `json:"status"`
	Alerts   Alerts `json:"alerts"`

	// GroupKey is the grouping key of the alert group, matching the webhook
	// payload field of the same name.
	GroupKey string `json:"groupKey"`

	NotificationReason string `json:"notification_reason"`

	GroupLabels       KV `json:"groupLabels"`
	CommonLabels      KV `json:"commonLabels"`
	CommonAnnotations KV `json:"commonAnnotations"`
	RouteLabels       KV `json:"routeLabels"`

	// Aggregation identifies the aggregation the group belongs to. With
	// GroupLabels, it identifies the group, unless routes with the same
	// matchers and receiver differ only in their timings, time intervals or
	// labels.
	Aggregation string `json:"aggregation"`

	ExternalURL string `json:"externalURL"`

	// routeLabelsRendered: if true, routeLabels returns RouteLabels values
	// verbatim instead of executing them as templates. Set via
	// MarkRouteLabelsRendered. Unexported so it is not reachable from templates
	// or serialized into JSON webhooks.
	routeLabelsRendered bool
}

// MarkRouteLabelsRendered marks d.RouteLabels as already-rendered, so the
// routeLabels template function returns the values verbatim rather than
// executing them a second time.
func MarkRouteLabelsRendered(d *Data) {
	d.routeLabelsRendered = true
}

// Alert holds one alert for notification templates.
type Alert struct {
	Status       string    `json:"status"`
	Labels       KV        `json:"labels"`
	Annotations  KV        `json:"annotations"`
	StartsAt     time.Time `json:"startsAt"`
	EndsAt       time.Time `json:"endsAt"`
	GeneratorURL string    `json:"generatorURL"`
	Fingerprint  string    `json:"fingerprint"`
}

// MarshalJSON implements json.Marshaler. It writes StartsAt and EndsAt in
// the same format as the API, RFC 3339 with a fixed millisecond fraction.
// Plain time.Time drops the fraction when it is zero, so the shape of a
// timestamp would depend on its value (see RFC 3339 section 5.3).
func (a Alert) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Status       string          `json:"status"`
		Labels       KV              `json:"labels"`
		Annotations  KV              `json:"annotations"`
		StartsAt     strfmt.DateTime `json:"startsAt"`
		EndsAt       strfmt.DateTime `json:"endsAt"`
		GeneratorURL string          `json:"generatorURL"`
		Fingerprint  string          `json:"fingerprint"`
	}{
		Status:       a.Status,
		Labels:       a.Labels,
		Annotations:  a.Annotations,
		StartsAt:     strfmt.DateTime(a.StartsAt),
		EndsAt:       strfmt.DateTime(a.EndsAt),
		GeneratorURL: a.GeneratorURL,
		Fingerprint:  a.Fingerprint,
	})
}

// Alerts is a list of Alert objects.
type Alerts []Alert

// Firing returns the subset of alerts that are firing.
func (as Alerts) Firing() []Alert {
	res := []Alert{}
	for _, a := range as {
		if a.Status == string(model.AlertFiring) {
			res = append(res, a)
		}
	}
	return res
}

// Resolved returns the subset of alerts that are resolved.
func (as Alerts) Resolved() []Alert {
	res := []Alert{}
	for _, a := range as {
		if a.Status == string(model.AlertResolved) {
			res = append(res, a)
		}
	}
	return res
}

// Data assembles data for template expansion.
func (t *Template) Data(recv string, groupLabels, routeLabels model.LabelSet, notificationReason string, alerts ...*alert.Alert) *Data {
	typedAlerts := alert.Alerts(alerts...)

	data := &Data{
		Receiver:           regexp.QuoteMeta(recv),
		Status:             string(typedAlerts.Status()),
		Alerts:             make(Alerts, 0, len(alerts)),
		NotificationReason: notificationReason,
		GroupLabels:        KV{},
		CommonLabels:       KV{},
		CommonAnnotations:  KV{},
		RouteLabels:        KV{},
		ExternalURL:        t.ExternalURL.String(),
	}

	// The call to alert.Alert is necessary to correctly resolve the internal
	// representation to the user representation.
	for _, a := range typedAlerts {
		alrt := Alert{
			Status:       string(a.Status()),
			Labels:       make(KV, len(a.Labels)),
			Annotations:  make(KV, len(a.Annotations)),
			StartsAt:     a.StartsAt,
			EndsAt:       a.EndsAt,
			GeneratorURL: a.GeneratorURL,
			Fingerprint:  a.Fingerprint().String(),
		}
		for k, v := range a.Labels {
			alrt.Labels[string(k)] = string(v)
		}
		for k, v := range a.Annotations {
			alrt.Annotations[string(k)] = string(v)
		}
		data.Alerts = append(data.Alerts, alrt)
	}

	for k, v := range groupLabels {
		data.GroupLabels[string(k)] = string(v)
	}

	for k, v := range routeLabels {
		data.RouteLabels[string(k)] = string(v)
	}

	if len(alerts) >= 1 {
		var (
			commonLabels      = alerts[0].Labels.Clone()
			commonAnnotations = alerts[0].Annotations.Clone()
		)
		for _, a := range alerts[1:] {
			if len(commonLabels) == 0 && len(commonAnnotations) == 0 {
				break
			}
			for ln, lv := range commonLabels {
				if a.Labels[ln] != lv {
					delete(commonLabels, ln)
				}
			}
			for an, av := range commonAnnotations {
				if a.Annotations[an] != av {
					delete(commonAnnotations, an)
				}
			}
		}
		for k, v := range commonLabels {
			data.CommonLabels[string(k)] = string(v)
		}
		for k, v := range commonAnnotations {
			data.CommonAnnotations[string(k)] = string(v)
		}
	}

	return data
}

type TemplateFunc func(string) (string, error)

// DeepCopyWithTemplate returns a deep copy of a map/slice/array/string/int/bool or combination thereof, executing the
// provided template (with the provided data) on all string keys or values. All maps are connverted to
// map[string]any, with all non-string keys discarded.
func DeepCopyWithTemplate(value any, tmplTextFunc TemplateFunc) (any, error) {
	if value == nil {
		return value, nil
	}

	valueMeta := reflect.ValueOf(value)
	switch valueMeta.Kind() {

	case reflect.String:
		parsed, ok := tmplTextFunc(value.(string))
		if ok == nil {
			var inlineType any
			err := yaml.Unmarshal([]byte(parsed), &inlineType)
			if err != nil {
				// ignore error, thus the string is not an interface
				return parsed, ok
			}
			if inlineString, isString := inlineType.(string); isString {
				// Decode an explicit JSON string, such as output from toJson.
				// Preserve other strings because YAML can remove comments,
				// whitespace, and line breaks from plain scalar values.
				if json.Valid([]byte(parsed)) {
					return inlineString, ok
				}
				return parsed, ok
			}
			// inlineType holds structured data decoded from the rendered string.
			// This is already final data, so only normalize it into JSON-compatible
			// types. It must not be passed back through DeepCopyWithTemplate, because
			// re-templating and re-parsing its leaf values would reinterpret strings
			// that merely look like YAML (e.g. "value1:" becoming a map). See #5302.
			return normalizeYAMLValue(inlineType), nil
		}
		return parsed, ok

	case reflect.Array, reflect.Slice:
		arrayLen := valueMeta.Len()
		converted := make([]any, arrayLen)
		for i := range arrayLen {
			var err error
			converted[i], err = DeepCopyWithTemplate(valueMeta.Index(i).Interface(), tmplTextFunc)
			if err != nil {
				return nil, err
			}
		}
		return converted, nil

	case reflect.Map:
		keys := valueMeta.MapKeys()
		converted := make(map[string]any, len(keys))

		for _, keyMeta := range keys {
			var err error
			strKey, isString := reflect.TypeAssert[string](keyMeta)
			if !isString {
				continue
			}
			strKey, err = tmplTextFunc(strKey)
			if err != nil {
				return nil, err
			}
			converted[strKey], err = DeepCopyWithTemplate(valueMeta.MapIndex(keyMeta).Interface(), tmplTextFunc)
			if err != nil {
				return nil, err
			}
		}
		return converted, nil
	default:
		return value, nil
	}
}

// normalizeYAMLValue recursively converts a value decoded by yaml.Unmarshal into
// JSON-compatible types: maps become map[string]any (non-string keys are dropped,
// mirroring DeepCopyWithTemplate) and slices/arrays become []any. Scalar leaves are
// returned unchanged, so values are never re-templated or re-parsed. This keeps a
// rendered JSON payload byte-for-byte faithful instead of reinterpreting string
// values that happen to be valid YAML (see #5302).
func normalizeYAMLValue(value any) any {
	if value == nil {
		return nil
	}

	valueMeta := reflect.ValueOf(value)
	switch valueMeta.Kind() {
	case reflect.Array, reflect.Slice:
		converted := make([]any, valueMeta.Len())
		for i := range converted {
			converted[i] = normalizeYAMLValue(valueMeta.Index(i).Interface())
		}
		return converted

	case reflect.Map:
		converted := make(map[string]any, valueMeta.Len())
		for _, keyMeta := range valueMeta.MapKeys() {
			strKey, isString := reflect.TypeAssert[string](keyMeta)
			if !isString {
				continue
			}
			converted[strKey] = normalizeYAMLValue(valueMeta.MapIndex(keyMeta).Interface())
		}
		return converted

	default:
		return value
	}
}
