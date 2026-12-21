package add

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/codefly-dev/cli/pkg/solutionshape"
	"github.com/codefly-dev/core/solution/manifest"
	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

const appIndex = "solution.apps.codefly.yaml"

type appOptions struct {
	name       string
	operations []string
}

// NewAppCommand adds data to a solution, independently of the application
// agent that creates a workload inside a module.
func NewAppCommand() *cobra.Command {
	var dir string
	var options appOptions
	cmd := &cobra.Command{
		Use:   "app <name>",
		Short: "Add an app to an existing solution and show its team roles",
		Long: `Add one declarative app to a solution. Use a lower-case hyphenated name
and one --operation per approved action. Review the generated labels in
apps/<name>/ui/view.json. Runtime bindings and team assignments require
separate approval. For an agent-backed workload use add application.`,
		Example: "  codefly add app diagnostics --dir solutions/catalog --operation trace.list",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			options.name = args[0]
			data, err := os.ReadFile(filepath.Join(dir, manifest.FileName))
			if err != nil {
				return fmt.Errorf("expected a solution in %s: %w", dir, err)
			}
			if _, err = manifest.LoadConsumption(data); err != nil {
				return err
			}
			solution, err := solutionshape.AppOwner(dir)
			if err != nil {
				return err
			}
			if err := scaffoldApp(dir, solution, options); err != nil {
				return err
			}
			return reportApp(cmd.OutOrStdout(), solution, options)
		},
	}
	cmd.Flags().StringVar(&dir, "dir", ".", "Solution root with its solution manifest and module contract")
	options.flags(cmd)
	return cmd
}

func (a *appOptions) flags(cmd *cobra.Command) {
	cmd.Flags().StringArrayVar(&a.operations, "operation", nil, "Approved operation for this app, e.g. item.list (repeatable)")
}

func (a appOptions) validate() error {
	if !filepath.IsLocal(a.name) || filepath.Base(a.name) != a.name || a.name == "." || strings.ContainsAny(a.name, "/\\") {
		return fmt.Errorf("expected one app name, got %q", a.name)
	}
	if len(a.operations) == 0 {
		return errors.New("an app needs at least one --operation")
	}
	return nil
}

func makeIndex(original []byte, solution string, a appOptions) ([]byte, error) {
	var root yaml.Node
	if len(original) == 0 {
		return yaml.Marshal(struct {
			Schema   string
			Solution string
			Apps     map[string][]string
		}{"codefly/solution-apps/v1", solution, map[string][]string{a.name: a.operations}})
	}
	// Core has already validated the whole original set. Keep earlier
	// approvals (which can exceed an app's requests), order and comments.
	if err := yaml.Unmarshal(original, &root); err != nil {
		return nil, err
	}
	fields := root.Content[0].Content
	for i := 0; i < len(fields); i += 2 {
		if fields[i].Value != "apps" {
			continue
		}
		var name, ops yaml.Node
		if err := name.Encode(a.name); err != nil {
			return nil, err
		}
		if err := ops.Encode(a.operations); err != nil {
			return nil, err
		}
		ops.Style = yaml.FlowStyle
		entries := fields[i+1]
		entries.Content = append(entries.Content, &name, &ops)
		return yaml.Marshal(&root)
	}
	return nil, errors.New("missing apps in solution index")
}

func writeApp(dir, solution string, a appOptions) error {
	declaration := manifest.App{Kind: "app", Name: a.name, Solution: solution, Operations: a.operations, UI: "./ui"}
	data, err := yaml.Marshal(declaration)
	if err != nil {
		return err
	}
	base := filepath.Join(dir, "apps", a.name)
	if err = os.MkdirAll(filepath.Join(base, "ui"), 0755); err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(base, "app.codefly.yaml"), data, 0o600); err != nil {
		return err
	}
	var actions []map[string]string
	for _, op := range a.operations {
		actions = append(actions, map[string]string{"operation": op, "label": titleFromName(strings.ReplaceAll(op, ".", "-"))})
	}
	view, err := json.MarshalIndent(map[string]any{"title": titleFromName(a.name), "actions": actions}, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(base, "ui", "view.json"), append(view, '\n'), 0o600)
}

