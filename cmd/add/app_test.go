package add

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/codefly-dev/cli/pkg/solutionshape"
	"github.com/codefly-dev/core/solution/manifest"
	"github.com/stretchr/testify/require"
)

func appFixture(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	docs := documentsByName(t, "field-notes", nil)
	docs["module.codefly.yaml"] = []byte("kind: module\nname: field-notes\nservice-entry: backend\nservices:\n  - name: backend\n  - name: web\n")
	for path, data := range docs {
		file := filepath.Join(dir, path)
		require.NoError(t, os.MkdirAll(filepath.Dir(file), 0755))
		require.NoError(t, os.WriteFile(file, data, 0644))
	}
	return dir
}

func addApp(dir string, args ...string) (string, error) {
	cmd := NewAppCommand()
	var out bytes.Buffer
	cmd.SilenceUsage = true
	cmd.SilenceErrors = true
	cmd.SetOut(&out)
	cmd.SetArgs(append([]string{"--dir", dir}, args...))
	err := cmd.Execute()
	return out.String(), err
}

func TestAddAppToScaffold(t *testing.T) {
	dir := appFixture(t)
	out, err := addApp(dir, "review-log", "--operation", "item.read", "--operation", "item.list")
	require.NoError(t, err)
	require.Contains(t, out, "field-notes.review-log.user, field-notes.review-log.admin")
	require.NoFileExists(t, filepath.Join(dir, "solution.app-bindings.codefly.yaml"))
	index := filepath.Join(dir, appIndex)
	data, err := os.ReadFile(index)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(index, append([]byte("# preserve my approvals\n"), data...), 0644))
	_, err = addApp(dir, "reader", "--operation", "item.read")
	require.NoError(t, err)
	data, err = os.ReadFile(index)
	require.NoError(t, err)
	require.Contains(t, string(data), "# preserve my approvals")
	set, err := manifest.LoadApps(dir)
	require.NoError(t, err)
	require.Len(t, set.Apps, 2)
	require.Equal(t, []string{"item.read", "item.list"}, set.Apps[1].Operations)
	require.NoError(t, solutionshape.CheckAppOwner(dir, set.Solution))
	require.Error(t, solutionshape.CheckAppOwner(dir, "another"))
	for _, args := range [][]string{{"reader", "--operation", "item.write"}, {"../escape", "--operation", "item.read"}, {"reader.admin", "--operation", "item.read"}, {"app"}, {"app", "--operation", "Invalid"}, {"app", "--operation", "item.list", "--operation", "item.list"}} {
		_, err = addApp(dir, args...)
		require.Error(t, err, "%v", args)
		after, err := os.ReadFile(index)
		require.NoError(t, err)
		require.Equal(t, data, after)
	}
	require.NoDirExists(t, filepath.Join(dir, "apps", "app"))
	require.NoDirExists(t, filepath.Join(dir, ".codefly-add-app"))
}

func TestAddAppRequiresSolutionAndLocalSources(t *testing.T) {
	dir := appFixture(t)
	run := func(dir string) {
		_, err := addApp(dir, "reader", "--operation", "item.read")
		require.Error(t, err)
		require.NoFileExists(t, filepath.Join(dir, appIndex))
	}
	run(t.TempDir())
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(dir, "apps")))
	run(dir)
	require.NoDirExists(t, filepath.Join(outside, "reader"))
	dir = appFixture(t)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "module.codefly.yaml"), []byte("kind: module\nname: another\n"), 0644))
	run(dir)
}

func TestSolutionAppFlags(t *testing.T) {
	require.NoError(t, (appOptions{}).preflight("field-notes"))
	require.NoError(t, (appOptions{name: "reader", operations: []string{"item.read"}}).preflight("field-notes"))
	require.Error(t, (appOptions{name: "reader.admin", operations: []string{"item.read"}}).preflight("field-notes"))
	require.Error(t, (appOptions{name: "reader", operations: []string{"*"}}).preflight("field-notes"))
	require.NotNil(t, SolutionCmd.Flags().Lookup("app"))
	require.NotNil(t, SolutionCmd.Flags().Lookup("operation"))
	require.Error(t, (appOptions{operations: []string{"item.read"}}).validate())
	require.Error(t, (appOptions{name: "reader"}).validate())
}

func TestPublishIndexDetectsConcurrentWriter(t *testing.T) {
	dir := t.TempDir()
	index := filepath.Join(dir, appIndex)
	staged := filepath.Join(dir, "staged")
	require.NoError(t, os.WriteFile(index, []byte("author"), 0644))
	require.NoError(t, os.WriteFile(staged, []byte("candidate"), 0644))
	for _, previous := range [][]byte{nil, []byte("old")} {
		require.Error(t, publishIndex(index, staged, previous))
		data, err := os.ReadFile(index)
		require.NoError(t, err)
		require.Equal(t, "author", string(data))
	}
}

func TestAddAppChecksCombinedLimitBeforePublishing(t *testing.T) {
	dir := appFixture(t)
	_, err := addApp(dir, "reader", "--operation", "item.list")
	require.NoError(t, err)
	path := filepath.Join(dir, appIndex)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	data = append(append([]byte("#"), bytes.Repeat([]byte("x"), (256<<10)-len(data)-4)...), append([]byte("\n"), data...)...)
	require.NoError(t, os.WriteFile(path, data, 0644))
	_, err = manifest.LoadApps(dir)
	require.NoError(t, err)
	_, err = addApp(dir, "writer", "--operation", "item.write")
	require.ErrorContains(t, err, "combined app declarations")
	require.NoDirExists(t, filepath.Join(dir, "apps", "writer"))
	after, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, after)
}
