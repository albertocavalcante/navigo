package launcher

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

// guardedMark tells that Launch prepared the browser and its profile. Chrome
// ignores switches it does not know.
const guardedMark = "--navigo-guarded"

// guardedSwitches also turn off HTTP/2 and later, the only place for early
// hints, whose preloads cannot be stopped. The profile is named because Chrome
// would use the last one, and only guardedProfile is prepared.
var guardedSwitches = []string{guardedMark, "--profile-directory=" + guardedProfile, "--disable-http2", "--disable-quic"}

const guardedProfile = "Default"

// featureList is a pair of switches that take a list of names. Chrome uses only
// the last switch of each kind, so names of the caller have to be merged in.
type featureList struct {
	disable, enable string
	names           []string
}

func guardedFeatures() []featureList {
	return []featureList{
		{"--disable-features", "--enable-features", []string{"BackgroundFetch", "FedCm", "Reporting", "NetworkErrorLogging", "WebPayments",
			// It lets WebRTC ask the local network for the .local names a page picks.
			"WebRtcHideLocalIpsWithMdns"}},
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
		name := switchName(arg)
		_, value, _ := strings.Cut(strings.TrimSpace(arg), "=")
		switch name {
		case "--profile-directory", "--profile-email", "--guest", // another profile
			"--proxy-server", "--proxy-bypass-list", "--proxy-pac-url", "--proxy-auto-detect", "--no-proxy-server", // another way out
			"--host-resolver-rules", "--host-rules", "--webrtc-ip-handling-policy", "--force-webrtc-ip-handling-policy",
			"--": // what follows it is not read as a switch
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

// checkDecryptArgs refuses what would have Chrome accept other certificates than
// the one of the proxy, or not that one.
func checkDecryptArgs(args []string) error {
	for _, arg := range args {
		switch switchName(arg) {
		case "--ignore-certificate-errors", "--ignore-certificate-errors-spki-list", "--allow-insecure-localhost":
			return fmt.Errorf("browser argument %q cannot be used with DecryptTLS", arg)
		}
	}

	return nil
}

// prepareGuardedProfile removes what makes a browser send requests that cannot
// be stopped, and for which there is no switch. It changes nothing unless it can
// tell that all of it belongs to this profile, which is not in use.
func prepareGuardedProfile(profileDir string) error {
	if err := checkProfileUnused(profileDir); err != nil {
		return err
	}
	root, err := os.OpenRoot(profileDir)
	if err != nil {
		return fmt.Errorf("open browser profile: %w", err)
	}
	defer func() { _ = root.Close() }()

	workers := filepath.Join(guardedProfile, "Service Worker")
	preferences := filepath.Join(guardedProfile, "Preferences")
	for _, entry := range []struct {
		name string
		kind fs.FileMode
	}{{guardedProfile, fs.ModeDir}, {workers, fs.ModeDir}, {preferences, 0}} {
		if err := refuseLink(root, entry.name, entry.kind); err != nil {
			return err
		}
	}

	if err := turnOffSpeculation(root, preferences); err != nil {
		return err
	}
	// Chrome does not ask about their updates, static routes and preloads.
	for _, name := range []string{"Database", "ScriptCache"} {
		if err := root.RemoveAll(filepath.Join(workers, name)); err != nil {
			return fmt.Errorf("remove service workers: %w", err)
		}
	}

	return nil
}

// refuseLink fails if name exists and is not of that kind. A link could lead to
// the profile of another browser. A junction on Windows is of neither kind.
func refuseLink(root *os.Root, name string, kind fs.FileMode) error {
	info, err := root.Lstat(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("inspect browser profile: %w", err)
	}
	if info.Mode().Type() != kind {
		return fmt.Errorf("browser profile: %q is a link or another special file, which Guarded does not follow", name)
	}

	return nil
}

// checkProfileUnused fails if a browser may be running with the profile, whose
// files must not change then. It looks at what Chrome itself uses to find out.
func checkProfileUnused(profileDir string) error {
	inUse := fmt.Errorf("browser profile %q is in use", profileDir)

	// On Windows a file that goes away with the browser.
	if _, err := os.Lstat(filepath.Join(profileDir, "lockfile")); !errors.Is(err, os.ErrNotExist) {
		return errors.Join(inUse, err)
	}

	// Elsewhere a link to "host-pid", which stays after a crash.
	owner, err := os.Readlink(filepath.Join(profileDir, "SingletonLock"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return errors.Join(inUse, err)
	}
	host, err := os.Hostname()
	if err != nil {
		return errors.Join(inUse, err)
	}
	pid, err := strconv.Atoi(strings.TrimPrefix(owner, host+"-"))
	if err != nil {
		return fmt.Errorf("%w by %s", inUse, owner)
	}
	process, err := os.FindProcess(pid)
	if err != nil {
		return nil //nolint:nilerr // There is no such process.
	}
	if err = process.Signal(syscall.Signal(0)); err == nil || errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("%w by process %d", inUse, pid)
	}

	return nil
}

func turnOffSpeculation(root *os.Root, file string) error {
	const key, never = "network_prediction_options", "2"

	var preferences, network map[string]json.RawMessage
	data, err := root.ReadFile(file)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read browser preferences: %w", err)
	}
	if err == nil {
		if err = json.Unmarshal(data, &preferences); err != nil {
			return fmt.Errorf("decode browser preferences: %w", err)
		}
	}
	if old, ok := preferences["net"]; ok {
		if err = json.Unmarshal(old, &network); err != nil {
			return fmt.Errorf("decode browser network preferences: %w", err)
		}
	}
	if string(network[key]) == never {
		return nil
	}

	// Either is nil if it was missing or null.
	if preferences == nil {
		preferences = make(map[string]json.RawMessage)
	}
	if network == nil {
		network = make(map[string]json.RawMessage)
	}
	network[key] = json.RawMessage(never)
	if preferences["net"], err = json.Marshal(network); err != nil {
		return fmt.Errorf("encode browser network preferences: %w", err)
	}
	if data, err = json.Marshal(preferences); err != nil {
		return fmt.Errorf("encode browser preferences: %w", err)
	}

	if err = root.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return fmt.Errorf("create browser profile: %w", err)
	}
	if err = replaceFile(root, file, data); err != nil {
		return fmt.Errorf("write browser preferences: %w", err)
	}

	return nil
}

// replaceFile writes a new file and then gives it the name, so that a failure
// leaves the old one as it was.
func replaceFile(root *os.Root, name string, data []byte) error {
	temporary := name + ".navigo-" + rand.Text()
	file, err := root.OpenFile(temporary, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if err == nil {
		err = file.Sync()
	}
	err = errors.Join(err, file.Close())
	if err == nil {
		err = root.Rename(temporary, name)
	}
	if err != nil {
		return errors.Join(err, root.Remove(temporary))
	}

	return nil
}
