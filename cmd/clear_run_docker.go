package cmd

import (
	"errors"
	"os"

	"github.com/codefly-dev/cli/pkg/orchestration"
	"github.com/codefly-dev/cli/pkg/processgroup"
	"github.com/spf13/cobra"
)

func init() {
	var scope string
	cmd := &cobra.Command{
		Use:   "run-docker",
		Short: "Permanently remove an ended run's containers and empty bridges, keeping store data",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cwd, err := os.Getwd()
			if err != nil {
				return err
			}
			dir, ok := processgroup.CurrentWorkspace(cwd)
			if !ok || scope == "" {
				return errors.New("run-docker requires a workspace and an explicit non-empty naming scope")
			}
			return orchestration.ClearRunDocker(cmd.Context(), dir, scope)
		},
	}
	cmd.Flags().StringVar(&scope, "naming-scope", "", "Exact naming scope of the ended run")
	ClearCmd.AddCommand(cmd)
}
