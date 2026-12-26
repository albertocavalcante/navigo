package launcher

import (
	"context"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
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
		"--disable-features=BackgroundFetch,FedCm,Reporting,NetworkErrorLogging,WebPayments,WebRtcHideLocalIpsWithMdns,Mine",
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
		"--proxy-server=example.com", "--no-proxy-server", "--proxy-auto-detect", "--proxy-pac-url=data:,", "--proxy-bypass-list=*",
		"--host-resolver-rules=MAP * 127.0.0.1", "--host-rules=MAP * 127.0.0.1", "--webrtc-ip-handling-policy=default",
		"--force-webrtc-ip-handling-policy=default", "--enable-features=WebRtcHideLocalIpsWithMdns",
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

// linkDir makes link stand for the directory target, on Windows with a junction,
// which any user may create.
func linkDir(t *testing.T, target, link string) {
	t.Helper()

	if runtime.GOOS == "windows" {
		if out, err := exec.CommandContext(t.Context(), "cmd", "/c", "mklink", "/J", link, target).CombinedOutput(); err != nil {
			t.Fatalf("mklink: %v: %s", err, out)
		}
		return
	}
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

// writeProfile fills a profile the way Chrome does.
func writeProfile(t *testing.T, dir string) {
	t.Helper()

	for _, name := range []string{"Preferences", "Service Worker/Database/CURRENT", "Service Worker/ScriptCache/index"} {
		file := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(`{"mine":1}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

// contents returns all files under dir with what is in them.
func contents(t *testing.T, dir string) map[string]string {
	t.Helper()

	files := make(map[string]string)
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || !entry.Type().IsRegular() {
			return err
		}
		data, err := os.ReadFile(path)
		files[path] = string(data)

		return err
	})
	if err != nil {
		t.Fatal(err)
	}

	return files
}

// A link can lead to the profile of a browser that is running, or to files that
// have nothing to do with a browser.
func TestGuardedLaunchDoesNotFollowLinks(t *testing.T) {
	t.Parallel()

	for name, link := range map[string]func(t *testing.T, profile, other string){
		"profile": func(t *testing.T, profile, other string) {
			linkDir(t, other, filepath.Join(profile, "Default"))
		},
		"profile in the same directory": func(t *testing.T, profile, _ string) {
			writeProfile(t, filepath.Join(profile, "Profile 1"))
			linkDir(t, filepath.Join(profile, "Profile 1"), filepath.Join(profile, "Default"))
		},
		"service workers": func(t *testing.T, profile, other string) {
			writeProfile(t, filepath.Join(profile, "Default"))
			workers := filepath.Join(profile, "Default", "Service Worker")
			if err := os.RemoveAll(workers); err != nil {
				t.Fatal(err)
			}
			linkDir(t, filepath.Join(other, "Service Worker"), workers)
		},
		"preferences": func(t *testing.T, profile, other string) {
			writeProfile(t, filepath.Join(profile, "Default"))
			file := filepath.Join(profile, "Default", "Preferences")
			if err := os.Remove(file); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(filepath.Join(other, "Preferences"), file); err != nil {
				t.Skip(err) // Windows can require a privilege
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			profile, other := t.TempDir(), t.TempDir()
			writeProfile(t, other)
			link(t, profile, other)
			wantProfile, wantOther := contents(t, profile), contents(t, other)

			// The test binary stands for a browser that does not start.
			_, err := Local{CommandContext: func(ctx context.Context, name string, _ ...string) *exec.Cmd {
				return exec.CommandContext(ctx, name, "-test.run=^$")
			}}.Launch(t.Context(), Options{ExecutablePath: os.Args[0], UserDataDir: profile, Guarded: true, StartupTimeout: time.Second})
			if err == nil || !strings.Contains(err.Error(), "link") {
				t.Errorf("Launch() error = %v, want one about a link", err)
			}
			if got := contents(t, other); !maps.Equal(got, wantOther) {
				t.Errorf("behind the link: %v, want %v", got, wantOther)
			}
			if got := contents(t, profile); !maps.Equal(got, wantProfile) {
				t.Errorf("profile: %v, want %v", got, wantProfile)
			}
		})
	}
}

func TestPrepareGuardedProfileKeepsAllWhenItCannotWrite(t *testing.T) {
	t.Parallel()

	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory that cannot be written to")
	}
	dir := t.TempDir()
	profile := filepath.Join(dir, "Default")
	writeProfile(t, profile)
	want := contents(t, dir)
	if err := os.Chmod(profile, 0o500); err != nil { //nolint:gosec // A directory needs the x bit.
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(profile, 0o700) }) //nolint:gosec // The same.

	if err := prepareGuardedProfile(dir); err == nil {
		t.Error("prepareGuardedProfile() worked")
	}
	if got := contents(t, dir); !maps.Equal(got, want) {
		t.Errorf("profile: %v, want %v", got, want)
	}
}

func TestPrepareGuardedProfileReplacesPreferences(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		before, after string
		same          bool
	}{
		"changed":     {before: `{"net":{"network_prediction_options":0}}`, after: `{"net":{"network_prediction_options":2}}`},
		"already set": {before: ` {"net": {"network_prediction_options": 2}}`, after: ` {"net": {"network_prediction_options": 2}}`, same: true},
		"null":        {before: `null`, after: `{"net":{"network_prediction_options":2}}`},
		"null inside": {before: `{"net":null}`, after: `{"net":{"network_prediction_options":2}}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			dir := t.TempDir()
			file := filepath.Join(dir, "Default", "Preferences")
			if err := os.Mkdir(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(tt.before), 0o600); err != nil {
				t.Fatal(err)
			}
			before, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			// Windows finds out which file it is only when asked, by its name.
			if !os.SameFile(before, before) {
				t.Fatal("cannot tell files apart")
			}
			if err = prepareGuardedProfile(dir); err != nil {
				t.Fatal(err)
			}
			if got := contents(t, dir); !maps.Equal(got, map[string]string{file: tt.after}) {
				t.Errorf("profile: %v, want only %s", got, tt.after)
			}
			after, err := os.Stat(file)
			if err != nil {
				t.Fatal(err)
			}
			// Writing in place could leave half a file behind.
			if os.SameFile(before, after) != tt.same {
				t.Errorf("the same file = %t, want %t", !tt.same, tt.same)
			}
		})
	}
}
