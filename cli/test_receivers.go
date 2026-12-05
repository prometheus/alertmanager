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

package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/alecthomas/kingpin/v2"

	"github.com/prometheus/alertmanager/config"
)

type testReceiversCmd struct {
	configFile string
	alertFile  string
	receivers  []string
}

const testReceiversHelp = `Test alertmanager receivers

Send a test notification to every receiver in an alertmanager config file,
or only to the receivers selected with --receiver.

The notifications are sent from the machine running amtool, not from
Alertmanager. The command exits with a non-zero status if any integration
could not be built or notified.

	amtool test-receivers alertmanager.yml
	amtool test-receivers --receiver=team-X --receiver=team-Y alertmanager.yml
	amtool test-receivers --alert.file=alert.yml alertmanager.yml
`

var (
	ErrNoConfigFile      = errors.New("no config file was specified")
	ErrInvalidConfigFile = errors.New("invalid alertmanager config file")
	ErrInvalidAlertFile  = errors.New("invalid alert config file")
	ErrInvalidTemplate   = errors.New("failed to parse templates")
	ErrInternal          = errors.New("internal error parsing mock url")
	ErrUnknownReceiver   = errors.New("unknown receiver")
	ErrTestFailed        = errors.New("one or more receivers failed the test")
)

func configureTestReceiversCmd(app *kingpin.Application) {
	var (
		t       = &testReceiversCmd{}
		testCmd = app.Command("test-receivers", testReceiversHelp)
	)
	testCmd.Arg("config.file", "Config file to be tested.").ExistingFileVar(&t.configFile)
	testCmd.Flag("alert.file", "Mock alert file with annotations and labels to add to test alert.").ExistingFileVar(&t.alertFile)
	testCmd.Flag("receiver", "Name of a receiver to test. Can be repeated. Defaults to all receivers.").StringsVar(&t.receivers)
	testCmd.Action(execWithTimeout(t.testReceivers))
}

func (t *testReceiversCmd) testReceivers(ctx context.Context, _ *kingpin.ParseContext) error {
	if len(t.configFile) == 0 {
		return ErrNoConfigFile
	}

	fmt.Printf("Checking alertmanager config '%s'...\n", t.configFile)
	cfg, err := config.LoadFile(t.configFile)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidConfigFile, err)
	}

	if cfg != nil {
		tmpl, err := getTemplate(cfg)
		if err != nil {
			return err
		}

		receivers, err := selectReceivers(cfg.Receivers, t.receivers)
		if err != nil {
			return err
		}

		c := TestReceiversParams{
			Receivers: receivers,
		}

		if t.alertFile != "" {
			alert, err := loadAlertConfigFile(t.alertFile)
			if err != nil {
				return fmt.Errorf("%w: %w", ErrInvalidAlertFile, err)
			}
			c.Alert = alert
		}

		fmt.Printf("Testing %d receivers...\n", len(receivers))
		result, err := TestReceivers(ctx, c, tmpl)
		if err != nil {
			return err
		}
		if !printTestReceiversResults(result) {
			return ErrTestFailed
		}
	}

	return nil
}

// selectReceivers returns the receivers whose names are in names, in the
// order they appear in the configuration. All receivers are returned when
// names is empty.
func selectReceivers(receivers []config.Receiver, names []string) ([]config.Receiver, error) {
	if len(names) == 0 {
		return receivers, nil
	}

	wanted := make(map[string]struct{}, len(names))
	for _, name := range names {
		wanted[name] = struct{}{}
	}

	selected := make([]config.Receiver, 0, len(names))
	for _, rcv := range receivers {
		if _, ok := wanted[rcv.Name]; ok {
			selected = append(selected, rcv)
			delete(wanted, rcv.Name)
		}
	}

	if len(wanted) > 0 {
		missing := make([]string, 0, len(wanted))
		for name := range wanted {
			missing = append(missing, name)
		}
		slices.Sort(missing)
		return nil, fmt.Errorf("%w: %s", ErrUnknownReceiver, strings.Join(missing, ", "))
	}

	return selected, nil
}

// printTestReceiversResults prints the result of the test and reports
// whether every integration was notified successfully.
func printTestReceiversResults(result *TestReceiversResult) bool {
	successful, total := 0, 0
	successfulCounts := make(map[string]int)
	for _, rcv := range result.Receivers {
		successfulCounts[rcv.Name] = 0
		for _, cfg := range rcv.ConfigResults {
			total++
			if cfg.Error == nil {
				successful++
				successfulCounts[rcv.Name]++
			}
		}
	}

	fmt.Printf("\nSuccessfully notified %d/%d integrations at %v:\n", successful, total, result.NotifedAt.Format("2006-01-02 15:04:05"))

	for _, rcv := range result.Receivers {
		fmt.Printf("   %d/%d - '%s'\n", successfulCounts[rcv.Name], len(rcv.ConfigResults), rcv.Name)
		for _, cfg := range rcv.ConfigResults {
			if cfg.Error != nil {
				fmt.Printf("     - %s - %s: %s\n", cfg.Name, cfg.Status, cfg.Error.Error())
			} else {
				fmt.Printf("     - %s - %s\n", cfg.Name, cfg.Status)
			}
		}
	}

	return successful == total
}
