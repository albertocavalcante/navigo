package launcher

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// guardedMark tells that Launch prepared the browser and its profile. Chrome
// ignores switches it does not know.
const guardedMark = "--navigo-guarded"

// guardedSwitches also turn off HTTP/2 and later, the only place for early
// hints, whose preloads cannot be stopped.
var guardedSwitches = []string{guardedMark, "--disable-http2", "--disable-quic"}

// featureList is a pair of switches that take a list of names. Chrome uses only
// the last switch of each kind, so names of the caller have to be merged in.
type featureList struct {
	disable, enable string
	names           []string
}

func guardedFeatures() []featureList {
	return []featureList{
		{"--disable-features", "--enable-features", []string{"BackgroundFetch", "FedCm", "Reporting", "NetworkErrorLogging", "WebPayments"}},
		{"--disable-blink-features", "--enable-blink-features", []string{"BackgroundFetch", "FedCm", "PaymentRequest"}},
	}
}

// StartedGuarded reports whether a browser with this command line was started
// with [Options].Guarded.
func StartedGuarded(commandLine string) bool {
	return slices.Contains(strings.Fields(commandLine), guardedMark)
}

// guardedArgs adds to args what Guarded stands for.
func guardedArgs(args []string) ([]string, error) {
	lists := guardedFeatures()
	result := slices.Clone(guardedSwitches)

	for _, arg := range args {
		name, value, _ := strings.Cut(strings.TrimSpace(arg), "=")
		if name == "--profile-directory" {
			return nil, fmt.Errorf("browser argument %q cannot be used with Guarded", arg)
		}
		merged := false
		for i := range lists {
			names := strings.Split(value, ",")
			switch name {
			case lists[i].disable:
				lists[i].names = append(lists[i].names, names...)
				merged = true
			case lists[i].enable:
				for _, enabled := range names {
					// A feature can carry parameters: Name<Trial:key/value.
					enabled = strings.TrimSpace(strings.FieldsFunc(enabled+":", func(r rune) bool { return r == '<' || r == ':' })[0])
					if slices.Contains(lists[i].names, enabled) {
						return nil, fmt.Errorf("browser argument %q cannot be used with Guarded", arg)
					}
				}
			}
		}
		if !merged {
			result = append(result, arg)
		}
	}
	for _, list := range lists {
		result = append(result, list.disable+"="+strings.Join(list.names, ","))
	}

	return result, nil
}

// prepareGuardedProfile turns off speculative loading, for which there is no
// switch, in the preferences of the profile.
func prepareGuardedProfile(profileDir string) error {
	file := filepath.Join(profileDir, "Default", "Preferences")

	preferences := make(map[string]json.RawMessage)
	data, err := os.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read browser preferences: %w", err)
	}
	if err == nil {
		if err = json.Unmarshal(data, &preferences); err != nil {
			return fmt.Errorf("decode browser preferences: %w", err)
		}
	}

	network := make(map[string]json.RawMessage)
	if old, ok := preferences["net"]; ok {
		if err = json.Unmarshal(old, &network); err != nil {
			return fmt.Errorf("decode browser network preferences: %w", err)
		}
	}
	network["network_prediction_options"] = json.RawMessage("2") // never
	if preferences["net"], err = json.Marshal(network); err != nil {
		return fmt.Errorf("encode browser network preferences: %w", err)
	}
	if data, err = json.Marshal(preferences); err != nil {
		return fmt.Errorf("encode browser preferences: %w", err)
	}

	if err = os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return fmt.Errorf("create browser profile: %w", err)
	}
	if err = os.WriteFile(file, data, 0o600); err != nil {
		return fmt.Errorf("write browser preferences: %w", err)
	}

	return nil
}
