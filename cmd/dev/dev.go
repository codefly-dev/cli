package dev

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/codefly-dev/cli/pkg/composition"
	"github.com/spf13/cobra"
)

// Command exposes editable multi-repository development folders.
func Command() *cobra.Command {
	parent := &cobra.Command{Use: "dev", Short: "Work on the repositories of a composition together"}
	workspace := "."
	gather := &cobra.Command{Use: "gather FOLDER", Short: "Gather editable source checkouts at the composition's pins", Args: cobra.ExactArgs(1), RunE: func(c *cobra.Command, a []string) error {
		src, err := filepath.Abs(workspace)
		if err != nil {
			return err
		}
		dst, err := filepath.Abs(a[0])
		if err != nil {
			return err
		}
		dir, err := composition.GatherDevFolder(c.Context(), src, dst)
		if err != nil {
			return err
		}
		fmt.Fprintln(c.OutOrStdout(), dir)
		return nil
	}}
	gather.Flags().StringVar(&workspace, "workspace", ".", "Directory containing workspace.codefly.yaml")
	var branch string
	inspect := func(c *cobra.Command, _ []string) error {
		cwd, err := os.Getwd()
		if err != nil {
			return err
		}
		return composition.InspectDevFolder(c.Context(), cwd, branch, c.OutOrStdout())
	}
	status := &cobra.Command{Use: "status", Short: "Show changes across gathered repositories", Args: cobra.NoArgs, RunE: inspect}
	push := &cobra.Command{Use: "push", Short: "Push committed changes to their owning repositories", Args: cobra.NoArgs, RunE: inspect}
	push.Flags().StringVar(&branch, "branch", "", "Destination branch in each changed repository")
	_ = push.MarkFlagRequired("branch")
	parent.AddCommand(gather, status, push)
	return parent
}
