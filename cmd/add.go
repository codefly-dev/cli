package cmd

import (
	"github.com/codefly-dev/cli/cmd/add"
	"github.com/spf13/cobra"
)

// AddCmd represents the add command
var AddCmd = &cobra.Command{
	Use:   "add",
	Short: "Create modules, services, dependencies, and other workspace resources",
}

func init() {
	AddCmd.AddCommand(add.ModuleCmd)
	AddCmd.AddCommand(add.ServiceCmd)
	AddCmd.AddCommand(add.SolutionCmd)
	AddCmd.AddCommand(add.NewAppCommand())
	AddCmd.AddCommand(add.ServiceDependencyCmd)
	AddCmd.AddCommand(add.LibraryCmd)
	AddCmd.AddCommand(add.LibraryDependencyCmd)
	AddCmd.AddCommand(add.JobCmd)
	AddCmd.AddCommand(add.RunnableCmd)
	AddCmd.AddCommand(add.ApplicationCmd)
	AddCmd.AddCommand(add.ApplicationDependencyCmd)
}
