package composition

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/codefly-dev/cli/pkg/modulecache"
	"github.com/codefly-dev/core/localsource"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

const importedPlatformCommit = "5a8d5ffa0d1e2c3b4a5968778695a4b3c2d1e0f9"

// importingWorkspace writes a product workspace importing platform-base by
// source and commit pin, with platform-base already in the module cache at
// that pin — what a previous pull, or a module pin on the same source, leaves
// there. apps/web requires an interface platform/api implements.
func importingWorkspace(t *testing.T) string {
	t.Helper()
	cacheRoot := t.TempDir()
	t.Setenv(modulecache.Env, cacheRoot)
	core := filepath.Join(cacheRoot, "northwind", "platform-base", importedPlatformCommit)
	product := t.TempDir()
	agent := "agent:\n    kind: codefly:service\n    name: go\n    version: 0.0.67\n    publisher: codefly.dev\n"
	files := map[string]string{
		filepath.Join(core, "workspace.codefly.yaml"):                             "name: platform-base\nlayout: modules\nmodules:\n    - name: platform\n",
		filepath.Join(core, "modules/platform/module.codefly.yaml"):               "kind: module\nname: platform\nservices:\n    - name: api\ninterface:\n    endpoints:\n        - service: api\n          endpoint: grpc\n          visibility: public\n          implements:\n              - example.dev/widgets@1.2.0\n",
		filepath.Join(core, "modules/platform/services/api/service.codefly.yaml"): "kind: service\nname: api\nversion: 0.0.0\n" + agent + "endpoints:\n    - name: grpc\n      api: grpc\n",
		filepath.Join(product, "workspace.codefly.yaml"):                          "name: product\nlayout: modules\nworkspaces:\n    - name: platform-base\n      source: northwind/platform-base\n      version: " + importedPlatformCommit + "\nmodules:\n    - name: apps\n",
		filepath.Join(product, "modules/apps/module.codefly.yaml"):                "kind: module\nname: apps\nservices:\n    - name: web\n",
		filepath.Join(product, "modules/apps/services/web/service.codefly.yaml"):  "kind: service\nname: web\nversion: 0.0.0\n" + agent + "endpoints:\n    - name: http\n      api: http\nservice-dependencies:\n    - interface: example.dev/widgets@^1.1\n",
	}
	for path, content := range files {
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o600))
	}
	return product
}

// A `workspaces:` import naming a source and a commit pin resolves through the
// module cache a module pin uses, with no `path:` override, and the service
// loaded through that composition carries the binding the host hands its
// agent (ServiceIdentity.interface_bindings): the agent never has to compose
// the import itself.
func TestResolvedWorkspaceImportBindsTheServiceForItsAgent(t *testing.T) {
	product := importingWorkspace(t)
	ctx := WithWorkspaceResolver(context.Background())
	workspace, err := resources.LoadWorkspaceFromDir(ctx, product)
	require.NoError(t, err)
	web, err := workspace.LoadService(ctx, &resources.ServiceWithModule{Module: "apps", Name: "web"})
	require.NoError(t, err)
	supplied := web.InterfaceBindingsProto()
	require.NotNil(t, supplied, "the host's composition bound the import's provider")
	require.Len(t, supplied.Bindings, 1)
	require.Equal(t, "example.dev/widgets@^1.1", supplied.Bindings[0].Interface)
	require.Equal(t, "platform", supplied.Bindings[0].Module)
	require.Equal(t, "api", supplied.Bindings[0].Service)
	require.Equal(t, "grpc", supplied.Bindings[0].Endpoint)
}

// Without the resolver the import is genuinely unresolvable, and core's refusal
// stands: that is the sentence an agent process, which registers no resolver,
// reports when it loads the workspace itself.
func TestUnresolvedWorkspaceImportRequiresHostResolution(t *testing.T) {
	product := importingWorkspace(t)
	_, err := resources.LoadWorkspaceFromDir(context.Background(), product)
	require.ErrorContains(t, err, `workspace "platform-base" at northwind/platform-base@`+importedPlatformCommit+" requires host resolution")
}

func TestSelectedWorkspaceImportsBranchBeforePopulatedReleaseCache(t *testing.T) {
	product := importingWorkspace(t)
	selected := t.TempDir()
	module := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(selected, "workspace.codefly.yaml"), []byte("name: platform-base\nlayout: modules\nmodules:\n    - name: selected-module\n      source: northwind/producer\n      module: nested\n      version: 0.1.0\n"), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(module, "nested"), 0700))
	sel := &localsource.Selection{Root: t.TempDir(), Branch: "test", Checkouts: []localsource.Checkout{{Repository: "northwind/platform-base", Path: selected}, {Repository: "northwind/producer", Path: module}}}
	ctx := localsource.WithSelection(t.Context(), sel)
	w, err := resources.LoadWorkspaceFromDir(ctx, product)
	require.NoError(t, err)
	require.Contains(t, w.ModulesNames(), "selected-module")
	require.NotContains(t, w.ModulesNames(), "platform")
	require.NoError(t, EnsurePinnedModules(ctx, w))
	selection, err := SelectModule(ctx, w, "selected-module")
	require.NoError(t, err)
	require.Equal(t, filepath.Join(module, "nested"), selection.Dir)
	require.Equal(t, ResolutionModeLocal, selection.Mode)
	require.False(t, selection.Verified)
	_, err = os.Stat(filepath.Join(product, resources.LocalOverlayConfigurationName))
	require.ErrorIs(t, err, os.ErrNotExist)
}
