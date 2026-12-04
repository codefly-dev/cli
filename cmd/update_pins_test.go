package cmd

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/cli/pkg/composition"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

func TestUpdatePinsOnComposedWorkspace(t *testing.T) {
	t.Setenv("CODEFLY_HOME", t.TempDir())
	t.Setenv(composition.ModuleCacheEnv, t.TempDir())
	// TestMain disables remote lookups. Restore the real implementation for
	// this case, where Git routes the only source to a local test repository.
	previous := readSourceHead
	readSourceHead = composition.ReadSourceHead
	t.Cleanup(func() { readSourceHead = previous })
	source, commits := currencySource(t)
	// Both source names are distinct real git remotes from the command's
	// perspective, backed by one test repository. No network or credentials.
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url."+source+".insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/owner/test.git")
	repo := strings.TrimPrefix(source, "file://")
	// Publish the imported workspace at both tips used in the scenario.
	imported := "name: platform\nlayout: modules\nworkspaces:\n  - {name: base, source: owner/test, version: v1.2.0, workspace: nested}\nmodules:\n  - {name: child, source: owner/test, version: 1.0.0}\n"
	require.NoError(t, os.WriteFile(filepath.Join(repo, resources.WorkspaceConfigurationName), []byte(imported), 0644))
	git := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=QA", "-c", "user.email=qa@example.org", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
		b, e := c.CombinedOutput()
		require.NoError(t, e, string(b))
		return strings.TrimSpace(string(b))
	}
	nested := filepath.Join(repo, "nested")
	require.NoError(t, os.Mkdir(nested, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(nested, resources.WorkspaceConfigurationName), []byte("name: base\nlayout: modules\n"), 0o644))
	git("add", "nested", resources.WorkspaceConfigurationName)
	git("commit", "-qm", "platform")
	git("tag", "v1.2.0")
	git("commit", "--allow-empty", "-qm", "next")
	git("tag", "v1.3.0")
	tip := git("rev-parse", "HEAD")
	manifest := fmt.Sprintf(`# price in €; leave all comments in place
name: product
layout: modules
workspaces:
  - {name: platform, source: owner/test, version: '1.2.0'} # keep quotes
modules:
  - {name: own, source: owner/test, version: "%s"} # commit style
  - {name: held, source: owner/test, version: "1.0.0"}
solutions:
  - {name: app, source: owner/test, version: v1.1.0}
pin-holds:
  - {name: held, pin: "1.0.0", reason: awaiting QA, until: "2999-01-01"}
`, commits[0])
	dir := writeTestWorkspace(t, map[string]string{resources.WorkspaceConfigurationName: manifest})
	ctx := composition.WithWorkspaceResolver(t.Context())
	var out bytes.Buffer
	get := func() string {
		b, err := os.ReadFile(filepath.Join(dir, resources.WorkspaceConfigurationName))
		require.NoError(t, err)
		return string(b)
	}
	require.NoError(t, updatePins(ctx, dir, true, &out))
	require.Contains(t, out.String(), "child (declared by workspace platform)")
	require.Contains(t, out.String(), "workspace base (declared by workspace platform)")
	require.Contains(t, out.String(), "held at 1.0.0")
	require.Equal(t, manifest, get())
	require.NoFileExists(t, filepath.Join(dir, resources.CodeflyDir(), "update-pins.lock"))
	require.NoError(t, updatePins(ctx, dir, false, &out))
	expect := strings.NewReplacer("'1.2.0'", "'1.3.0'", commits[0], tip, "version: v1.1.0", "version: v1.3.0").Replace(manifest)
	require.Equal(t, expect, get())
	ws, err := resources.LoadWorkspaceFromDir(ctx, dir)
	require.NoError(t, err)
	bytesInChild, err := os.ReadFile(filepath.Join(ws.ComposedWorkspaces()[0].Dir(), resources.WorkspaceConfigurationName))
	require.NoError(t, err)
	require.Equal(t, imported, string(bytesInChild))
	out.Reset()
	require.NoError(t, updatePins(ctx, dir, false, &out))
	require.Contains(t, out.String(), "No directly owned pins")
}

