package launcher

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func TestGuardedArgsMergesFeatures(t *testing.T) {
	t.Parallel()

	args, err := guardedArgs([]string{"--mute-audio", "--disable-features=Mine", "--enable-features=Other<Trial:a/b"})
	if err != nil {
		t.Fatal(err)
	}
	if !StartedGuarded("/opt/chrome " + strings.Join(args, " ")) {
		t.Errorf("StartedGuarded() = false for %q", args)
	}
	for _, want := range []string{
		"--mute-audio", "--profile-directory=Default", "--enable-features=Other<Trial:a/b",
		"--disable-features=BackgroundFetch,FedCm,Reporting,NetworkErrorLogging,WebPayments,Mine",
	} {
		if !slices.Contains(args, want) {
			t.Errorf("%q is not in %q", want, args)
		}
	}
}

func TestGuardedArgsRefusesConflicts(t *testing.T) {
	t.Parallel()

	for _, arg := range []string{
		"--enable-features=Other,FedCm", "--enable-features=Reporting:a/b", "--enable-blink-features=PaymentRequest",
		"--profile-directory=Work", "-profile-directory=Work", " --Profile-Directory=Work", "-enable-features=FedCm",
		"--guest", "--profile-email=a@example.com", "--",
	} {
		if _, err := guardedArgs([]string{arg}); err == nil {
			t.Errorf("guardedArgs(%q) worked", arg)
		}
	}
}

func TestPrepareGuardedProfileKeepsPreferences(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	file := filepath.Join(dir, "Default", "Preferences")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte(`{"id":12345678901234567890,"net":{"other":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareGuardedProfile(dir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"id":12345678901234567890,"net":{"network_prediction_options":2,"other":1}}`; string(data) != want {
		t.Errorf("preferences = %s, want %s", data, want)
	}

	if err := os.WriteFile(file, []byte("not JSON"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := prepareGuardedProfile(dir); err == nil {
		t.Error("prepareGuardedProfile() replaced preferences it could not read")
	}
}

func TestGuardedRefusesPipe(t *testing.T) {
	_, err := (Local{}).Launch(t.Context(), Options{Guarded: true, Pipe: true})
	// Windows refuses any pipe, with another message.
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "pipe") {
		t.Fatalf("Launch() error = %v, want one about the pipe", err)
	}
}

func TestPrepareGuardedProfileRemovesServiceWorkers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	workers := filepath.Join(dir, "Default", "Service Worker")
	for _, name := range []string{"Database", "ScriptCache", "CacheStorage"} {
		if err := os.MkdirAll(filepath.Join(workers, name), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := prepareGuardedProfile(dir); err != nil {
		t.Fatal(err)
	}
	left, err := os.ReadDir(workers)
	if err != nil {
		t.Fatal(err)
	}
	// The last one is storage of websites, not of their workers.
	if len(left) != 1 || left[0].Name() != "CacheStorage" {
		t.Errorf("left in the profile: %v, want only CacheStorage", left)
	}
}

func TestPrepareGuardedProfileLeavesUsedProfileAlone(t *testing.T) {
	t.Parallel()

	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	for name, tt := range map[string]struct {
		file, link string
		used       bool
	}{
		"running":       {link: fmt.Sprintf("%s-%d", host, os.Getpid()), used: true},
		"other machine": {link: "elsewhere.invalid-1", used: true},
		"crashed":       {link: host + "-999999999"},
		"Windows":       {file: "lockfile", used: true},
	} {
		t.Run(name, func(t *testing.T) {
			if tt.link != "" && runtime.GOOS == "windows" {
				t.Skip("Chrome uses a file here")
			}
			dir := t.TempDir()
			var err error
			if tt.file != "" {
				err = os.WriteFile(filepath.Join(dir, tt.file), nil, 0o600)
			} else {
				err = os.Symlink(tt.link, filepath.Join(dir, "SingletonLock"))
			}
			if err != nil {
				t.Fatal(err)
			}
			if err := prepareGuardedProfile(dir); (err != nil) != tt.used {
				t.Errorf("prepareGuardedProfile() error = %v, want one = %t", err, tt.used)
			}
			if _, err := os.Stat(filepath.Join(dir, "Default")); tt.used && err == nil {
				t.Error("it changed a profile that is in use")
			}
		})
	}
}
