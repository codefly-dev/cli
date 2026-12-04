package run

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"

	"github.com/spf13/cobra"
	"gopkg.in/yaml.v3"
)

// PlaygroundCmd runs a repository's declared development composition.
func PlaygroundCmd() *cobra.Command {
	return newPlaygroundCmd(os.Executable)
}

func newPlaygroundCmd(executable func() (string, error)) *cobra.Command {
	var scope string
	var bindingsOnly, runHeadless bool
	cmd := &cobra.Command{Use: "playground [-- RUN_SERVICE_FLAGS...]", Short: "Prepare and start the playground declared in playground.codefly.yaml", Args: func(c *cobra.Command, args []string) error {
		if len(args) > 0 && c.ArgsLenAtDash() != 0 {
			return fmt.Errorf("pass additional run service flags after --")
		}
		return nil
	}, RunE: func(c *cobra.Command, args []string) error {
		file, err := os.Open("playground.codefly.yaml")
		if err != nil {
			return err
		}
		defer file.Close()
		var spec struct {
			Workspace             string
			Environment           string
			Services              []string
			ExcludeDependencies   []string `yaml:"exclude-dependencies"`
			ExcludeConfigurations []string `yaml:"exclude-configurations"`
			Frontends             []struct {
				Directory string
				Scripts   []string
				Artifact  string
			}
		}
		dec := yaml.NewDecoder(file)
		dec.KnownFields(true)
		if err = dec.Decode(&spec); err != nil {
			return err
		}
		if !filepath.IsLocal(spec.Workspace) || spec.Environment == "" || len(spec.Services) == 0 {
			return fmt.Errorf("playground requires a workspace directory, environment, and services")
		}
		binary, err := executable()
		if err != nil {
			return err
		}
		run := func(dir, tool string, argv ...string) error {
			child := exec.CommandContext(c.Context(), tool, argv...)
			child.Dir = dir
			child.Stdin = c.InOrStdin()
			child.Stdout = c.OutOrStdout()
			child.Stderr = c.ErrOrStderr()
			if runErr := child.Run(); runErr != nil {
				return fmt.Errorf("%s %v in %s: %w", filepath.Base(tool), argv, dir, runErr)
			}
			return nil
		}
		if err = run(spec.Workspace, binary, "generate", "runnable-bindings", "--env", spec.Environment); err != nil || bindingsOnly {
			return err
		}
		for _, fe := range spec.Frontends {
			if !filepath.IsLocal(fe.Directory) {
				return fmt.Errorf("invalid frontend directory %q", fe.Directory)
			}
			if err = run(fe.Directory, "npm", "ci", "--no-audit", "--no-fund"); err != nil {
				return err
			}
			for _, script := range fe.Scripts {
				if err = run(fe.Directory, "npm", "run", "--", script); err != nil {
					return err
				}
			}
			if fe.Artifact != "" {
				if !filepath.IsLocal(fe.Artifact) {
					return fmt.Errorf("invalid frontend artifact %q", fe.Artifact)
				}
				info, err := os.Stat(filepath.Join(fe.Directory, fe.Artifact))
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() {
					return fmt.Errorf("expected file %s", fe.Artifact)
				}
			}
		}
		argv := append([]string{"run", "service"}, spec.Services...)
		argv = append(argv, "--env", spec.Environment)
		for _, dep := range spec.ExcludeDependencies {
			argv = append(argv, "--exclude-dependency", dep)
		}
		for _, group := range spec.ExcludeConfigurations {
			argv = append(argv, "--exclude-workspace-configuration", group)
		}
		if scope != "" {
			argv = append(argv, "--naming-scope", scope)
		}
		if runHeadless {
			argv = append(argv, "--headless")
		}
		return run(spec.Workspace, binary, append(argv, args...)...)
	}}
	cmd.Flags().StringVar(&scope, "naming-scope", "", "Isolate the playground's local run")
	cmd.Flags().BoolVar(&bindingsOnly, "bindings-only", false, "Generate runnable bindings and exit")
	cmd.Flags().BoolVar(&runHeadless, "headless", false, "Start the service run in headless mode")
	return cmd
}