func TestUpdatePinsRefusesAmbiguousOrUnverifiedSelectionsAtomically(t *testing.T) {
	t.Setenv("CODEFLY_HOME", t.TempDir())
	for _, tc := range []struct {
		name, selector string
		readErr        error
		extra          string
	}{
		{"incompatible range", "~1.0.0", nil, ""},
		{"invalid commit", "deadbeef", nil, ""},
		{"unreadable source", "1.0.0", fmt.Errorf("offline"), ""},
		{"malformed hold", "1.0.0", nil, "pin-holds:\n  - {name: saas, pin: '1.0.0', until: '2999-01-01'}\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stubSource(t, &composition.SourceHead{Branch: "main", Tip: strings.Repeat("a", 40), Tags: []string{"v2.0.0"}}, tc.readErr)
			raw := fmt.Sprintf(currencyWorkspace, tc.selector, tc.extra) + "solutions:\n  - {name: app, source: owner/app, version: 1.0.0}\n"
			dir := writeTestWorkspace(t, map[string]string{resources.WorkspaceConfigurationName: raw})
			var out bytes.Buffer
			require.Error(t, updatePins(context.Background(), dir, false, &out))
			data, err := os.ReadFile(filepath.Join(dir, resources.WorkspaceConfigurationName))
			require.NoError(t, err)
			require.Equal(t, raw, string(data))
		})
	}
}

func TestUpdatePinsCommandHelp(t *testing.T) {
	cmd, rest, err := RootCmd.Find([]string{"update", "pins"})
	require.NoError(t, err)
	require.Empty(t, rest)
	require.Equal(t, "codefly update pins", cmd.CommandPath())
	require.NotNil(t, cmd.Flags().Lookup("dry-run"))
}

func TestUpdatePinsEditsOnlyTheLiteralToken(t *testing.T) {
	const raw = "name: demo\r\nmodules: [{name: café, source: team/a, version: '1.0.0'}, {name: b, source: team/b, version: \"1.0.0\"}] # versions\r\n"
	updates := map[pinField]string{
		{"modules", "café", "team/a", "1.0.0"}: "1.20.0",
		{"modules", "b", "team/b", "1.0.0"}:    "2.0.0",
	}
	got, err := editPinFields([]byte(raw), updates)
	require.NoError(t, err)
	require.Equal(t, strings.NewReplacer("'1.0.0'", "'1.20.0'", "\"1.0.0\"", "\"2.0.0\"").Replace(raw), string(got))
	linked := strings.Replace(raw, "'1.0.0'", "&shared '1.0.0'", 1) + "other: *shared\r\n"
	_, err = editPinFields([]byte(linked), updates)
	require.ErrorContains(t, err, "unanchored")
}

func TestUpdatePinsKeepsConcurrentManifestChanges(t *testing.T) {
	raw := fmt.Sprintf(currencyWorkspace, "0.1.0", "")
	dir := writeTestWorkspace(t, map[string]string{resources.WorkspaceConfigurationName: raw})
	path := filepath.Join(dir, resources.WorkspaceConfigurationName)
	concurrent := raw + "# another editor finished during discovery\n"
	previous := readSourceHead
	readSourceHead = func(context.Context, string) (*composition.SourceHead, error) {
		err := os.WriteFile(path, []byte(concurrent), 0o644)
		return &composition.SourceHead{Branch: "main", Tip: strings.Repeat("a", 40), Tags: []string{"v1.0.0"}}, err
	}
	t.Cleanup(func() { readSourceHead = previous })
	var out bytes.Buffer
	require.ErrorContains(t, updatePins(t.Context(), dir, false, &out), "changed while resolving pins")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, concurrent, string(data))
}
