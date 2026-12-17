package orchestration

import (
	"context"
	"fmt"
	"io"
	"os/exec"

	"github.com/codefly-dev/core/agents/services"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/distribution/reference"
)

// LoadRunnableImage consumes one self-contained agent recipe without service
// credentials, registry publication, or access to the workspace build context.
func LoadRunnableImage(ctx context.Context, dir, image string, plan *builderv1.DockerBuildPlan, logs io.Writer) (string, error) {
	args, err := runnableImageArgs(dir, image, plan)
	if err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "docker", args...)
	cmd.Stdout, cmd.Stderr = logs, logs
	if err = cmd.Run(); err != nil {
		return "", fmt.Errorf("load Runnable image: %w", err)
	}
	return inspectLocalImageID(ctx, image)
}

func runnableImageArgs(dir, image string, plan *builderv1.DockerBuildPlan) ([]string, error) {
	if _, err := reference.ParseNormalizedNamed(image); err != nil {
		return nil, err
	}
	if plan.GetScope() != builderv1.RecipeInventoryScope_RECIPE_INVENTORY_SCOPE_TREE || len(plan.GetRecipes()) != 1 {
		return nil, fmt.Errorf("expected one fully inventoried Runnable image")
	}
	if err := services.VerifyDockerBuildPlan(dir, plan); err != nil {
		return nil, err
	}
	recipe := plan.GetRecipes()[0]
	if recipe.GetContextRoot() != builderv1.RecipeContextRoot_RECIPE_CONTEXT_ROOT_OUTPUT || recipe.GetImage() != image || len(recipe.GetPlatforms()) != 1 ||
		len(recipe.GetGitSourceDownloads()) != 0 || len(recipe.GetGoModuleDownloads()) != 0 || recipe.GetDockerignore() != "" {
		return nil, fmt.Errorf("expected a self-contained, single-platform recipe for %s", image)
	}
	file, err := recipeDockerfile(dir, recipe)
	if err != nil {
		return nil, err
	}
	root, err := recipeContext(dir, recipe)
	if err != nil {
		return nil, err
	}
	return buildxArgs(recipe, file, root, false, false, "", ""), nil
}
