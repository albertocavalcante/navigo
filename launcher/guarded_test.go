package launcher

import (
	"os"
	"path/filepath"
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
		"--mute-audio", "--enable-features=Other<Trial:a/b",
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
		"--profile-directory=Work",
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
