package solutionrun

import (
	"context"
	"os"
	"path/filepath"
	"sync"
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
	owner := gitRepository(t, map[string]string{
		"package.json": `{"name":"@codefly-dev/local-demo","version":"2.0.0","dependencies":{"@codefly-dev/leaf":"1.0.0"}}`,
		"index.js":     `module.exports = require("@codefly-dev/leaf");`,
	})
	leaf := gitRepository(t, map[string]string{
		"package.json": `{"name":"@codefly-dev/leaf","version":"1.0.0"}`,
		"index.js":     `module.exports = require("fs").existsSync(require("path").join(__dirname, "edit.js")) ? require("./edit") : "first";`,
	})
	module := &resources.Module{Name: "example", ServiceEntry: "api"}
	module.WithDir(project)
	builds := 0
	build := LocalFrontend{StateDir: t.TempDir(), Retained: func(string) bool { return true }, Retain: func(_ context.Context, root string) (string, error) {
		builds++
		data, err := os.ReadFile(filepath.Join(root, FrontendBundleManifest))
		return string(data), err
	}}
	t.Setenv("npm_config_offline", "true")
	ctx := localsource.WithSelection(t.Context(), &localsource.Selection{Checkouts: []localsource.Checkout{{Path: owner}, {Path: leaf}, {Path: project}}})
	var wait sync.WaitGroup
	var bundles [2]string
	var failures [2]error
	for i := range bundles {
		wait.Go(func() { bundles[i], failures[i] = build.Bundle(ctx, module) })
	}
	wait.Wait()
	for _, err := range failures {
		require.NoError(t, err)
	}
	first := bundles[0]
	require.Equal(t, "first", first)
	require.Equal(t, first, bundles[1])
	require.Equal(t, 1, builds, "concurrent admissions retain the same bundle")
	edited := filepath.Join(leaf, "edit.js")
	require.NoError(t, os.WriteFile(edited, []byte(`module.exports = 'edited';`), 0600))
	second, err := build.Bundle(ctx, module)
	require.NoError(t, err)
	require.Equal(t, "edited", second)
	require.Equal(t, 2, builds)
	require.NoError(t, os.Remove(edited))
	restored, err := build.Bundle(ctx, module)
	require.NoError(t, err)
	require.Equal(t, first, restored)
	require.Equal(t, 3, builds)
	require.NoFileExists(t, filepath.Join(owner, "package-lock.json"))
	require.NoFileExists(t, filepath.Join(project, "services", "fe-remote", "package-lock.json"))
}
