package solutionshape

import (
	"context"
	"fmt"

	"github.com/codefly-dev/authority/libraries/authority-core/go/domain"
	modulecontract "github.com/codefly-dev/core/contracts/module"
	"github.com/codefly-dev/core/resources"
)

// AppOwner verifies that the module and its installation contract identify
// the same solution before suggesting any role names.
func AppOwner(dir string) (string, error) {
	mod, err := resources.LoadModuleFromDir(context.Background(), dir)
	if err != nil {
		return "", err
	}
	contract, err := modulecontract.Load(dir)
	if err != nil {
		return "", err
	}
	if contract.InstallationRole != domain.SolutionRole || !contract.OwnerAware || contract.Principal != mod.Name {
		return "", fmt.Errorf("expected an owner-aware solution contract for %q", mod.Name)
	}
	return contract.Principal, nil
}

// CheckAppOwner checks that the index belongs to the owning solution.
func CheckAppOwner(dir, solution string) error {
	owner, err := AppOwner(dir)
	if err != nil {
		return err
	}
	if owner != solution {
		return fmt.Errorf("app index belongs to %q, expected %q", solution, owner)
	}
	return nil
}

// AppRoleKeys names the two human roles of a validated app. These are
// display keys. The host stores an installation, app, team ID and role.
func AppRoleKeys(solution, app string) []string {
	prefix := solution + "." + app + "."
	return []string{prefix + domain.UserRole, prefix + domain.AdminRole}
}
