package run

import (
	"fmt"
	"strings"

	"github.com/codefly-dev/core/resources"
)

// Run codefly frontend companion
var withCLIServer bool

// Open the dashboard in the default browser once the CLI server is up.
// Requires --cli-server.
var openDashboard bool

// Headless mode: no TUI, plain log output (auto-enabled when no TTY)
var headless bool

// Path where to find the service
var servicePath string

// Output environment variables
var outputEnv string
var outputEnvService string
var recoverServiceOnce string

// Remote services
var remotes []string

// Silent services in the CLI
var silent []string

// Services to omit from the dependency graph for this run.
var excludeDependencies []string

// excludeWorkspaceConfigurations are workspace configuration groups the run
// leaves out, as a run profile's exclude-workspace-configurations does.
var excludeWorkspaceConfigurations []string

// Named workspace run profile.
var profile string

// Runtime contexts this run selects for some of its services, over the launch
// context and over preferences.codefly.yaml: each entry is "<service>=<context>"
// or "agent:<agent>=<context>".
var runtimeContextFor []string

// RuntimeContextForUsage documents --runtime-context-for.
const RuntimeContextForUsage = "Runtime context of one service or of every service of an agent, for this run (repeatable): <service>=<context> or agent:<agent>=<context>, e.g. billing/orders=container"

// parseRuntimeContextFor reads --runtime-context-for into the run's own runtime
// selection. It only reads the shape: core validates the contexts and resolves
// the services against the composition, with the run profile's.
func parseRuntimeContextFor(entries []string) (*resources.RuntimePreferences, error) {
	var selection *resources.RuntimePreferences
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		target, selected, ok := strings.Cut(entry, "=")
		target, selected = strings.TrimSpace(target), strings.TrimSpace(selected)
		if !ok || target == "" || selected == "" {
			return nil, fmt.Errorf("--runtime-context-for %q is malformed: expected <service>=<context> or agent:<agent>=<context>", entry)
		}
		if selection == nil {
			selection = &resources.RuntimePreferences{ByAgent: map[string]string{}, ByService: map[string]string{}}
		}
		into, key := selection.ByService, target
		if agent, named := strings.CutPrefix(target, "agent:"); named {
			into, key = selection.ByAgent, strings.TrimSpace(agent)
		}
		if previous, repeated := into[key]; repeated && previous != selected {
			return nil, fmt.Errorf("--runtime-context-for names %q twice, as %q and as %q", target, previous, selected)
		}
		into[key] = selected
	}
	return selection, nil
}

// With fixture across the runtime
var fixture string

// Workspace environment selected for this run. The default preserves the
// historical local-development behavior; production-shaped local runs opt in
// explicitly with --env.
var environmentName string

// Per-service runtime overrides: each entry is "service:KEY=VAL".
var setOverrides []string

// Runtime overrides the run path derives itself, keyed by module-qualified
// unique so they target exactly one service: <module>/<service> -> KEY -> VAL.
// Assigned (never appended to) on every run so a repeated in-process
// invocation cannot carry a previous run's value forward.
var derivedOverrides map[string]map[string]string

// Module-qualified uniques of the services this run starts as roots beside the
// first one named. Assigned (never appended to) on every run, like
// derivedOverrides, so a repeated in-process invocation cannot carry a previous
// run's roots forward.
var runCoRoots []string

// Scope for the runtime: affect ports to avoid conflict with run
// Useful for testing/CI
var namingScope string

// Help text for the port-isolation flags. Shared so `run service` and `run
// solution` describe the same mechanism identically and cannot drift.
const (
	NamingScopeUsage    = "Runtime naming scope: fold a scope into port derivation for a disjoint port set (parallel runs / test encapsulation)"
	TemporaryPortsUsage = "Run this flow as a disposable invocation: OS-probed ephemeral ports plus a generated naming scope isolating its agents, containers and runtime state (advanced; not previewable via `show network`). The Codefly SDK sets it for test-owned dependency stacks. Passing --naming-scope wins, and passing it empty asks for no scope at all"
)

// namingScopeExplicit records whether --naming-scope was passed at all, so an
// explicit empty value can clear a workspace-declared scope while an absent
// flag keeps it.
var namingScopeExplicit bool

// temporaryPorts marks this run as a disposable invocation: OS-probed
// ephemeral ports, and a generated naming scope for every other resource the
// run owns. The Codefly SDK enables this for test-owned dependency stacks so
// independent package test processes cannot collide with each other.
var temporaryPorts bool

// pinsAlreadyResolved records that the caller materialized this workspace's
// composed pinned modules before delegating to the run path, so the run path
// does not repeat it: `run solution` materializes unconditionally, and a second
// pass would re-attempt a pull that already failed in the same invocation — a
// wasted round trip and a duplicate warning for a request nothing has changed
// since. Set and cleared around the delegation, so a repeated in-process
// invocation cannot inherit it.
var pinsAlreadyResolved bool

// Runtime context
var runtimeContext string

// Don't run dependencies
var standAlone bool

// Only run dependencies
var excludeRoot bool

// load only mode
var loadOnly bool

// init only mode
var initOnly bool

// startDocker auto-starts a local Docker engine (OrbStack/Docker Desktop/colima/…)
// when a service can only run under Docker and the daemon is not reachable.
var startDocker bool
