package localnpm

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/codefly-dev/core/localsource"
	"github.com/stretchr/testify/require"
)

func TestInstallSelectsWorkingTreeContentAndRefusesMissingPackages(t *testing.T) {
	checkout := t.TempDir()
	require.NoError(t, exec.Command("git", "init", checkout).Run())
	write := func(dir, name, content string) {
		t.Helper()
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0600))
	}
	write(checkout, "package.json", `{"name":"@northwind/demo","version":"1.0.0","files":["index.js"]}`)
	write(checkout, "index.js", "module.exports = 'edited checkout';")
	projection := t.TempDir()
	const original = `{"name":"consumer","version":"1.0.0","dependencies":{"@northwind/demo":"file:obsolete.tgz"}}`
	write(projection, "package.json", original)
	s := &localsource.Selection{Checkouts: []localsource.Checkout{{Path: checkout}}}
	t.Setenv("npm_config_offline", "true")
	require.NoError(t, Install(t.Context(), projection, s))
	cmd := exec.Command("node", "-p", "require('@northwind/demo')")
	cmd.Dir = projection
	out, err := cmd.Output()
	require.NoError(t, err)
	require.Equal(t, "edited checkout\n", string(out))
	write(projection, "package.json", `{"name":"consumer","dependencies":{"@northwind/missing":"*"}}`)
	require.ErrorContains(t, Stage(t.Context(), projection, s), "expected one local source for @northwind/missing")
}

func TestStageSelectsOnlyAnOptedInFrontendBuild(t *testing.T) {
	for _, tt := range []struct{ name, scripts, want string }{
		{"default", `"build":"echo released"`, "echo released"},
		{"selected", `"build":"echo released","build:local-sources":"echo selected"`, "npm run build:local-sources"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			manifest := filepath.Join(dir, "package.json")
			require.NoError(t, os.WriteFile(manifest, []byte(`{"name":"frontend","scripts":{`+tt.scripts+`}}`), 0600))
			require.NoError(t, Stage(t.Context(), dir, &localsource.Selection{Checkouts: []localsource.Checkout{}}))
			data, err := os.ReadFile(manifest)
			require.NoError(t, err)
			var pkg struct{ Scripts map[string]string }
			require.NoError(t, json.Unmarshal(data, &pkg))
			require.Equal(t, tt.want, pkg.Scripts["build"])
		})
	}
}

func TestLocalPackageBuildUsesOwnerWorkspaceConfiguration(t *testing.T) {
	owner := t.TempDir()
	require.NoError(t, exec.Command("git", "init", owner).Run())
	dir := filepath.Join(owner, "libraries", "ui")
	require.NoError(t, os.MkdirAll(dir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(owner, "tsconfig.base.json"), []byte(`{"description":"owner config"}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "package.json"), []byte(`{"name":"@northwind/ui","version":"1.0.0","files":["index.js"],"scripts":{"build":"node build.js"}}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "build.js"), []byte(`require("fs").writeFileSync("index.js","module.exports="+JSON.stringify(require("../../tsconfig.base.json").description))`), 0600))
	dst := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dst, "package.json"), []byte(`{"name":"app","version":"1.0.0","dependencies":{"@northwind/ui":"2.0.0"}}`), 0600))
	t.Setenv("npm_config_offline", "true")
	sel := &localsource.Selection{Checkouts: []localsource.Checkout{{Path: owner}}}
	require.NoError(t, Install(t.Context(), dst, sel))
	cmd := exec.Command("node", "-p", "require('@northwind/ui')")
	cmd.Dir = dst
	result, err := cmd.CombinedOutput()
	require.NoError(t, err, string(result))
	require.Equal(t, "owner config\n", string(result))
}

