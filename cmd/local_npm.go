package cmd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/codefly-dev/cli/pkg/localnpm"
	"github.com/codefly-dev/core/composition"
	"github.com/codefly-dev/core/localsource"
	"github.com/spf13/cobra"
)

// The composer runs while Core is building its private candidate. The final
// projection marker does not exist until all generators and checks succeed.
func stagedFrontendProject() (string, error) {
	projection, err := filepath.EvalSymlinks(os.Getenv("CODEFLY_COMPOSITION_PROJECTION"))
	if err != nil || !filepath.IsAbs(projection) || !strings.HasPrefix(filepath.Base(projection), ".candidate-") {
		return "", fmt.Errorf("local npm install requires a Core composition candidate")
	}
	inputPath, err := filepath.EvalSymlinks(os.Getenv("CODEFLY_COMPOSITION_INPUT"))
	if err != nil || inputPath != filepath.Join(projection, composition.CompositionInputName) {
		return "", fmt.Errorf("composition input must belong to the candidate")
	}
	candidate, err := os.OpenRoot(projection)
	if err != nil {
		return "", err
	}
	defer func() { _ = candidate.Close() }()
	data, err := candidate.ReadFile(composition.CompositionInputName)
	if err != nil {
		return "", err
	}
	var input composition.CompositionInput
	if err = json.Unmarshal(data, &input); err != nil {
		return "", err
	}
	if input.Schema != "codefly/composition-input/v1" || input.Namespace == nil {
		return "", fmt.Errorf("invalid composition input")
	}
	declared, err := filepath.EvalSymlinks(input.Projection)
	if err != nil || projection != declared {
		return "", fmt.Errorf("composition input identifies a different candidate")
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(input.Namespace.ProjectionDir))
	if err != nil || parent != filepath.Dir(projection) {
		return "", fmt.Errorf("candidate is outside its composition namespace")
	}
	project := filepath.Join(projection, "services", "frontend", "code")
	physical, err := filepath.EvalSymlinks(project)
	if err != nil || physical != project {
		return "", fmt.Errorf("frontend must be inside the candidate")
	}
	return project, nil
}

func init() {
	RootCmd.AddCommand(&cobra.Command{
		Use: "local-npm-install", Short: "Install selected npm packages in a composition candidate", Hidden: true, Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, _ []string) error {
			project, err := stagedFrontendProject()
			if err != nil {
				return err
			}
			selected, err := localsource.FromEnv(cmd.Context())
			if err != nil {
				return err
			}
			if selected == nil {
				return fmt.Errorf("local-npm-install requires a local source root and branch")
			}
			return localnpm.Install(cmd.Context(), project, selected)
		},
	})
}

// An agent can request a runtime copy but cannot choose a destination in a
// source checkout. StageService verifies that the cwd is an empty temporary
// directory and both source paths belong to the selected repository.
func init() {
	RootCmd.AddCommand(&cobra.Command{Use: "local-npm-service SERVICE PROJECT", Short: "Stage a service with its selected npm packages", Hidden: true, Args: cobra.ExactArgs(2), RunE: func(cmd *cobra.Command, args []string) error {
		selected, err := localsource.FromEnv(cmd.Context())
		if err != nil {
			return err
		}
		if selected == nil {
			return fmt.Errorf("local-npm-service requires a local source selection")
		}
		scratch, err := os.Getwd()
		if err != nil {
			return err
		}
		return localnpm.StageService(cmd.Context(), args[0], args[1], scratch, selected)
	}})
}
