package testrace

import (
	"os"
	"os/exec"
	"testing"
	"time"
)

const helperRole = "CODEFLY_TEST_RACE_HELPER"

func TestOptionsAlreadySetAreKept(t *testing.T) {
	for current, want := range map[string]string{
		"":                                  "atexit_sleep_ms=0",
		"  ":                                "atexit_sleep_ms=0",
		"halt_on_error=1 log_path=/tmp/r":   "halt_on_error=1 log_path=/tmp/r atexit_sleep_ms=0",
		"atexit_sleep_ms=5000":              "atexit_sleep_ms=5000 atexit_sleep_ms=0",
		"halt_on_error=1 atexit_sleep_ms=0": "halt_on_error=1 atexit_sleep_ms=0",
	} {
		if got := Value(current); got != want {
			t.Errorf("Value(%q) = %q, want %q", current, got, want)
		}
	}
}

// The property the package exists for, measured: this binary re-executed as a
// helper exits 0 without the race runtime's one-second pause. Without -race
// there is no pause to remove, and the test only shows the helper runs.
func TestAStartedProcessExitsWithoutTheRacePause(t *testing.T) {
	if os.Getenv(helperRole) != "" {
		os.Exit(0)
	}
	// Best of three: one slow start on a loaded machine is not the pause.
	fastest := time.Hour
	for range 3 {
		helper := exec.Command(os.Args[0], "-test.run=^TestAStartedProcessExitsWithoutTheRacePause$")
		helper.Env = append(os.Environ(), helperRole+"=1")
		started := time.Now()
		if output, err := helper.CombinedOutput(); err != nil {
			t.Fatalf("helper: %v\n%s", err, output)
		}
		fastest = min(fastest, time.Since(started))
	}
	t.Logf("race-built: %v; the helper's fastest exit took %v", raceBuilt, fastest)
	if raceBuilt && fastest >= 900*time.Millisecond {
		t.Fatalf("a race-built helper took %v to exit 0: it still sleeps its second", fastest)
	}
}