func TestStageServiceInstallsSourcePackagesWithTheirRuntimeDependencies(t *testing.T) {
	thirdParty := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(thirdParty, "package.json"), []byte(`{"name":"example-third-party","version":"1.0.0"}`), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(thirdParty, "index.js"), []byte(`module.exports = "third-party dependency"`), 0600))
	pack := exec.Command("npm", "pack", "--ignore-scripts", "--silent")
	pack.Dir = thirdParty
	require.NoError(t, pack.Run())
	archive := filepath.Join(thirdParty, "example-third-party-1.0.0.tgz")
	repo := t.TempDir()
	require.NoError(t, exec.Command("git", "init", repo).Run())
	for name, files := range map[string]map[string]string{
		"site/code": {".npmrc": "install-links=true\n", "package.json": `{"name":"site","dependencies":{"@example/component":"file:obsolete.tgz","@example/consumer":"1.0.0"}}`},
		"consumer":  {"package.json": `{"name":"@example/consumer","version":"1.0.0","peerDependencies":{"@example/component":"1.0.0","@example/theme":"1.0.0"}}`},
		"component": {
			"package.json": `{"name":"@example/component","version":"1.0.0","peerDependencies":{"@example/theme":"1.0.0"},"dependencies":{"example-third-party":"file:` + archive + `"}}`,
			"index.js":     `module.exports = require("@example/theme") + " and " + require("example-third-party")`,
		},
		"theme": {
			"package.json": `{"name":"@example/theme","version":"1.0.0"}`,
			"index.js":     `module.exports = "from the working tree"`,
		},
	} {
		dir := filepath.Join(repo, name)
		require.NoError(t, os.MkdirAll(dir, 0700))
		for file, content := range files {
			require.NoError(t, os.WriteFile(filepath.Join(dir, file), []byte(content), 0600))
		}
	}
	checkout, err := filepath.EvalSymlinks(repo)
	require.NoError(t, err)
	sel := &localsource.Selection{Checkouts: []localsource.Checkout{{Path: checkout}}}
	stage, err := os.MkdirTemp("", "codefly-nextjs-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(stage)) })
	t.Setenv("npm_config_offline", "true")
	app := filepath.Join(repo, "site")
	require.NoError(t, StageService(t.Context(), app, filepath.Join(app, "code"), stage, sel))
	project := filepath.Join(stage, "service", "code")
	resolved, err := filepath.EvalSymlinks(filepath.Join(project, "node_modules", "@example", "component"))
	require.NoError(t, err)
	privateRoot, err := filepath.EvalSymlinks(stage)
	require.NoError(t, err)
	require.Equal(t, filepath.Join(privateRoot, "service", "code", "node_modules", "@example", "component"), resolved)
	reinstall := exec.Command("npm", "ci", "--ignore-scripts", "--no-audit", "--no-fund")
	reinstall.Dir = project
	installLog, err := reinstall.CombinedOutput()
	require.NoError(t, err, string(installLog))
	cmd := exec.Command("node", "-p", `require("@example/component")`)
	cmd.Dir = project
	result, err := cmd.CombinedOutput()
	require.NoError(t, err, string(result))
	require.Equal(t, "from the working tree and third-party dependency\n", string(result))
}

func TestInstallFailureIdentifiesItsSourcePackage(t *testing.T) {
	owner := t.TempDir()
	require.NoError(t, exec.Command("git", "init", owner).Run())
	require.NoError(t, os.WriteFile(filepath.Join(owner, "package.json"), []byte(`{"name":"@example/kit","version":"1.0.0","scripts":{"build":"exit 1"}}`), 0600))
	project := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(project, "package.json"), []byte(`{"name":"consumer","dependencies":{"@example/kit":"1.0.0"}}`), 0600))
	require.NoError(t, Stage(t.Context(), project, &localsource.Selection{Checkouts: []localsource.Checkout{{Path: owner}}}))
	bin := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(bin, "npm"), []byte("#!/bin/sh\necho 'npm error code ENOTFOUND' >&2\nexit 1\n"), 0700))
	cmd := exec.Command("node", Installer)
	cmd.Dir = project
	cmd.Env = append(cmd.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	output, err := cmd.CombinedOutput()
	require.Error(t, err)
	require.Contains(t, strings.Split(string(output), "\n"), "codefly: local npm package failed: @example/kit")
}
