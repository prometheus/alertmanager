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

package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/alecthomas/kingpin/v2"
	"github.com/xlab/treeprint"

	"github.com/prometheus/alertmanager/api/v2/models"
	"github.com/prometheus/alertmanager/config"
	"github.com/prometheus/alertmanager/dispatch"
	"github.com/prometheus/alertmanager/matcher/compat"
	"github.com/prometheus/alertmanager/pkg/labels"
	"github.com/prometheus/alertmanager/timeinterval"
)

const routingTestHelp = `Test alert routing

Will return receiver names which the alert with given labels resolves to.
If the labelset resolves to multiple receivers, they are printed out in order as defined in the routing tree.

Routing is loaded from a local configuration file or a running Alertmanager configuration.
Specifying --config.file takes precedence over --alertmanager.url.

With --at, the mute_time_intervals and active_time_intervals of the matching routes are evaluated at the given
time (RFC3339). Receivers whose route is muted or not active at that time are left out of the result.

Example:

./amtool config routes test --config.file=doc/examples/simple.yml --verify.receivers=team-DB-pager service=database
./amtool config routes test --config.file=doc/examples/simple.yml --at=2026-01-03T10:00:00Z service=database

`

func configureRoutingTestCmd(cc *kingpin.CmdClause, c *routingShow) {
	routingTestCmd := cc.Command("test", routingTestHelp)

	routingTestCmd.Flag("verify.receivers", "Checks if specified receivers matches resolved receivers. The command fails if the labelset does not route to the specified receivers.").StringVar(&c.expectedReceivers)
	routingTestCmd.Flag("tree", "Prints out matching routes tree.").BoolVar(&c.debugTree)
	routingTestCmd.Flag("at", "Evaluates mute_time_intervals and active_time_intervals at this time (RFC3339, for example 2026-01-03T10:00:00Z). Receivers of routes that are muted or inactive at that time are left out. By default time intervals are ignored.").StringVar(&c.at)
	routingTestCmd.Arg("labels", "List of labels to be tested against the configured routes.").StringsVar(&c.labels)
	routingTestCmd.Action(execWithTimeout(c.routingTestAction))
}

// resolveAlertReceivers returns list of receiver names which given LabelSet resolves to.
func resolveAlertReceivers(mainRoute *dispatch.Route, labels *models.LabelSet) ([]string, error) {
	var (
		finalRoutes []*dispatch.Route
		receivers   []string
	)
	finalRoutes = mainRoute.Match(convertClientToCommonLabelSet(*labels))
	for _, r := range finalRoutes {
		receivers = append(receivers, r.RouteOpts.Receiver)
	}
	return receivers, nil
}

// timeIntervalsFromConfig returns an Intervener for the named time intervals defined in cfg.
func timeIntervalsFromConfig(cfg *config.Config) *timeinterval.Intervener {
	m := make(map[string][]timeinterval.TimeInterval, len(cfg.MuteTimeIntervals)+len(cfg.TimeIntervals))
	for _, ti := range cfg.MuteTimeIntervals {
		m[ti.Name] = ti.TimeIntervals
	}
	for _, ti := range cfg.TimeIntervals {
		m[ti.Name] = ti.TimeIntervals
	}
	return timeinterval.NewIntervener(m)
}

// resolveAlertReceiversAt is like resolveAlertReceivers but drops the routes
// that are muted or not active at the given time. The dropped routes are
// returned as human readable notes.
func resolveAlertReceiversAt(mainRoute *dispatch.Route, labels *models.LabelSet, intervener *timeinterval.Intervener, at time.Time) ([]string, []string, error) {
	var receivers, notes []string
	for _, r := range mainRoute.Match(convertClientToCommonLabelSet(*labels)) {
		muted, names, err := intervener.Mutes(r.RouteOpts.MuteTimeIntervals, at)
		if err != nil {
			return nil, nil, err
		}
		if muted {
			notes = append(notes, fmt.Sprintf("receiver %s is muted at %s by %s", r.RouteOpts.Receiver, at.Format(time.RFC3339), strings.Join(names, ",")))
			continue
		}
		if len(r.RouteOpts.ActiveTimeIntervals) > 0 {
			active, err := intervener.ContainsTime(r.RouteOpts.ActiveTimeIntervals, at)
			if err != nil {
				return nil, nil, err
			}
			if !active {
				notes = append(notes, fmt.Sprintf("receiver %s is not active at %s", r.RouteOpts.Receiver, at.Format(time.RFC3339)))
				continue
			}
		}
		receivers = append(receivers, r.RouteOpts.Receiver)
	}
	return receivers, notes, nil
}

func printMatchingTree(mainRoute *dispatch.Route, ls models.LabelSet) {
	tree := treeprint.New()
	getMatchingTree(mainRoute, tree, ls)
	fmt.Println("Matching routes:")
	fmt.Println(tree.String())
	fmt.Print("\n")
}

func (c *routingShow) routingTestAction(ctx context.Context, _ *kingpin.ParseContext) error {
	cfg, err := loadAlertmanagerConfig(ctx, alertmanagerURL, c.configFile)
	if err != nil {
		kingpin.Fatalf("%v\n", err)
		return err
	}

	mainRoute := dispatch.NewRoute(cfg.Route, nil)

	var at time.Time
	if c.at != "" {
		at, err = time.Parse(time.RFC3339, c.at)
		if err != nil {
			kingpin.Fatalf("Failed to parse --at, expected RFC3339 time: %v\n", err)
		}
	}

	// Parse labels to LabelSet.
	ls := make(models.LabelSet, len(c.labels))
	for _, l := range c.labels {
		matcher, err := compat.Matcher(l, "cli")
		if err != nil {
			kingpin.Fatalf("Failed to parse labels: %v\n", err)
		}
		if matcher.Type != labels.MatchEqual {
			kingpin.Fatalf("%s\n", "Labels must be specified as key=value pairs")
		}
		ls[matcher.Name] = matcher.Value
	}

	if c.debugTree {
		printMatchingTree(mainRoute, ls)
	}

	var receivers []string
	if c.at != "" {
		var notes []string
		receivers, notes, err = resolveAlertReceiversAt(mainRoute, &ls, timeIntervalsFromConfig(cfg), at)
		for _, n := range notes {
			fmt.Fprintf(os.Stderr, "NOTE: %s\n", n)
		}
	} else {
		receivers, err = resolveAlertReceivers(mainRoute, &ls)
	}
	receiversSlug := strings.Join(receivers, ",")
	fmt.Printf("%s\n", receiversSlug)

	if c.expectedReceivers != "" && c.expectedReceivers != receiversSlug {
		fmt.Printf("WARNING: Expected receivers did not match resolved receivers.\n")
		os.Exit(1)
	}

	return err
}
