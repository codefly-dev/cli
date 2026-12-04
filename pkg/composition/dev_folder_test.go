package composition

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/core/resources"

	"github.com/stretchr/testify/require"
)

func TestDevFolderRoundTrip(t *testing.T) {
	root := t.TempDir()
	source := filepath.Join(root, "solutions")
	require.NoError(t, os.Mkdir(source, 0755))
	remote := filepath.Join(root, "upstream.git")
	runGit(t, root, "init", "--bare", remote)
	runGit(t, source, "init")
	runGit(t, source, "remote", "add", "origin", remote)
	ws := filepath.Join(source, "playground")
	require.NoError(t, os.Mkdir(ws, 0755))
	require.NoError(t, os.WriteFile(filepath.Join(ws, "workspace.codefly.yaml"), []byte("name: playground\nlayout: modules\n"), 0644))
	commit := func(repo string) {
		runGit(t, repo, "add", ".")
		runGit(t, repo, "-c", "user.name=Tester", "-c", "user.email=t@example.org", "commit", "-m", "change")
	}
	commit(source)
	dest := filepath.Join(root, "nested", "dev")
	gathered, err := GatherDevFolder(t.Context(), ws, dest)
	require.NoError(t, err)
	require.FileExists(t, filepath.Join(gathered, "workspace.codefly.yaml"))
	require.NoError(t, os.WriteFile(filepath.Join(gathered, "edit"), []byte("test"), 0644))
	again, err := GatherDevFolder(t.Context(), ws, dest)
	require.NoError(t, err)
	require.Equal(t, gathered, again)
	var out bytes.Buffer
	require.NoError(t, InspectDevFolder(t.Context(), gathered, "", &out))
	require.Contains(t, out.String(), "edit")
	commit(gathered)
	require.NoError(t, InspectDevFolder(t.Context(), gathered, "feature/demo", &out))
	head, err := devGit(t.Context(), remote, "rev-parse", "refs/heads/feature/demo")
	require.NoError(t, err)
	local, err := devGit(t.Context(), gathered, "rev-parse", "HEAD")
	require.NoError(t, err)
	require.Equal(t, local, head)
	oldBase, err := devGit(t.Context(), source, "rev-parse", "HEAD")
	require.NoError(t, err)
	// An invalid new manifest would fail workspace loading if gather reached staging.
	require.NoError(t, os.WriteFile(filepath.Join(ws, "workspace.codefly.yaml"), []byte("["), 0644))
	commit(source)
	newBase, err := devGit(t.Context(), source, "rev-parse", "HEAD")
	require.NoError(t, err)
	trace := filepath.Join(root, "git-trace")
	t.Setenv("GIT_TRACE", trace)
	_, err = GatherDevFolder(t.Context(), ws, dest)
	require.ErrorContains(t, err, oldBase)
	require.ErrorContains(t, err, newBase)
	require.ErrorContains(t, err, "codefly dev status")
	_, err = GatherDevFolder(t.Context(), ws, remote)
	require.ErrorContains(t, err, "destination already exists")
	log, err := os.ReadFile(trace)
	require.NoError(t, err)
	require.NotContains(t, string(log), "git clone")

}

