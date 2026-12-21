package cmd

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestDoctorAppsHelp(t *testing.T) {
	cmd := findCommand(t, "doctor", "apps")
	out, err := renderCommandHelp(cmd)
	require.NoError(t, err)
	for _, text := range []string{"--dir", "--json", "solution.apps.codefly.yaml", "view.json", "authoring only"} {
		require.Contains(t, out, text)
	}
}

func runDoctorApps(args ...string) (string, error) {
	cmd := newDoctorAppsCommand()
	var out bytes.Buffer
	cmd.SilenceErrors = true
	cmd.SetOut(&out)
	cmd.SetArgs(args)
	err := cmd.Execute()
	return out.String(), err
}

func TestDoctorAppsRequiresRoot(t *testing.T) {
	for _, args := range [][]string{{"--json"}, {"--json", "--dir", ""}} {
		out, err := runDoctorApps(args...)
		require.Error(t, err)
		require.JSONEq(t, `{"status":"fail","authoring_only":true,"error":"--dir requires a solution root"}`, out)
	}
	for _, args := range [][]string{{}, {"--dir", ""}, {"--dir", ".", "extra"}} {
		_, err := runDoctorApps(args...)
		require.Error(t, err)
	}
}

func TestDoctorAppsReportsOnlyDeclaredOperations(t *testing.T) {
	root := writeTestWorkspace(t, map[string]string{
		"solution.apps.codefly.yaml": `schema: codefly/solution-apps/v1
solution: catalog
apps:
  reader: [item.read, item.update]
  editor: [item.read, item.update]
`,
		"apps/reader/app.codefly.yaml": `kind: app
name: reader
solution: catalog
operations: [item.read]
ui: ./ui
`,
		"apps/reader/ui/view.json": `{"title":"Items","actions":[{"label":"Read","operation":"item.read"}]}`,
		"apps/editor/app.codefly.yaml": `kind: app
name: editor
solution: catalog
operations: [item.read, item.update]
ui: ./ui
`,
		"apps/editor/ui/view.json": `{"title":"Edit items","actions":[{"label":"Read","operation":"item.read"},{"label":"Update","operation":"item.update"}]}`,
	})
	before := snapshotTree(t, root)
	out, err := runDoctorApps("--dir", root)
	require.NoError(t, err)
	require.Contains(t, out, "catalog")
	require.Contains(t, out, "authoring only")
	require.Contains(t, out, "no runtime permissions granted")
	require.Contains(t, out, "editor  item.read, item.update\n  reader  item.read\n")

	out, err = runDoctorApps("--dir", root, "--json")
	require.NoError(t, err)
	require.JSONEq(t, `{
		"status":"ok", "authoring_only":true, "solution":"catalog",
		"apps":[
			{"kind":"app","name":"editor","solution":"catalog","operations":["item.read","item.update"],"ui":"./ui"},
			{"kind":"app","name":"reader","solution":"catalog","operations":["item.read"],"ui":"./ui"}
		]
	}`, out)
	out, err = runDoctorApps("--dir", root, "--roles")
	require.NoError(t, err)
	require.Contains(t, out, "catalog.editor.user, catalog.editor.admin, catalog.reader.user, catalog.reader.admin")
	out, err = runDoctorApps("--dir", root, "--roles", "--json")
	require.NoError(t, err)
	var report struct {
		Roles []string `json:"roles"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Equal(t, []string{"catalog.editor.user", "catalog.editor.admin", "catalog.reader.user", "catalog.reader.admin"}, report.Roles)
	require.Equal(t, before, snapshotTree(t, root))

	writeFileUnder(t, root, "solution.apps.codefly.yaml", `schema: codefly/solution-apps/v1
solution: catalog
apps:
  reader: [item.read]
  editor: [item.read]
`)
	out, err = runDoctorApps("--dir", root)
	require.ErrorContains(t, err, "item.update")
	require.ErrorContains(t, err, "apps/editor")
	require.True(t, ShouldRenderError(err))
	require.Empty(t, out)
}

func TestDoctorAppsMissingDeclaration(t *testing.T) {
	out, err := runDoctorApps("--dir", t.TempDir(), "--json")
	require.ErrorContains(t, err, "solution.apps.codefly.yaml")
	require.NotZero(t, ExitCode(err))
	require.False(t, ShouldRenderError(err))
	var report map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &report))
	require.Equal(t, "fail", report["status"])
	require.Equal(t, true, report["authoring_only"])
	require.Equal(t, err.Error(), report["error"])
	require.NotContains(t, report, "apps")
}
