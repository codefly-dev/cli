package run

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPlaygroundPreparesAndRunsInDeclaredDirectories(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	for _, dir := range []string{"playground", "web"} {
		require.NoError(t, os.Mkdir(dir, 0755))
	}
	require.NoError(t, os.WriteFile("playground.codefly.yaml", []byte("workspace: playground\nenvironment: local\nservices: [authority/edge, notes/web]\nfrontends: [{directory: web, scripts: [build], artifact: bundle}]\n"), 0644))
	t.Setenv("TRACE", filepath.Join(root, "trace"))
	t.Setenv("PATH", root+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range []string{"codefly", "npm"} {
		require.NoError(t, os.WriteFile(name, []byte("#!/bin/sh\necho \"\u0024{PWD##*/} \u0024{0##*/} \u0024*\" >> \"\u0024TRACE\"\n"), 0755))
	}
	cmd := func(args ...string) error {
		c := newPlaygroundCmd(func() (string, error) { return filepath.Join(root, "codefly"), nil })
		c.SetArgs(args)
		return c.Execute()
	}
	require.Error(t, cmd())
	require.NoError(t, os.WriteFile("web/bundle", nil, 0644))
	require.NoError(t, os.Remove("trace"))
	require.NoError(t, cmd("--naming-scope", "demo", "--", "--headless"))
	trace, err := os.ReadFile("trace")
	require.NoError(t, err)
	require.Equal(t, "playground codefly generate runnable-bindings --env local\nweb npm ci --no-audit --no-fund\nweb npm run -- build\nplayground codefly run service authority/edge notes/web --env local --naming-scope demo --headless\n", string(trace))
}
