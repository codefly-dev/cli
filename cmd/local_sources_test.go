package cmd

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/codefly-dev/core/localsource"
	"github.com/stretchr/testify/require"
)

func TestLocalSourcesExecUsesUnpublishedGoCode(t *testing.T) {
	root := t.TempDir()
	// Nest the collection in a different worktree, just like the Runner cache.
	require.NoError(t, os.Mkdir(filepath.Join(root, ".git"), 0755))
	collection := filepath.Join(root, "collection")
	require.NoError(t, os.Mkdir(collection, 0755))
	checkout := func(name, program string) string {
		dir := filepath.Join(collection, name)
		require.NoError(t, os.Mkdir(dir, 0755))
		git := func(args ...string) {
			c := exec.CommandContext(t.Context(), "git", args...)
			c.Dir = dir
			out, err := c.CombinedOutput()
			require.NoError(t, err, "%s", out)
		}
		git("init", "-q", "-b", "feature/local")
		git("remote", "add", "origin", "https://github.com/local-test/"+name+".git")
		require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module github.com/local-test/"+name+"\n\ngo 1.25.0\n"), 0600))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "main.go"), []byte(program), 0600))
		git("add", ".")
		git("-c", "user.name=Local", "-c", "user.email=local@example.org", "-c", "commit.gpgsign=false", "commit", "-qm", "base")
		return dir
	}
	producer := checkout("quill", "package quill\nconst Value = \"published\"\n")
	consumer := checkout("directory", "//go:generate go run .\npackage main\nimport (\"fmt\"; \"github.com/local-test/quill\")\nfunc main(){fmt.Print(quill.Value)}\n")
	f := filepath.Join(consumer, "go.mod")
	require.NoError(t, os.WriteFile(f, []byte("module github.com/local-test/directory\ngo 1.25.0\nrequire github.com/local-test/quill v0.0.1\n"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(producer, "main.go"), []byte("package quill\nconst Value = \"unpublished edit\"\n"), 0600))
	selected, err := defaultSourceRoot(collection)
	require.NoError(t, err)
	require.Equal(t, collection, selected)
	selected, err = defaultSourceRoot(consumer)
	require.NoError(t, err)
	require.Equal(t, collection, selected)
	t.Setenv(localsource.RootEnv, collection)
	t.Setenv(localsource.BranchEnv, "feature/local")
	t.Setenv("GOPROXY", "off")
	t.Setenv("GOSUMDB", "off")
	t.Setenv("GOWORK", "off")
	cmd := newLocalSourcesCmd()
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"exec", "--dir", consumer, "--", "go", "run", "."})
	require.NoError(t, cmd.ExecuteContext(t.Context()), out.String())
	require.Equal(t, "unpublished edit", out.String())
	out.Reset()
	cmd.SetArgs([]string{"exec", "--dir", consumer, "--", "go", "generate", "."})
	require.NoError(t, cmd.ExecuteContext(t.Context()), out.String())
	require.Equal(t, "unpublished edit", out.String())
}

func TestLocalSourcesRejectsGoWorkspaceBypasses(t *testing.T) {
	t.Setenv("GOFLAGS", "")
	for _, args := range [][]string{
		{"go", "run", "github.com/example/tool@latest"},
		{"go", "install", "github.com/example/tool@latest"},
		{"go", "build", "-mod=vendor", "."},
		{"go", "build", "-mod", "vendor", "."},
		{"go", "build", "--mod=vendor", "."},
		{"go", "run", "-tags", "local", "github.com/example/tool@latest"},
		{"go", "build", "-modfile=another.mod", "."},
	} {
		require.Error(t, validateGoInvocation(args))
	}
	require.NoError(t, validateGoInvocation([]string{"go", "run", ".", "person@example.org"}))
}
