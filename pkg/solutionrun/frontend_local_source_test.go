package solutionrun

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/codefly-dev/core/localsource"
	"github.com/codefly-dev/core/resources"
	"github.com/stretchr/testify/require"
)

func TestLocalFrontendBuildReadsDependencyCheckoutEdits(t *testing.T) {
	project := gitRepository(t, map[string]string{
		"services/fe-remote/package.json": `{"name":"example-remote","version":"1.0.0","dependencies":{"@codefly-dev/local-demo":"file:missing.tgz"},"scripts":{"build":"node build.js"}}`,
		"services/fe-remote/build.js":     `const fs = require("node:fs"); fs.mkdirSync("dist",{recursive:true}); fs.writeFileSync("dist/mf-manifest.json",require("@codefly-dev/local-demo"));`,
	})
	owner := gitRepository(t, map[string]string{"package.json": `{"name":"@codefly-dev/local-demo","version":"2.0.0"}`, "index.js": `module.exports = 'first';`})
	module := &resources.Module{Name: "example", ServiceEntry: "api"}
	module.WithDir(project)
	build := LocalFrontend{StateDir: t.TempDir(), Retained: func(string) bool { return true }, Retain: func(_ context.Context, root string) (string, error) {
		data, err := os.ReadFile(filepath.Join(root, FrontendBundleManifest))
		return string(data), err
	}}
	t.Setenv("npm_config_offline", "true")
	ctx := localsource.WithSelection(t.Context(), &localsource.Selection{Checkouts: []localsource.Checkout{{Path: owner}, {Path: project}}})
	first, err := build.Bundle(ctx, module)
	require.NoError(t, err)
	require.Equal(t, "first", first)
	require.NoError(t, os.WriteFile(filepath.Join(owner, "index.js"), []byte(`module.exports = 'edited';`), 0600))
	second, err := build.Bundle(ctx, module)
	require.NoError(t, err)
	require.Equal(t, "edited", second)
	require.NoFileExists(t, filepath.Join(owner, "package-lock.json"))
	require.NoFileExists(t, filepath.Join(project, "services", "fe-remote", "package-lock.json"))
}
