package orchestration

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/codefly-dev/core/agents/services"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/stretchr/testify/require"
)

func TestRunnableImagePlan(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "Dockerfile")
	require.NoError(t, os.WriteFile(file, []byte("FROM scratch\n"), 0600))
	const image = "local/owner/app:0.0.1"
	recipe := &builderv1.DockerBuildRecipe{Name: "app", Image: image, Platforms: []string{"linux/amd64"}, Context: ".", Dockerfile: "Dockerfile", ContextRoot: builderv1.RecipeContextRoot_RECIPE_CONTEXT_ROOT_OUTPUT}
	plan, err := services.BuildDockerBuildPlan(dir, []*builderv1.DockerBuildRecipe{recipe})
	require.NoError(t, err)
	args, err := runnableImageArgs(dir, image, plan)
	require.NoError(t, err)
	require.Equal(t, []string{"buildx", "build", "--platform", "linux/amd64", "--load", "-t", image, "-f", file, dir}, args)
	_, err = runnableImageArgs(dir, "local/owner/other:0.0.1", plan)
	require.Error(t, err)
	_, err = runnableImageArgs(dir, image, nil)
	require.Error(t, err)
	recipe.ContextRoot = builderv1.RecipeContextRoot_RECIPE_CONTEXT_ROOT_SERVICE
	outside, err := services.BuildDockerBuildPlan(dir, []*builderv1.DockerBuildRecipe{recipe})
	require.NoError(t, err)
	_, err = runnableImageArgs(dir, image, outside)
	require.Error(t, err)
	recipe.ContextRoot = builderv1.RecipeContextRoot_RECIPE_CONTEXT_ROOT_OUTPUT
	require.NoError(t, os.WriteFile(file, []byte("FROM changed\n"), 0600))
	_, err = runnableImageArgs(dir, image, plan)
	require.Error(t, err)
}
