package run

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/codefly-dev/cli/pkg/orchestration"
	"github.com/codefly-dev/core/agents/manager"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/runners/recoveryscope"
	"github.com/stretchr/testify/require"
)

const runtimeSelectionProfiles = `run-profiles:
    built:
        runtime:
            by-agent:
                absent: container
`

// How a service runs is decided by the run: a flag for this invocation, or a
// named profile the workspace shares. The developer's preferences file is a
// standing default underneath both, and the launch context underneath that.
// Were the file to win, a profile named on the command line would silently not
// apply on the one machine that had ever pinned the service.
func TestTheRunSelectsAServiceRuntimeContextOverPreferences(t *testing.T) {
	useRunEnvironment(t, orchestration.LocalEnvironmentName)
	previousRuntime, previousProfile, previousFor := runtimeContext, profile, runtimeContextFor
	t.Cleanup(func() { runtimeContext, profile, runtimeContextFor = previousRuntime, previousProfile, previousFor })

	for _, tc := range []struct {
		name        string
		preferences string
		profile     string
		flags       []string
		want        string
	}{
		{name: "launch context alone", want: resources.RuntimeContextNative},
		{name: "preferences over the launch context", preferences: "runtime:\n    by-service:\n        api: nix\n", want: resources.RuntimeContextNix},
		{name: "preferences by module/service", preferences: "runtime:\n    by-service:\n        app/api: nix\n", want: resources.RuntimeContextNix},
		{name: "profile over preferences", preferences: "runtime:\n    by-service:\n        api: nix\n", profile: "built", want: resources.RuntimeContextContainer},
		{name: "flag by service", flags: []string{"app/api=container"}, want: resources.RuntimeContextContainer},
		{name: "flag by agent", flags: []string{"agent:absent=container"}, want: resources.RuntimeContextContainer},
		{name: "flag over the profile, by a bare name", profile: "built", flags: []string{"api=nix"}, want: resources.RuntimeContextNix},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
			t.Setenv(manager.AgentSourceEnv, "local")
			t.Setenv(recoveryscope.EnvironmentVariable, "")
			runtimeContext, profile, runtimeContextFor = resources.RuntimeContextNative, tc.profile, tc.flags

			root := t.TempDir()
			files := map[string]string{
				"workspace.codefly.yaml":                        recoveryWorkspaceYAML + runtimeSelectionProfiles,
				"modules/app/module.codefly.yaml":               recoveryModuleYAML,
				"modules/app/services/api/service.codefly.yaml": recoveryServiceYAML,
			}
			if tc.preferences != "" {
				files[resources.UserPreferencesFile] = tc.preferences
			}
			for rel, content := range files {
				path := filepath.Join(root, rel)
				require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
				require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			workspace, err := resources.LoadWorkspaceFromDir(ctx, root)
			require.NoError(t, err)
			module, err := workspace.LoadModuleFromName(ctx, "app")
			require.NoError(t, err)
			service, err := module.LoadServiceFromName(ctx, "api")
			require.NoError(t, err)

			flow, err := newRunFlow(ctx, workspace, module, service)
			require.NoError(t, err)
			require.Equal(t, tc.want, flow.ServiceRuntimeContext("app/api"))
			// Whether the run can reach Docker is decided over every selection,
			// the run's own included.
			require.Contains(t, flow.SelectableRuntimeContexts(), tc.want)
		})
	}
}

func TestRuntimeContextForRefusesWhatItCannotRead(t *testing.T) {
	for entry, want := range map[string]string{
		"api":                     "malformed",
		"=container":              "malformed",
		"api=":                    "malformed",
		"api=container,api=nix":   "twice",
		"agent:go=nix,agent:go=x": "twice",
	} {
		_, err := parseRuntimeContextFor(strings.Split(entry, ","))
		require.ErrorContains(t, err, want, entry)
	}
	selection, err := parseRuntimeContextFor([]string{" app/api = container ", "agent:go-grpc=container", ""})
	require.NoError(t, err)
	require.Equal(t, map[string]string{"app/api": "container"}, selection.ByService)
	require.Equal(t, map[string]string{"go-grpc": "container"}, selection.ByAgent)

	none, err := parseRuntimeContextFor(nil)
	require.NoError(t, err)
	require.Nil(t, none)
}

// A preferences file that names a context nothing runs in used to be logged
// and dropped, and the run went ahead on the launch context. The developer
// wrote the file to change how the run starts, so the run says it cannot read it.
func TestARunRefusesPreferencesItCannotApply(t *testing.T) {
	useRunEnvironment(t, orchestration.LocalEnvironmentName)
	previousRuntime, previousProfile, previousFor := runtimeContext, profile, runtimeContextFor
	t.Cleanup(func() { runtimeContext, profile, runtimeContextFor = previousRuntime, previousProfile, previousFor })
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	t.Setenv(manager.AgentSourceEnv, "local")
	t.Setenv(recoveryscope.EnvironmentVariable, "")
	runtimeContext, profile, runtimeContextFor = resources.RuntimeContextNative, "", nil

	workspace, module, service := loadRecoveryFixture(t, "runtime:\n    by-service:\n        api: docker\n")
	_, err := newRunFlow(t.Context(), workspace, module, service)
	require.ErrorContains(t, err, `unknown runtime context "docker"`)
	require.ErrorContains(t, err, resources.UserPreferencesFile)

	// An agent no service uses is refused too, by the run's own selection.
	workspace, module, service = loadRecoveryFixture(t, "")
	runtimeContextFor = []string{"agent:absnet=container"}
	_, err = newRunFlow(t.Context(), workspace, module, service)
	require.ErrorContains(t, err, `unknown agent "absnet"`)
}
