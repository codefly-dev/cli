package orchestration

import builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"

// recipeMissesGitSourceMirrors reports whether a recipe declares a git source
// that has no fetched mirror under its build-context name.
func recipeMissesGitSourceMirrors(recipe *builderv1.DockerBuildRecipe, contexts map[string]string) bool {
	for _, download := range recipe.GetGitSourceDownloads() {
		if _, ok := contexts[download.GetMirrorContext()]; !ok {
			return true
		}
	}
	return false
}
