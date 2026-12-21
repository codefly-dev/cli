package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/codefly-dev/cli/pkg/solutionshape"
	modulecontract "github.com/codefly-dev/core/contracts/module"
	"github.com/codefly-dev/core/solution/manifest"
	"github.com/spf13/cobra"
)

func init() {
	DoctorCmd.AddCommand(newDoctorAppsCommand())
}

func newDoctorAppsCommand() *cobra.Command {
	var dir string
	var asJSON, showRoles bool
	cmd := &cobra.Command{
		Use:          "apps --dir <root>",
		Short:        "Validate local app declarations and list each app's operations",
		SilenceUsage: true,
		Args:         cobra.NoArgs,
		Long: `Check apps/<app>/app.codefly.yaml against solution.apps.codefly.yaml
in the specified solution root. Validate view.json in each UI directory
and list only the operations each app declares. When a module contract
is present, verify the solution identity against the module and contract.
Use --roles to preview the user and admin role keys for each app.

This read-only check is for authoring only. It grants no runtime permissions
and deploys nothing. Missing or invalid declarations cause a nonzero exit.
With --json, stdout contains one report with status, authoring_only and
either the validated solution and apps or an error.`,
		Example: `  codefly doctor apps --dir .
  codefly doctor apps --dir solutions/catalog --json`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return doctorApps(cmd.OutOrStdout(), dir, asJSON, showRoles)
		},
	}
	cmd.Flags().StringVar(&dir, "dir", "", "Solution root containing solution.apps.codefly.yaml (required)")
	cmd.Flags().BoolVar(&showRoles, "roles", false, "Include the app role keys for team access")
	cmd.Flags().BoolVar(&asJSON, "json", false, "Print the validation report as JSON")
	return cmd
}

func doctorApps(out io.Writer, dir string, asJSON, showRoles bool) error {
	var set *manifest.AppSet
	var err error
	if dir == "" {
		err = fmt.Errorf("--dir requires a solution root")
	} else {
		set, err = manifest.LoadApps(dir)
	}
	if err == nil && set == nil {
		err = fmt.Errorf("missing %s", filepath.Join(dir, "solution.apps.codefly.yaml"))
	}
	if err == nil {
		if _, statErr := os.Lstat(filepath.Join(dir, modulecontract.FileName)); !os.IsNotExist(statErr) {
			err = solutionshape.CheckAppOwner(dir, set.Solution)
		}
	}
	var roles []string
	if err == nil && showRoles {
		for _, app := range set.Apps {
			roles = append(roles, solutionshape.AppRoleKeys(set.Solution, app.Name)...)
		}
	}
	if asJSON {
		report := struct {
			*manifest.AppSet
			Roles         []string `json:"roles,omitempty"`
			Status        string   `json:"status"`
			AuthoringOnly bool     `json:"authoring_only"`
			Error         string   `json:"error,omitempty"`
		}{Status: "ok", AuthoringOnly: true, AppSet: set, Roles: roles}
		if err != nil {
			report.Status = checkStatusFail
			report.Error = err.Error()
			report.AppSet = nil
		}
		if writeErr := json.NewEncoder(out).Encode(report); writeErr != nil {
			return writeErr
		}
		if err != nil {
			return machineReadableDoctorError{err}
		}
		return nil
	}
	if err != nil {
		// The default renderer unwraps to the innermost cause, which loses
		// the app directory when several apps have a ui/view.json.
		return fmt.Errorf("app authoring check failed in %s: %v", dir, err)
	}
	if _, err = fmt.Fprintf(out, "OK    %s (authoring only, no runtime permissions granted)\n", set.Solution); err != nil {
		return err
	}
	for _, app := range set.Apps {
		if _, err = fmt.Fprintf(out, "  %s  %s\n", app.Name, strings.Join(app.Operations, ", ")); err != nil {
			return err
		}
	}
	if showRoles {
		_, err = fmt.Fprintf(out, "App roles: %s\n", strings.Join(roles, ", "))
	}
	return err
}
