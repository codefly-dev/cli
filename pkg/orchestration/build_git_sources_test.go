package orchestration

import (
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/stretchr/testify/require"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

const (
	gitSourceURL = "https://git.example.com/team/lib.git"
	commitOne    = "1111111111111111111111111111111111111111"
)

func gitSourceRecipe(downloads ...*builderv1.GitSourceDownload) *builderv1.DockerBuildRecipe {
	return &builderv1.DockerBuildRecipe{Name: "app", GitSourceDownloads: downloads}
}

// gitSourceRepository writes a bare repository in the given object format with
// a file at two commits, and returns its file:// URL and the first commit,
// which is not a branch tip, so fetching it by id asks for an unadvertised
// commit.
func gitSourceRepository(t *testing.T, format string) (string, string) {
	t.Helper()
	work := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		command := exec.Command("git", args...)
		command.Dir = work
		command.Env = append(os.Environ(), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null",
			"GIT_AUTHOR_NAME=codefly", "GIT_AUTHOR_EMAIL=codefly@example.com",
			"GIT_COMMITTER_NAME=codefly", "GIT_COMMITTER_EMAIL=codefly@example.com")
		out, err := command.CombinedOutput()
		require.NoError(t, err, "git %s: %s", strings.Join(args, " "), out)
		return strings.TrimSpace(string(out))
	}
	git("init", "-q", "-b", "main", "--object-format="+format, ".")
	require.NoError(t, os.WriteFile(filepath.Join(work, "lib.txt"), []byte("locked\n"), 0o644))
	git("add", "lib.txt")
	git("commit", "-q", "-m", "the locked commit")
	locked := git("rev-parse", "HEAD")
	require.NoError(t, os.WriteFile(filepath.Join(work, "lib.txt"), []byte("later\n"), 0o644))
	git("commit", "-q", "-am", "a later commit")
	repository := filepath.Join(t.TempDir(), "lib.git")
	git("clone", "-q", "--bare", work, repository)
	return "file://" + repository, locked
}

// TestAGitSourceRecipeIsNotBuiltWithoutItsMirrors pins the refusal that keeps a
// declared source from silently falling back to a fetch inside the build.
func TestAGitSourceRecipeIsNotBuiltWithoutItsMirrors(t *testing.T) {
	recipe := gitSourceRecipe(&builderv1.GitSourceDownload{Repository: gitSourceURL, Commit: commitOne, MirrorContext: "gitsources"})
	require.True(t, recipeMissesGitSourceMirrors(recipe, nil))
	require.True(t, recipeMissesGitSourceMirrors(recipe, map[string]string{"gomodproxy": "/p"}))
	require.False(t, recipeMissesGitSourceMirrors(recipe, map[string]string{"gitsources": "/m"}))
	require.False(t, recipeMissesGitSourceMirrors(gitSourceRecipe(), nil))
}

// TestGitSourceMirrorsNormalizeLikeProxies pins the identity: a mirror path,
// fetched or not yet, reads as the placeholder, so the reuse decision can
// precede the fetch, and the mirror is passed as a named build context.
func TestGitSourceMirrorsNormalizeLikeProxies(t *testing.T) {
	recipe := gitSourceRecipe(&builderv1.GitSourceDownload{Repository: gitSourceURL, Commit: commitOne, MirrorContext: "gitsources"})
	none := resolvePrivateModuleBuild(func(string) (string, bool) { return "", false })
	normalized := func(contexts map[string]string) []string {
		args := append([]string{"buildx", "build"}, none.withProxies(contexts).buildxArgs(nil)...)
		return normalizedBuildxArgs(append(args, "/ws/api"), "/ws/api", "/ws/api/Dockerfile", contexts)
	}
	fetched := map[string]string{"gitsources": "/tmp/codefly-git-sources-1"}
	require.Contains(t, none.withProxies(fetched).buildxArgs(nil), "gitsources=/tmp/codefly-git-sources-1")
	require.Equal(t, normalized(fetched), normalized(placeholderProxies(recipe)))
}
