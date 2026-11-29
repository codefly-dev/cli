package orchestration

import (
	"fmt"
	"os"
	"sync"

	"github.com/codefly-dev/cli/pkg/environments"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/runners/dockerrun"
	"github.com/codefly-dev/core/runners/recoveryscope"
	"github.com/codefly-dev/core/services"
)

// containerRecoveryProjection serializes projecting the marker with the agent
// spawning that inherits it. The marker is a single process-global environment
// variable while flows are not process-global (pkg/engine.FlowManager holds
// several at once), so a second flow projecting between this flow's projection
// and its spawns would hand these agents an ownership no sweep of this flow can
// match.
var containerRecoveryProjection sync.Mutex

// ContainerRecoveryScope resolves this flow's ownership identity and projects it
// into the environment every agent the flow spawns inherits. It lives here,
// under InitManagers, rather than in the commands: an agent reaches Docker
// through its Core companion on every entry point that spawns one — build,
// test, ci, deploy, sync, validation, gitops and the control plane, not only
// run — and a container created while the marker is missing carries no recovery
// label, so no sweep on any Core generation can ever match it.
func (flow *Flow) ContainerRecoveryScope() (dockerrun.ContainerRecoveryScope, error) {
	containerRecoveryProjection.Lock()
	defer containerRecoveryProjection.Unlock()
	return flow.projectContainerRecovery()
}

// projectContainerRecovery requires containerRecoveryProjection to be held.
// Re-projecting an already resolved scope is not redundant: another flow in
// this process may have overwritten the variable since, and agents spawned
// after that point would inherit the other flow's ownership.
func (flow *Flow) projectContainerRecovery() (dockerrun.ContainerRecoveryScope, error) {
	if flow.containerRecoveryIdentity != "" {
		if flow.world != nil {
			flow.world.containerRecoveryIdentity = flow.containerRecoveryIdentity
		}
		return flow.containerRecoveryScope, flow.projectRunScope(flow.containerRecoveryScope)
	}
	env := flow.Environment()
	scope, err := ContainerRecoveryScopeFor(flow.workspace, env)
	if err != nil {
		return scope, err
	}
	flow.containerStorageDisposable = env.Disposable && env.NamingScope != ""
	if err = flow.projectRunScope(scope); err != nil {
		return scope, err
	}
	// The identity agents echo back, captured from our own projection so that
	// validation never has to re-read a variable another flow can overwrite.
	identity := recoveryscope.Acknowledgement()
	if identity == "" {
		return scope, fmt.Errorf("projected container recovery identity is unreadable")
	}
	flow.containerRecoveryScope, flow.containerRecoveryIdentity = scope, identity
	if flow.world != nil {
		flow.world.containerRecoveryIdentity = identity
	}
	return scope, nil
}

const disposableStorageScopeEnv = "CODEFLY_DISPOSABLE_STORAGE_SCOPE"

// Bind storage ownership to the exact projection. Older agents ignore the
// companion variable and retain the conservative recovery behavior.
func (flow *Flow) projectRunScope(scope dockerrun.ContainerRecoveryScope) error {
	if err := dockerrun.SetContainerRecoveryScope(scope); err != nil {
		return err
	}
	if flow.containerStorageDisposable {
		return os.Setenv(disposableStorageScopeEnv, os.Getenv(recoveryscope.EnvironmentVariable))
	}
	return os.Unsetenv(disposableStorageScopeEnv)
}

// ContainerRecoveryScopeFor resolves the container-recovery ownership identity
// from a workspace and the environment a command runs against.
//
// This is deliberately the only implementation of that recipe. The identity is a
// hash of home, workspace and naming scope, and every site that projects a
// marker has to produce a byte-identical one or the containers it labels are
// collected by no sweep at all. A second assembly of the same three inputs
// somewhere else would drift silently — nothing fails when a label merely
// matches nothing — so callers outside a flow resolve through here instead of
// rebuilding the triple. `TestContainerRecoveryScopeHasOneResolver` pins that.
//
// Ownership is refused rather than defaulted when either input is missing:
// resolving from a partial context would project a DIFFERENT durable identity
// rather than none, and containers labeled with it match no later sweep.
func ContainerRecoveryScopeFor(workspace *resources.Workspace, env *environments.Environment) (dockerrun.ContainerRecoveryScope, error) {
	if workspace == nil {
		return dockerrun.ContainerRecoveryScope{}, fmt.Errorf("container recovery requires a workspace")
	}
	if env == nil {
		return dockerrun.ContainerRecoveryScope{}, fmt.Errorf("container recovery requires a resolved environment")
	}
	home := resources.CodeflyHomeDir()
	if err := os.MkdirAll(home, 0o700); err != nil {
		return dockerrun.ContainerRecoveryScope{}, fmt.Errorf("prepare container recovery home: %w", err)
	}
	scope, err := dockerrun.NewContainerRecoveryScope(home, workspace.Dir(), env.NamingScope)
	if err != nil {
		return scope, fmt.Errorf("resolve container recovery ownership: %w", err)
	}
	return scope, nil
}

// ContainerRecoveryNamespaceOf is the durable namespace every container of the
// workspace rooted at dir is labelled with (dockerrun.LabelCodeflyRecoveryNamespace),
// whatever naming scope the run that created it chose: what tells one
// workspace's containers from another's on a shared Docker daemon. It is empty
// on a host with no durable identity, where no container carries one.
//
// The scope is resolved by ContainerRecoveryScopeFor, the one recipe. Core
// exposes the namespace of a scope only through the marker it projects, so it
// is read back from a projection made and undone under the projection lock; an
// accessor on dockerrun.ContainerRecoveryScope would replace the round trip.
func ContainerRecoveryNamespaceOf(dir string) (string, error) {
	_, namespace, err := containerRecoveryLabelsFor(dir, "")
	return namespace, err
}

func containerRecoveryLabelsFor(dir, namingScope string) (string, string, error) {
	workspace := &resources.Workspace{}
	workspace.WithDir(dir)
	scope, err := ContainerRecoveryScopeFor(workspace, &environments.Environment{NamingScope: namingScope})
	if err != nil {
		return "", "", err
	}
	containerRecoveryProjection.Lock()
	defer containerRecoveryProjection.Unlock()
	previous, projected := os.LookupEnv(recoveryscope.EnvironmentVariable)
	defer func() {
		if projected {
			_ = os.Setenv(recoveryscope.EnvironmentVariable, previous)
		} else {
			_ = os.Unsetenv(recoveryscope.EnvironmentVariable)
		}
	}()
	if err = dockerrun.SetContainerRecoveryScope(scope); err != nil {
		return "", "", err
	}
	return recoveryscope.Inherited()
}

// A CLI dependency bump says nothing about the separately compiled agent.
// Require its acknowledgement before Init can create any Docker resources.
func (runner *Runner) validateContainerRecovery() error {
	if runner.runtimeContext == resources.RuntimeContextNative || runner.runtimeContext == resources.RuntimeContextNix {
		return nil
	}
	// Compare against what THIS flow projected, never the live process
	// variable: a concurrent flow overwrites that variable, while the agent's
	// acknowledgement was captured when it was spawned (and a cached agent's
	// when some earlier flow spawned it). Reading the variable here reports a
	// correctly rebuilt agent as stale.
	return validateContainerRecovery(runner.instance, runner.containerRecoveryIdentity)
}

func validateContainerRecovery(instance *services.Instance, expected string) error {
	return instance.RequireContainerRecoveryScope(expected)
}