func TestDevFolderImportedModulesShareOneEditableCheckout(t *testing.T) {
	area, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	t.Setenv(ModuleCacheEnv, filepath.Join(area, "cache"))
	upstream := filepath.Join(area, "upstream")
	require.NoError(t, os.Mkdir(upstream, 0755))
	t.Setenv("GIT_CONFIG_COUNT", "1")
	t.Setenv("GIT_CONFIG_KEY_0", "url.file://"+upstream+"/.insteadOf")
	t.Setenv("GIT_CONFIG_VALUE_0", "https://github.com/example/")
	makeRepo := func(name string, files map[string]string) string {
		dir := filepath.Join(upstream, name+".git")
		require.NoError(t, os.Mkdir(dir, 0755))
		runGit(t, dir, "init")
		for path, body := range files {
			file := filepath.Join(dir, path)
			require.NoError(t, os.MkdirAll(filepath.Dir(file), 0755))
			require.NoError(t, os.WriteFile(file, []byte(body), 0644))
		}
		runGit(t, dir, "add", ".")
		runGit(t, dir, "-c", "user.name=Tester", "-c", "user.email=t@example.org", "commit", "-m", "fixture")
		runGit(t, dir, "-c", "tag.gpgSign=false", "tag", "--no-sign", "v1.0.0")
		return dir
	}
	modules := makeRepo("modules", map[string]string{"one/module.codefly.yaml": "name: one\n", "two/module.codefly.yaml": "name: two\n"})
	// Leave a real commit object in the server that no advertised ref reaches.
	runGit(t, modules, "checkout", "--detach")
	runGit(t, modules, "-c", "user.name=Tester", "-c", "user.email=t@example.org", "commit", "--allow-empty", "-m", "only reachable by SHA")
	pin, err := devGit(t.Context(), modules, "rev-parse", "HEAD")
	require.NoError(t, err)
	runGit(t, modules, "checkout", "-")
	makeRepo("platform", map[string]string{"workspace.codefly.yaml": "name: platform\nlayout: modules\nmodules:\n  - {name: one, source: example/modules, module: one, version: " + pin + "}\n  - {name: two, source: example/modules, module: two, version: " + pin + "}\n"})
	src := makeRepo("app", map[string]string{"workspace.codefly.yaml": "name: app\nlayout: modules\nworkspaces:\n  - {name: platform, source: example/platform, version: 1.0.0}\n"})
	runGit(t, src, "remote", "add", "origin", "https://github.com/example/app.git")
	gathered, err := GatherDevFolder(t.Context(), src, filepath.Join(area, "dev"))
	require.NoError(t, err)
	_, f, err := readDevFolder(gathered)
	require.NoError(t, err)
	require.Len(t, f.Repositories, 3)
	overlay, err := resources.LoadLocalOverlay(t.Context(), gathered)
	require.NoError(t, err)
	for _, name := range []string{"one", "two"} {
		require.FileExists(t, filepath.Join(gathered, overlay.Resolve[name].Path, "module.codefly.yaml"))
	}
	// A broken record in the caller's directory must not affect this load.
	unrelated := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(unrelated, devRecord), []byte("invalid"), 0600))
	t.Chdir(unrelated)
	ctx := WithWorkspaceResolver(t.Context())
	w, err := resources.LoadWorkspaceFromDir(ctx, gathered)
	require.NoError(t, err)
	require.Len(t, w.ComposedWorkspaces(), 1)
	require.Equal(t, filepath.Join(filepath.Dir(gathered), "platform"), w.ComposedWorkspaces()[0].Dir())
	require.Len(t, w.Modules, 2)
	for _, ref := range w.Modules {
		resolved, err := w.ResolveModule(ctx, ref)
		require.NoError(t, err)
		expected := filepath.Join(filepath.Dir(gathered), "modules", ref.Name)
		require.Equal(t, expected, filepath.Clean(resolved.Dir))
		sha, err := devGit(ctx, expected, "rev-parse", "HEAD")
		require.NoError(t, err)
		require.Equal(t, pin, sha)
	}
	t.Chdir(gathered)
	ordinary, err := resources.LoadWorkspaceFromDir(ctx, src)
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(ordinary.ComposedWorkspaces()[0].Dir(), filepath.Join(area, "cache")+string(os.PathSeparator)))

	// Reject both invalid destinations and divergent history while allowing
	// the independent modules checkout to publish its commit.
	changedURL := filepath.Join(area, "unexpected.git")
	runGit(t, area, "init", "--bare", changedURL)
	runGit(t, gathered, "remote", "set-url", "--push", "origin", changedURL)
	for _, repo := range f.Repositories {
		dir := filepath.Join(filepath.Dir(gathered), repo.Directory)
		if repo.Directory == "platform" {
			runGit(t, dir, "checkout", "--orphan", "unrelated")
		}
		runGit(t, dir, "-c", "user.name=Tester", "-c", "user.email=t@example.org", "commit", "--allow-empty", "-m", "edit")
	}
	var out bytes.Buffer
	err = InspectDevFolder(ctx, gathered, "feature/check", &out)
	require.ErrorContains(t, err, "push destination changed")
	require.ErrorContains(t, err, "merge-base")
	require.Contains(t, out.String(), "Pushed modules")
	for _, remote := range []string{changedURL, src, filepath.Join(upstream, "platform.git")} {
		_, err = devGit(ctx, remote, "show-ref", "--verify", "refs/heads/feature/check")
		require.Error(t, err)
	}
	pushed, err := devGit(ctx, modules, "rev-parse", "refs/heads/feature/check")
	require.NoError(t, err)
	want, err := devGit(ctx, filepath.Join(filepath.Dir(gathered), "modules"), "rev-parse", "HEAD")
	require.NoError(t, err)
	require.Equal(t, want, pushed)
}
