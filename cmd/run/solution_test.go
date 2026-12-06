package run

import (
	"testing"
	"time"

	"github.com/spf13/cobra"
)

// The solution verb delegates to runServiceCommand, so every shared lifecycle
// flag must be registered on SolutionCmd and described identically to its
// ServiceCmd twin. This covers the port-isolation controls and the readiness
// deadline that bounds the delegated run.
func TestSolutionCommandExposesSharedRunFlags(t *testing.T) {
	for _, name := range []string{"naming-scope", "temporary-ports", "readiness-timeout"} {
		solutionFlag := SolutionCmd.Flags().Lookup(name)
		if solutionFlag == nil {
			t.Fatalf("run solution has no --%s flag", name)
		}
		serviceFlag := ServiceCmd.Flags().Lookup(name)
		if serviceFlag == nil {
			t.Fatalf("run service has no --%s flag", name)
		}
		if solutionFlag.Usage != serviceFlag.Usage {
			t.Fatalf("--%s help diverges: solution=%q service=%q", name, solutionFlag.Usage, serviceFlag.Usage)
		}
	}
}

func TestReadinessTimeoutBelongsToEachRunCommand(t *testing.T) {
	for _, tc := range []struct {
		cmd  *cobra.Command
		want time.Duration
	}{
		{ServiceCmd, 5 * time.Minute},
		{SolutionCmd, 5 * time.Minute},
		{WorkspaceCmd, 10 * time.Minute},
	} {
		got, err := tc.cmd.Flags().GetDuration("readiness-timeout")
		if err != nil || got != tc.want {
			t.Fatalf("%s readiness timeout = %v, %v; want %v", tc.cmd.Name(), got, err, tc.want)
		}
	}
	flag := ServiceCmd.Flags().Lookup("readiness-timeout")
	old := flag.Value.String()
	t.Cleanup(func() { _ = flag.Value.Set(old) })
	if err := flag.Value.Set("37m"); err != nil {
		t.Fatal(err)
	}
	got, err := WorkspaceCmd.Flags().GetDuration("readiness-timeout")
	if err != nil || got != 10*time.Minute {
		t.Fatalf("service timeout override changed workspace timeout to %v, %v", got, err)
	}
}

// A solution runs on the platform it composes: the entry is the root and every
// other root of the composition (what `run workspace` boots) is a co-root, so
// the modules the solution consumes come up with it instead of the entry
// starting beside nothing it names.
func TestSolutionRunSeedsTheCompositionAsCoRoots(t *testing.T) {
	args := solutionRunArgs("quill/backend", []string{"saas/frontend", "quill/backend", "sidekick/chat", "documents/documents", "sidekick/chat"})
	want := []string{"quill/backend", "saas/frontend", "sidekick/chat", "documents/documents"}
	if len(args) != len(want) {
		t.Fatalf("args = %v, want %v", args, want)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("args = %v, want %v", args, want)
		}
	}
}
