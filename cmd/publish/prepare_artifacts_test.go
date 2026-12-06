package publish_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/cli/cmd/publish"
	"github.com/stretchr/testify/require"
)

func prepareFixture(t *testing.T, script string) (*publish.Engine, string) {
	t.Helper()
	dir := t.TempDir()
	origin := initBareGitRepo(t, dir)
	writeManifest(t, dir, "agent.codefly.yaml", "0.1.0")
	require.NoError(t, os.WriteFile(filepath.Join(dir, "prepare"), []byte("#!/bin/sh\nset -eu\n"+script), 0755))
	require.NoError(t, addAndCommit(dir, ".", "add release inputs"))
	require.NoError(t, runGit(dir, "push", "origin", "main"))
	m, err := publish.Detect(dir)
	require.NoError(t, err)
	return &publish.Engine{Manifest: m, BumpType: "patch", WorkDir: dir, PrepareWith: "prepare"}, origin
}

func TestReleasePreparesArtifactsFromVersionedSource(t *testing.T) {
	e, origin := prepareFixture(t, `test "$PWD" != "$OWNER_CHECKOUT"
test "$1" = v0.1.1
git show HEAD:agent.codefly.yaml | grep '0.1.1'
git rev-parse HEAD > provenance
printf 'PK\000\001' > client.tgz
git rm seed.txt
git add provenance client.tgz
`)
	t.Setenv("OWNER_CHECKOUT", e.WorkDir)
	e.DryRun = true
	_, err := e.Release(context.Background())
	require.NoError(t, err)
	require.NoFileExists(t, filepath.Join(e.WorkDir, "client.tgz"))
	e.DryRun = false
	e.BeforeCommit = func(context.Context, string) error {
		contents, err := os.ReadFile(filepath.Join(e.WorkDir, "client.tgz"))
		require.NoError(t, err)
		require.Equal(t, []byte{'P', 'K', 0, 1}, contents)
		return nil
	}
	_, err = e.Release(context.Background())
	require.NoError(t, err)
	git := func(args ...string) string {
		out, err := exec.Command("git", append([]string{"-C", origin}, args...)...).Output()
		require.NoError(t, err)
		return strings.TrimSpace(string(out))
	}
	require.Equal(t, git("rev-parse", "v0.1.1^"), git("show", "v0.1.1:provenance"))
	require.Equal(t, "client.tgz", git("ls-tree", "--name-only", "v0.1.1", "client.tgz"))
	require.Empty(t, git("ls-tree", "--name-only", "v0.1.1", "seed.txt"))
}

func TestReleaseRefusesUnstagedPreparation(t *testing.T) {
	e, origin := prepareFixture(t, "touch forgotten.tgz\n")
	_, err := e.Release(context.Background())
	require.ErrorContains(t, err, "unstaged")
	for _, repo := range []string{e.WorkDir, origin} {
		out, err := exec.Command("git", "-C", repo, "show", "HEAD:agent.codefly.yaml").Output()
		require.NoError(t, err)
		require.Equal(t, "version: 0.1.0\n", string(out))
	}
	require.NoFileExists(t, filepath.Join(e.WorkDir, "forgotten.tgz"))
}

func TestReleaseValidatesPreparationDuringDryRun(t *testing.T) {
	e, _ := prepareFixture(t, "exit 22\n")
	e.DryRun = true
	for _, path := range []string{"missing", "../prepare", "seed.txt"} {
		e.PrepareWith = path
		_, err := e.Release(context.Background())
		require.ErrorContains(t, err, "--prepare-with")
	}
}
