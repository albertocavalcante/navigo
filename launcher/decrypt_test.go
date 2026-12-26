package launcher

import (
	"strings"
	"testing"
)

func TestDecryptTLSRefusesConflicts(t *testing.T) {
	t.Parallel()

	for want, opts := range map[string]Options{
		"needs Guarded": {DecryptTLS: true},
		`"--ignore-certificate-errors"`: {
			DecryptTLS: true, Guarded: true, Args: []string{"--ignore-certificate-errors"},
		},
		`"-Ignore-Certificate-Errors-SPKI-List=x"`: {
			DecryptTLS: true, Guarded: true, Args: []string{"-Ignore-Certificate-Errors-SPKI-List=x"},
		},
		`"--allow-insecure-localhost"`: {
			DecryptTLS: true, Guarded: true, Args: []string{"--allow-insecure-localhost"},
		},
	} {
		proc, err := (Local{}).Launch(t.Context(), opts)
		if err == nil {
			_ = proc.Close()
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Launch() error = %v, want one that says %s", err, want)
		}
	}
}
