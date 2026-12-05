package usagelint

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/codefly-dev/core/agents/manager"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

func TestRunChecksSourceWithoutRuntime(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	t.Setenv(manager.AgentSourceEnv, "local")
	t.Setenv("TEST_SOURCE_USAGE", advertised(t))
	agent := &resources.Agent{Kind: resources.ServiceAgent, Publisher: "example.test", Name: "source-only", Version: "1.0.0"}
	binary, err := agent.Path(t.Context())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0o700))
	command := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../pkg/sourceworkspace/testdata/agent")
	command.Env = append(os.Environ(), "GOWORK=off")
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)

	service := &resources.Service{
		Name: "worker", Version: "0.0.0", Agent: agent,
		ServiceDependencies: []*resources.ServiceDependency{
			{Name: "upstream", Module: "external-module", Kind: resources.DependencyKindExternal},
		},
	}
	service.WithDir(t.TempDir())
	service.WithModule("app")
	require.NoError(t, service.Save(t.Context()))

	report, err := Run(t.Context(), &resources.Workspace{}, &resources.Module{Name: "app"}, service)
	require.NoError(t, err)
	require.Len(t, report.Owners, 1)
	require.Empty(t, report.Incomplete)
}

// A primitive can publish rules for its consumers without implementing Code.
// Its own service may still contain authored source, so reporting it clean or
// treating the missing RPC as the final result both lose that source.
func TestRunInspectsSourceWhenThePrimitiveHasNoAnalyzer(t *testing.T) {
	t.Setenv(resources.CodeflyHomeEnv, t.TempDir())
	t.Setenv(manager.AgentSourceEnv, "local")
	t.Setenv("TEST_SOURCE_USAGE", advertised(t))
	agent := &resources.Agent{Kind: resources.ServiceAgent, Publisher: "example.test", Name: "primitive", Version: "1.0.0"}
	binary, err := agent.Path(t.Context())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(binary), 0o700))
	command := exec.CommandContext(t.Context(), "go", "build", "-o", binary, "../../pkg/sourceworkspace/testdata/agent")
	command.Env = append(os.Environ(), "GOWORK=off")
	output, err := command.CombinedOutput()
	require.NoError(t, err, "%s", output)

	for _, tc := range []struct{ name, mode, sourceDir string }{
		{"absent", "absent", ""},
		{"unsupported", "unsupported", ""},
		{"declared source root", "absent", "source"},
		{"denied", "denied", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("TEST_SOURCE_USAGE_CODE", tc.mode)
			workspace := &resources.Workspace{Name: "example", Layout: resources.LayoutKindFlat}
			workspace.WithDir(t.TempDir())
			require.NoError(t, workspace.Save(t.Context()))
			root := filepath.Join(workspace.Dir(), "services", "store")
			require.NoError(t, os.MkdirAll(root, 0o700))
			service := &resources.Service{Name: "store", Version: "0.0.0", Agent: agent, Spec: map[string]any{}}
			if tc.sourceDir != "" {
				service.Spec["source-dir"] = tc.sourceDir
			}
			service.WithDir(root)
			service.WithModule("app")
			require.NoError(t, service.Save(t.Context()))
			require.NoError(t, os.Mkdir(filepath.Join(root, "code"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(root, "code", "main.go"), []byte("package main\nimport \"database/sql\"\nfunc main() { sql.Open(\"postgres\", \"\") }\n"), 0o600))
			wantPath := "code/main.go"
			if tc.sourceDir != "" {
				require.NoError(t, os.Mkdir(filepath.Join(root, tc.sourceDir), 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(root, tc.sourceDir, "selected.go"), []byte("package example\nimport \"database/sql\"\nfunc open() { sql.Open(\"postgres\", \"\") }\n"), 0o600))
				wantPath = "selected.go"
			}

			report, err := Run(t.Context(), workspace, &resources.Module{Name: "app"}, service)
			if tc.mode == "denied" {
				require.ErrorContains(t, err, "inspection denied")
				return
			}
			require.NoError(t, err)
			require.False(t, report.Unverified())
			require.Len(t, report.Findings, 1)
			require.Equal(t, wantPath, report.Findings[0].Path)
			require.Equal(t, "STORE-CONN-001", report.Findings[0].RuleID)
			require.Equal(t, 1, report.Errors)
		})
	}
}