// Write into the private staging directory. Both callers pass the complete
// candidate tree to Core before changing the solution.
func stageApp(stage, solution string, a appOptions, original []byte) error {
	if err := a.validate(); err != nil {
		return err
	}
	if err := writeApp(stage, solution, a); err != nil {
		return err
	}
	data, err := makeIndex(original, solution, a)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(stage)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	return root.WriteFile(appIndex, data, 0o600)
}

// Preflight before starting either service agent or writing a module.
func (a appOptions) preflight(solution string) error {
	if a.name == "" && len(a.operations) == 0 {
		return nil
	}
	stage, err := os.MkdirTemp("", "codefly-app-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(stage) }()
	if err = stageApp(stage, solution, a, nil); err != nil {
		return err
	}
	_, err = manifest.LoadApps(stage)
	return err
}

// Stage only the files Core reads. Linking the already validated declarations
// and views keeps the check bounded to app sources, excluding build trees.
func stageExisting(dir, stage string, apps []manifest.App) error {
	for _, app := range apps {
		base := filepath.Join("apps", app.Name)
		view := filepath.Join(base, app.UI, "view.json")
		if err := os.MkdirAll(filepath.Join(stage, filepath.Dir(view)), 0755); err != nil {
			return err
		}
		for _, file := range []string{filepath.Join(base, "app.codefly.yaml"), view} {
			if err := os.Link(filepath.Join(dir, file), filepath.Join(stage, file)); err != nil {
				return err
			}
		}
	}
	return nil
}

func scaffoldApp(dir, solution string, a appOptions) error {
	if err := a.validate(); err != nil {
		return err
	}
	// Serialize concurrent CLI writers and keep staging on the same filesystem.
	stage := filepath.Join(dir, ".codefly-add-app")
	if err := os.Mkdir(stage, 0700); err != nil {
		return fmt.Errorf("cannot reserve app staging directory: %w", err)
	}
	defer func() { _ = os.RemoveAll(stage) }()
	set, err := manifest.LoadApps(dir)
	if err != nil {
		return err
	}
	index := filepath.Join(dir, appIndex)
	var original []byte
	mode := os.FileMode(0o600)
	if set != nil {
		if set.Solution != solution {
			return fmt.Errorf("app index belongs to %q, expected %q", set.Solution, solution)
		}
		info, statErr := os.Lstat(index)
		if statErr != nil {
			return statErr
		}
		if !info.Mode().IsRegular() {
			return errors.New("expected a regular app index")
		}
		mode = info.Mode().Perm()
		original, err = os.ReadFile(index)
		if err != nil {
			return err
		}
	}
	dest := filepath.Join(dir, "apps", a.name)
	if _, err = os.Lstat(dest); err == nil {
		return fmt.Errorf("app directory %s already exists", dest)
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err = stageApp(stage, solution, a, original); err != nil {
		return err
	}
	stagedIndex := filepath.Join(stage, appIndex)
	if err = os.Chmod(stagedIndex, mode); err != nil {
		return err
	}
	if set != nil {
		if err = stageExisting(dir, stage, set.Apps); err != nil {
			return err
		}
	}
	if _, err = manifest.LoadApps(stage); err != nil {
		return fmt.Errorf("combined app declarations: %w", err)
	}
	parent := filepath.Dir(dest)
	if err = os.Mkdir(parent, 0755); err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	info, err := os.Lstat(parent)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return errors.New("apps must be a real directory")
	}
	if err = os.Rename(filepath.Join(stage, "apps", a.name), dest); err != nil {
		return err
	}
	if err = publishIndex(index, stagedIndex, original); err != nil {
		// Move only our new directory back out of the tree. Never replace an
		// author's latest index with an older snapshot on a failed publication.
		return errors.Join(err, os.Rename(dest, filepath.Join(stage, "apps", a.name)))
	}
	return nil
}

func publishIndex(index, staged string, original []byte) error {
	if original == nil {
		// A first index must never replace a file created in the meantime.
		return os.Link(staged, index)
	}
	cur, err := os.ReadFile(index)
	if err != nil {
		return err
	}
	if !bytes.Equal(cur, original) {
		return errors.New("app index changed, retry with the current authoring tree")
	}
	return os.Rename(staged, index)
}

func reportApp(out io.Writer, solution string, a appOptions) error {
	_, err := fmt.Fprintf(out, "Added %s/%s. App roles: %s. No runtime access granted.\n", solution, a.name, strings.Join(solutionshape.AppRoleKeys(solution, a.name), ", "))
	return err
}
