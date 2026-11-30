package provider

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestCommandTree(t *testing.T) {
	require.Equal(t, CommandName, Cmd.Name())

	var names []string
	for _, sub := range Cmd.Commands() {
		names = append(names, sub.Name())
	}
	sort.Strings(names)
	require.Equal(t, []string{
		"apply", "destroy", "disconnect", "doctor", "import", "list", "plan", "setup",
	}, names, "the eight provider subcommands must all be registered")
}

func TestEnvAndJSONFlagsPresent(t *testing.T) {
	for _, sub := range Cmd.Commands() {
		if sub.Name() == "apply" {
			continue // apply takes --plan, not --env
		}
		require.NotNilf(t, sub.Flags().Lookup("env"), "%s must accept --env", sub.Name())
		require.NotNilf(t, sub.Flags().Lookup("json"), "%s must accept --json", sub.Name())
	}
}

// The plan command refuses both modes together, before anything is loaded.
// Calling the error constructor alone would hold whatever the command did.
func TestPlanRejectsConflictingModes(t *testing.T) {
	// An empty directory: with one mode the command gets past the check and
	// fails on the missing workspace, never on a real one.
	t.Chdir(t.TempDir())
	set := func(validateOnly, refreshOnly string) {
		t.Helper()
		require.NoError(t, planCmd.Flags().Set("validate-only", validateOnly))
		require.NoError(t, planCmd.Flags().Set("refresh-only", refreshOnly))
	}
	t.Cleanup(func() { set("false", "false") })

	set("true", "true")
	err := planCmd.RunE(planCmd, []string{"binding"})
	require.ErrorContains(t, err, "--validate-only and --refresh-only are mutually exclusive")

	set("true", "false")
	err = planCmd.RunE(planCmd, []string{"binding"})
	require.Error(t, err)
	require.NotContains(t, err.Error(), "mutually exclusive", "one mode alone is not a conflict")
}

// Each subcommand owns its own env/json flags. With the earlier shared package
// globals, parsing one command's --json would have been observed by every other
// command in the same process; here it must not leak.
func TestFlagsAreScopedPerCommand(t *testing.T) {
	require.NoError(t, listCmd.ParseFlags([]string{"--schema", "--json", "--env", "staging"}))
	require.True(t, jsonOf(listCmd))
	require.Equal(t, "staging", envOf(listCmd))

	require.False(t, jsonOf(doctorCmd), "doctor must not observe list's --json")
	require.Equal(t, "local", envOf(doctorCmd), "doctor must keep its own --env default")
	require.False(t, jsonOf(setupCmd), "setup must not observe list's --json")
}
