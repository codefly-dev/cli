// Package localnpm assembles the npm graph of a generated frontend projection
// from the same branch-selected checkouts as the rest of a local Codefly run.
package localnpm

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/codefly-dev/core/localsource"
)

//go:embed stage.mjs
var stageScript string

//go:embed install.mjs
var installScript []byte

const Installer = ".codefly-local-npm/install.mjs"

func Stage(ctx context.Context, project string, selection *localsource.Selection) error {
	return stage(ctx, project, selection, "")
}

func stage(ctx context.Context, project string, selection *localsource.Selection, packagesDir string) error {
	data, err := json.Marshal(struct {
		*localsource.Selection
		PackagesDir string `json:"packagesDir,omitempty"`
	}{selection, packagesDir})
	if err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "node", "--input-type=module", "--eval", stageScript)
	cmd.Dir = project
	cmd.Env = BuildEnvironment(os.Environ())
	cmd.Stdin = bytes.NewReader(data)
	if out, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("stage local npm packages: %w: %s", err, out)
	}
	return os.WriteFile(filepath.Join(project, Installer), installScript, 0600)
}

func Install(ctx context.Context, project string, selection *localsource.Selection) error {
	return install(ctx, project, selection, "")
}

func install(ctx context.Context, project string, selection *localsource.Selection, packagesDir string) error {
	if err := stage(ctx, project, selection, packagesDir); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, "node", Installer)
	cmd.Dir = project
	cmd.Env = BuildEnvironment(os.Environ())
	cmd.Stderr = os.Stderr
	cmd.Stdout = os.Stdout
	return cmd.Run()
}
