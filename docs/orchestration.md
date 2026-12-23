# Orchestration Engine

The orchestration engine is the core of the codefly CLI. It coordinates multi-service lifecycles by building a dependency DAG and executing actions through a policy-driven playbook.

## Architecture Overview

```
                    ┌──────────────────────────────────────────────────────┐
                    │                      Flow                           │
                    │                                                      │
                    │  ┌─────────┐   ┌──────────┐   ┌──────────────────┐  │
                    │  │  World  │   │ Playbook │   │  StateManager    │  │
                    │  │         │   │          │   │                  │  │
                    │  │ - Env   │   │ - Policy │   │ - Endpoints      │  │
                    │  │ - Mode  │   │ - DAG    │   │ - NetworkMappings│  │
                    │  │ - Deps  │   │ - Actions│   │ - Configurations │  │
                    │  └─────────┘   └──────────┘   └──────────────────┘  │
                    │                     │                                │
                    │         ┌───────────┴──────────┐                    │
                    │         │         Hub           │                    │
                    │         │  ┌───────┐ ┌───────┐ │                    │
                    │         │  │Manager│ │Manager│ │                    │
                    │         │  │(svc A)│ │(svc B)│ │                    │
                    │         │  └───┬───┘ └───┬───┘ │                    │
                    │         └─────┼──────────┼─────┘                    │
                    └───────────────┼──────────┼──────────────────────────┘
                                    │          │
                              ┌─────┴──┐  ┌───┴────┐
                              │ Runner │  │ Builder│
                              │        │  │        │
                              │ Agent  │  │ Agent  │
                              │ (gRPC) │  │ (gRPC) │
                              └────────┘  └────────┘
```

## Flow

The `Flow` is the top-level coordinator. It holds the workspace context, the service dependency graph, and orchestrates everything.

**Creation:**

```go
flow, err := orchestration.NewFlow(ctx, workspace, module, service, env, mode, opts...)
```

**Modes:**

| Mode | Description | Terminal Action |
|------|-------------|-----------------|
| `RunMode` | Start services locally | `RuntimeStart` |
| `TestMode` | Start services, then run tests | `RuntimeTest` |
| `BuildMode` | Build container images | `BuilderBuild` |
| `SyncMode` | Sync service configs | `BuilderSync` |
| `DeployMode` | Deploy to environment | `BuilderDeploy` |

**Lifecycle:**

1. `NewFlow()` -- creates the flow with dependency graph, network manager, configuration manager
2. `InitManagers()` -- creates a Manager (Runner + Builder) for each service in dependency order
3. `Load()` -- loads configurations, creates the Playbook with the appropriate Policy
4. `Start()` / `Test()` / `Build()` / `Deploy()` -- executes the playbook
5. `Stop()` / `Shutdown()` -- graceful teardown, in reverse topological layers (see [Teardown](#teardown))

**Key options:**

```go
flow.WithStandAlone(true)           // Don't start dependencies
flow.WithExcludeRoot(true)          // Start dependencies only, skip target
flow.WithCoRoots("quill/backend")    // Start more roots against this same graph
flow.WithRuntimeContext("nix")      // Set runtime context
flow.WithFixture("seed")            // Use named test fixture
flow.WithRemotes([]*Remote{...})    // Use remote services for some deps
flow.WithOutputEnv(".env")          // Export the origin service's runtime environment
flow.WithOutputEnvService("api/web") // Or select one dependency explicitly
flow.WithLoadOnly(true)             // Stop after Load phase
flow.WithInitOnly(true)             // Stop after Init phase
```

### Roots

A flow starts from its **origin** — the service it is named, reported and
attributed failures by. `WithCoRoots` adds further roots to that same flow, which
is what lets a composition run several solutions against one host graph instead
of one `codefly run` per solution.

The run's service set is the union of every root's dependency closure plus the
co-roots themselves, so a service two roots share is started once. Three
consequences are worth knowing when changing this code:

- The playbook is seeded once per root, in one action group. Shared dependencies
  are de-duplicated by the action manager, not by the seeding.
- `Playbook.Begin` narrows the policy's graph to the root's closure only when
  there is exactly one root. With several, narrowing to any one of them would
  make the others unresolvable, so `InitManagers` scopes `world.Dependencies` to
  the run's own service set up front instead. That scoping is what keeps
  propagation to a service's dependents from naming a service the flow has no
  manager for.
- Barriers that stop the playbook (`--load-only`, `--init-only`) wait for *every*
  root to reach them; stopping at the first would leave the others unstarted.

`--stand-alone` carves the origin out of its own graph, so the run command
rejects it alongside more than one root. `--exclude-root` leaves out the origin
alone, the first service named: the services named after it are still roots the
run starts, which is how a dependency session (the SDK's `WithCoRoots`) starts a
service its journey needs and nobody's closure reaches.

### Module closure

`codefly run` passes `WithRunModuleClosure(<module per root>)`, which derives the
modules of the run from its roots and the dependencies each service declares,
resolved against the workspace's module list as a **pin set** — where a module
named X comes from, not which modules take part. A module nothing reaches is
absent from the graph, and a declaration reaching a module the workspace does not
pin is refused up front, naming the service that asked, instead of coming up with
no endpoints.

The closure is also where a run's endpoint visibility is judged, through the same
core implementation `Workspace.ValidateServiceDependencies` uses, so a graph that
runs is a graph that validates. The verdict is scoped to the closure: a violation
no root reaches belongs to the runs that do reach it, and to the workspace-wide
pass.

Only the graph is narrowed. Workspace configurations and run profiles are
declared by the composition, so they stay resolved against all of it. Every other
entry point (build, test, deploy, sync) names no seeds and keeps the whole pin
set.

## World

The `World` holds shared state that all managers can access:

- `Env` -- target environment (local, staging, production)
- `Mode` -- current execution mode
- `Workspace` -- the workspace resource
- `Dependencies` -- the service dependency DAG (`architecture.ServiceDependencies`)
- `SharedState` -- the `StateManager` for cross-service state
- `LocalNetworkManager` -- assigns ports and network mappings for local runs
- `RemoteNetworkManager` -- manages port-forwarding for remote services
- `ConfigurationManager` -- loads and distributes service configurations

### Workspace configuration groups

SDK dependency sessions receive these groups through the CLI configuration RPC,
including excluded-root consumers. The RPC uses the same resolver as a running
service, preserving endpoint resolution and credential withholding.
It refuses what a run refuses: a group the excluded root declares and the
workspace does not provide fails the session (`no configuration found for
<group>`), as it fails that root's own start. A module's own workspace does not
provide the groups its composition supplies, nor the ones the module ships for
its consumers (an in-repo module's `configurations/` is read only where the
module is composed from elsewhere), so a suite booting there leaves them out by
name: `--exclude-workspace-configuration`, which the dependency SDK passes for
`WithExcludedWorkspaceConfigurations`.
The current dependency RPC resolves references for the service's selected runtime
context; the SDK process must use that same context. An excluded SDK consumer's
saved container preference does not negotiate a native test process's context.
The Core SDK also does not remove previously injected keys on refresh until the
session is released. One-shot native admission evidence does not qualify either
mixed-context selection or removal of credentials during refresh.

Every path that delivers workspace configuration groups to a service resolves
them in one place, `pkg/orchestration/workspace_configurations.go`, by one rule:

    the groups a service receives = the groups it declares
        (`workspace-configuration-dependencies`)
      ∪ the groups the composition root provides run-wide,
        except the declared-only ones
      − the groups the selected run profile excludes

The render-owned `module-authority` group is supplied per workload by the
render's projection: the workload's mesh principal (the SPIFFE ID of the
ServiceAccount its pod runs as), the host's two audiences and the internal
token. Every resolution path, including runtime-init, local runs and CI
compile/lint/test, omits the group from manager dependencies and
composition-root inheritance; the render refuses an authored file for it. A
native run that declares a host supplies it the way the render does; elsewhere
it supplies no values and each service decides whether it can run without
them. `doctor workspace` reports it as supplied on local k3d and warns
elsewhere: "supplied only by a local k3d or cell render; absent here". See
[module authority](module-manifests.md#local-runs)
for its values and environment requirements. No group carries a certificate:
a workload's transport identity is the mesh's, never a file it reads.

The `egress` group is generated too, from the environment's `egress:` block:
a service that declares it in `workspace-configuration-dependencies` receives
`HOSTS`, its own declared external hosts as comma-separated `host:port`
(sorted, every port explicit, 443 where the declaration names none) — the same
list the cell file carries for it, so the cell's allowance and the service's own
check never disagree — and `HOSTS` empty when the environment declares no egress
for it. Every path delivers it the same way, from the shared resolution: a
native or container `codefly run` and a render alike (the process reads
`CODEFLY__WORKSPACE_CONFIGURATION__EGRESS__HOSTS`). Like `module-authority` it
is never a manager dependency, a render refuses an authored file for it, a run
profile can exclude it, and `doctor workspace` reports it as generated on every
environment.

An optional group — `runnable-bindings`, which `codefly generate
runnable-bindings` writes nothing for when the environment prepares no binding
(`environments.OptionalWorkspaceConfiguration`) — that the workspace does not
provide is left out the same way on every path: a service that declares it
receives nothing for it and reads each key as not configured. A provided one
is delivered like any other group, and one two composed modules define
differently is still refused.

The same group is **declared-only** (`environments.DeclaredOnlyWorkspaceConfiguration`):
generation writes it to the composition root, which would otherwise make it
run-wide, but it reaches only the services that declare it, in a run and in a
render alike — the consumers `codefly doctor workspace` names as requiring it.
It holds one prepared value per operation of every composed module, so handed
to every service a composition of a hundred operations outgrew a native
process's environment (#1256); no other service reads it. The plan gate reads
the root's names through the same rule, so it never holds a service to a group
it does not receive.

**Addresses are kept across a reload.** `Runner.Init` pins the host ports a
service was accepted at through core's port-override seam
(`RuntimeManager.WithPortOverrides`), so every later proposal for it, a hot
reload or a propagated re-initialization, offers the same ones; under
`--temporary-ports` nothing else would. `StopIfNeeded` spares a hot-reloading
agent's process only while the addresses it was started with are still the
accepted ones (`addressesMoved`). `Runner.hostRoutes` derives the gateway's
route carriers on every ask, never from a first-ask memo, and the output
environment file is a map rewritten whole on every write.

**Extending a running flow.** `Flow.Extend(ctx, reloadedWorkspace, roots)`
admits the roots a reloaded workspace composes that the run did not start:
the composition is replaced in place (the configuration manager and its local
reader read the pointer the run started with), the dependency graph is rebuilt
and scoped to the run, the live start policy follows it, the managers of the
services not yet managed are spawned and registered in the hub (locked, since
the playbook reads it while the run extends), the configuration manager admits
them, and each new service is driven through Load, Init and Start in
dependency order, reaching Running through the same hook as every other
workload. Nothing already running is restarted: an admitted service's actions
fan out to nothing, and the playbook is never re-seeded. Every `codefly run`
(service, solution, workspace) calls it on `SIGUSR1`, after the native cluster
admitted the new identities, for the roots the composition names that neither
the run nor the composition it started from knew. `Flow.Withdraw` is the
narrowing: the co-roots a reloaded composition dropped leave the run, the
graph, module seeds and live start policy are rebuilt from the roots that
remain, and the services only the dropped roots needed are stopped,
dependents first, and leave the hub; the origin service is never withdrawn.

**A native run listens on loopback.** The native address core allocates a
service (`network.Native`) is a loopback address, and it is the address the
service's own `CODEFLY__ENDPOINT__…` carrier hands it to listen on; a service
listens on exactly that host, and only the environment's `host.gateway` may
be reachable off loopback — the laptop's stand-in for the mesh's reachability
rule. The flow checks it once a service is Running (`pkg/orchestration/loopback.go`):
one connect attempt per port on each of the machine's non-loopback addresses,
and a warning naming the service, its agent and the address that answered.

The composition root's own `configurations/<profile>/*` (and any
invocation-scoped override) reach **every** service of the composition, so a
composed module's service reads a root-provided value without redeclaring it. A
group a composed module ships reaches only the services that declare it.

**The rendered deployment is the source of truth for manager-resolved groups,
and the local run resolves the identical set.** For a run of the whole
composition, `codefly run` and `codefly deploy gitops render` hand a given service
the same group names and keys inside them *except where a rule below removes a
key from both* — a credential the service does not declare is withheld in each
path, not in one.
Where a key reaches both, only the address family differs: a value naming
`${endpoint:<module>/<service>/<endpoint>}` resolves to the producer's loopback
address for a local run and to its in-cluster address in a render.

The claim is about the two paths agreeing, not about every key arriving. An
earlier wording said "the same keys inside them" without that qualification,
which the credential rule and the three asymmetries both contradict.

Three named asymmetries remain, below, and they are the reason that sentence says
*a run of the whole composition*. **Every one of them leaves the run with fewer
values than the render, never the reverse** — the direction that cannot produce
"works locally, dials something unconfigured once deployed". A deployed workload
never loses a value because of how someone ran things locally.

A render that resolved fewer groups than a run would make "works locally, dials
something unconfigured once deployed" a property of the pipeline rather than a
mistake anyone made — the root supplies a value every service can read, the run
delivers it, and the deployed service starts without it, naming a key it never
saw or, worse, not noticing. A run resolving fewer would hide the mirror-image
fault equally well. `TestRenderAndRunDeliverTheSameWorkspaceConfigurationGroups`
renders a fixture composition both ways and diffs the per-service group set *and
the keys of each group*; both diffs must be empty.

#### The set is selected before anything is resolved

The whole effective set drives producer discovery, and that ordering is the
correctness condition rather than a tidiness one.

Core resolves the root's run-wide groups **leniently**: a value whose
`${endpoint:…}` a given consumer cannot resolve is dropped for that consumer
rather than failing it, and an information block whose every value was dropped
goes with them (core #393 — the leniency exists because a run-wide group reaches
leaf services that never declared the producer). So a resolution that discovered
producers from the declared groups alone deleted a root group's endpoint values
from every service that did not declare the group, and a root group holding
nothing but references disappeared whole, with no error anywhere. A group holding
one literal beside its references keeps its *name*, which is why a parity
assertion over group names cannot see the loss.

Two things prevent it, and both are needed:

- `effectiveWorkspaceConfigurationGroups` selects declared ∪ root − excluded
  **before** `referencedProducerMappings` runs, so a reference carried by a group
  the service never declared still gets its producer's addresses bound.
- `refuseDroppedWorkspaceConfigurationValues` runs **after** resolution and
  compares what was asked for with what arrived: every value whose loaded form
  carried a reference must still be there. It reads the outcome rather than
  predicting it, and that distinction is load-bearing — an earlier revision
  predicted, asking whether the bound mappings held an endpoint of that identity
  and treating yes as resolution, so a mapping with no instance for the
  consumer's network access, an instance with an empty address, and a reference
  missing its endpoint component all read as resolved while core dropped the
  value and returned no error. Core's interpolation is the only thing that knows
  whether it succeeded.

  What a missing value means depends on the path, and in a render it does **not**
  depend on run membership:

  - A **render** refuses whenever the producer is a service of the workspace. A
    deployed address is a pure function of identity and namespace, so it exists
    for any service the workspace has — including one this render's flow does not
    cover, which is the normal case: a render flow covers one root service's
    build closure (`Flow.managerDependencies` → `Dependencies.Restrict`), and a
    root group's reference adds no edge to it. Judging a render by run membership
    exempted exactly the #882 case. There is no excused drop left here: a
    producer the workspace does not have was the last one, and it is refused
    before the outcome is examined at all.
  - A **run** drops, with a WARN. A local address exists only for a service of
    this run, so a producer outside it could never resolve here, and one inside
    it may simply have no address yet.

#### A composition-root group is not a way around an export boundary

Widening the set that resolves widens what must be *checked*, and the check did
not follow at first. Core's plan-time check
(`configurations.CheckEndpointReferences`) validates every reference a consumer
receives — it is well formed, the producer is a service of the workspace, that
producer declares the endpoint named, and the endpoint is visible to the
consumer's module — but it iterates the consumer's
`workspace-configuration-dependencies`, **the declared groups only**. Its own
comment gives the reason the visibility rule is there at all: without it,
*declaring the group instead of the dependency would be the way around
visibility*.

While the render resolved declared groups only, a service that did not declare a
root group never had the producer's mappings bound, so the boundary held by
accident. Once every root-referenced producer is bound for every service, two
things would otherwise follow:

- a root group carrying `${endpoint:platform/authority/admin}` where that
  endpoint's visibility is `private` would hand its address to **every** service
  of the composition, with nothing refusing it;
- a typo'd producer in a root group — the one kind of group no service declares,
  so the plan check never saw it — would be dropped from **every** service in
  silence, which is the cli#882 fault itself.

Both are checked now by handing core's own check the **effective** set in place
of the consumer's declared one — core's rule reaching core's verdict over the
wider set. Where each is *refused* differs, deliberately:

- **A visibility violation is refused everywhere**: at the plan gate
  (`CheckConfigurationReferences`, before anything is built or started) and
  again when the value resolves
  (`checkEffectiveWorkspaceConfigurationReferences`).
- **A producer the workspace does not have is refused in both places**, by
  core's own verdict. It used to be refused at the gate and merely dropped by
  the resolution — the division this package has for declared groups — until a
  dynamic review showed that to be a fail-open rather than a division: a typo
  supplied through an invocation-scoped override reached the resolution while the
  gate was still reading the configurations off disk, so nothing refused it
  anywhere and the value was quietly absent. A guard that is only correct while a second guard is
  also correct is not a guard.

The gate reads the configurations **the run will actually resolve**, through
`WorkspaceConfigurationsForChecking`, which loads a configuration reader rather
than reading the directory. That is the only way to see an invocation-scoped
override from outside core, because core applies them inside the loader
(`applyWorkspaceConfigurationOverrides`), and it matters twice over: a
`${endpoint:…}` an override supplies is checked like any other, and a group an
override makes composition-root — the run itself is supplying the value, so it
reaches every service — is recognised as one.

**A render or a deploy refuses to start while an invocation-scoped override is
set.** The loader applies it before anything resolves, so its values would be
baked into the committed manifests, and an override makes its group
composition-root even on a name a composed module provides — so it reaches every
rendered service, not only the ones that declared the module's group. The carrier
belongs to integration harnesses running against a throwaway workspace, so
`NewFlow` refuses it in snapshot and deploy modes and a local run is untouched
(`refuseInvocationOverridesInARender`). Asking an operator not to set it was
advice, not a guard.

**An invocation-scoped workspace configuration override is not `--set`.** It is
carried in `CODEFLY__WORKSPACE_CONFIGURATION_OVERRIDES`, core's private
SDK-to-CLI carrier, which an integration harness sets; the CLI itself sets it
nowhere and has no flag for it. `codefly run --set <service>:KEY=VAL` is a
different mechanism — a per-service runtime environment override, documented in
`docs/commands.md` — and a `${endpoint:…}` written in one of those is neither
checked nor interpolated. An earlier revision of these docs named `--set` here;
that was wrong, and an operator reading it would have believed a reference they
typed on the command line was being checked.

**One snapshot orders the run, checks it, and resolves it.** `NewFlow` takes that
same invocation-aware read once and uses it for the dependency graph's ordering
edges as well, because two reads were a fault: the graph used to be ordered from
the directory while the gate validated the overridden values, so an override
that redirects a reference to a *different* producer left the run's closure
holding the producer named on disk. The gate then accepted the new reference —
nothing is wrong with it — and the resolution dropped the value, because core
drops a reference to a producer the run does not contain rather than failing the
consumer. Delivered false, error nil: cli#882's own shape, reached through the
mechanism added to check for it. A snapshot that cannot be taken is not fatal in
`NewFlow` itself — every mode that resolves a configuration passes the gate,
which fails closed, and the modes that skip the gate (build, sync) resolve none.

Loading a reader is also what fixes the lifecycle: this gate runs inside
`InitManagers`, and the loader the flow registers only populates its
composition-root names in `Load`, which runs afterwards. Reading that loader
here returned nothing, so the gate quietly checked declared groups only. The
same call is the single place the composition-root names are derived, so there
is no CLI-side "not `ComposedBy` ⇒ root" rule any more: it asks core's loader.

Root groups are judged against the **whole workspace**, not the plan's graph. A
root group reaches every service of every run, including a module-closure run
whose graph is a slice of the workspace, and judging it against that slice would
report a real producer as "not a service of this workspace" and refuse the run.
Whether a producer is in *this* run is not a plan-time question.

A group a consumer **declares** is judged against the plan's graph and, beyond
it, every other service of the workspace except one this run excludes. A
module-closure run includes producers of groups its services declare, using
Core's configuration-reference closure option with the same invocation snapshot
used for graph edges and validation. Thus a hop's generated routes bring their
producers into the run. Root-only groups do not grow the module closure; a
reference to a producer outside that run is dropped at WARN with its consumer,
value and producer named. Endpoint existence and visibility still apply. A
producer the workspace lacks is refused, and an explicit run exclusion
(`--exclude-dependency` or a run profile) coupled to a declared reference is
refused rather than silently dropping that value.

##### What this refuses that used to be tolerated

This is a **behaviour change for existing compositions**, and it can refuse a
render or a run that worked before. Two shapes:

- An endpoint with **no `visibility:` at all defaults to `private`** (core's
  `Endpoint` post-load). So a composition-root group referencing such an
  endpoint used to have that one value quietly dropped for every service outside
  the producer's module, and now fails them by name — in `codefly run`, in a
  render, in `codefly doctor` and in CI. The value was never reaching those
  services; what changes is that they say so instead of starting without it,
  which is the whole point of #882. The fix in the composition is to declare the
  visibility the reference needs (`internal`, which permits every module of the
  composition, or `public`), or to stop referencing a private endpoint from a
  group every service receives.
- Since core v0.14.0 a visibility is **reach only** — `private`, `internal` or
  `public` — and nothing else loads: the former `visibility: module` is refused
  at load, and an authored `allow-modules` is refused by the key's presence
  before it is decoded, in any spelling and with any value. Which modules *do*
  reach an internal endpoint is the **derived** allow-list
  (`Workspace.DeriveAllowModules`, joined from the consumers' declared service
  dependencies) — a deployment-time record for mesh policy, and never an input
  to whether a consumer may reach it (`resources.Endpoint.AllowsModule`). This
  package never consults it to decide a hand-out, because core's plan-time
  check judges by reach alone and the two would otherwise disagree. Whether an
  endpoint has an address reachable from outside the workspace is its
  **`exposure`** (`public` or `none`), which every public endpoint must state;
  a visibility never says whether an address exists.

A root group's reference to a producer the workspace does not have is also
refused at the plan gate now, where before it was dropped for every service in
silence.

##### Checking a reference and resolving it are two different selections

Handing core's check the effective set closes the group-as-a-way-around-visibility
hole. It does **not** make the check and the resolution agree about *which*
endpoint a reference names, and an earlier revision of this document claimed it
did:

- `configurations.checkEndpointReference` walks the producer's **manifest
  endpoints** and returns on the first one the reference matches.
- `resources.resolveEndpointReference` walks the **bound mappings** and returns
  the first one that matches *and* has an instance for the consumer's network
  access, falling through to the next match otherwise.

A reference may name an API rather than an endpoint
(`${endpoint:platform/authority/rest}` where the producer declares two `rest`
endpoints), in which case it matches both. The check then passes on whichever
comes first in the manifest, and the resolution can pick the other one — because
the agent published the mappings in a different order, or because the endpoint
the check approved has no instance for this consumer's access (an agent may drop
a view it cannot serve). With a public and a private endpoint sharing an API,
that hands a private endpoint's address to a consumer whose module may not reach
it, with no error anywhere.

So the bound set is filtered as well: `World.exportableTo` keeps only the
mappings whose endpoint passes `resources.ValidateEndpointVisibility` for the
consumer's module — core's rule again, applied to what the resolution walks
rather than to what the check reads, and judged on the producer's **whole
declaration** (`resources.Endpoint.Declaration()`: reach, location and
exposure), so a declaration the model cannot judge is refused as invalid rather
than treated as reachable. A private sibling is then not in the set to fall
through to. It narrows only, and never within a module:
`ValidateEndpointVisibility` returns nil when the consumer and the producer share
one, so a service reading its own module's endpoints is untouched.

**Which endpoint a reference names is core's answer, not this package's.**

`resources.SelectEndpointForReference` (core#702) answers it once, and both
core's plan-time check and core's resolution ask it:

- an endpoint whose **name** is the reference's token wins, and nothing else may
  answer — not a sibling bound earlier, and not a sibling that has an address for
  this consumer's access when the named endpoint does not;
- an exact name the consumer may **not** reach is **refused** with the
  visibility reason, never replaced by a permitted sibling sharing its API;
- with no exact name, the candidates are the API matches the consumer may reach,
  and the reference must come to exactly **one** — several are **ambiguous and
  refused** rather than settled by declaration order;
- candidates are scoped to the producer the reference names, so another
  service's endpoint sharing the token is not a candidate.

The resolution then binds **only the selected endpoint**, by name. So order is
not part of the answer, a sibling can never answer, a producer publishing several
mappings for one endpoint is simply several places to look, and an endpoint with
no address for this access is reported as that rather than substituted.

This package passes core the two inputs it cannot read off the mappings —
`ForConsumerModule(consumerModule, declaredEndpoints)`: who the consumer is,
which is the export boundary, and what each producer declares, which is the only
input distinguishing *the endpoint you named is not running* from *you named an
API*. The manifest comes from the same producer lookup the plan gate reads, so
the manifest the resolution selects against and the one the check judges against
are one source.

It used to model this here instead, because core matched by API and took the
first match: a removal pass that unbound a producer's endpoints that were only
ever the wrong answer, an ordering pass that arranged one mapping list so every
reference met its own endpoint first, refusals for the pairs no order could
serve, and finally a verification pass that replayed core's scan over the list it
was about to hand over. That is 615 lines, and it is gone. Four review rounds
each found the model diverging from core somewhere new — the last in an
interaction between two individually-correct rules, found by a random search
rather than by reading. A caller can order and prune the mappings it hands over,
but it cannot stop core matching by API, so every rule it writes to compensate is
a second model of a scan it does not own.

Two compositions changed outcome with the move, and both are improvements:

- a reference naming an endpoint **private** to the producer's module is now
  refused with the visibility reason, where it used to be answered quietly by the
  public endpoint sharing its API. That case was named here as an open gap;
- endpoints named after each other's APIs — (name `grpc`, api `rest`) and
  (name `rest`, api `grpc`), both referenced by name — now both resolve. They
  needed contradictory orders and so were refused; nothing was ever wrong with
  that composition.

Refused references arrive as core's own structured findings, so they carry a
consumer, a group, a key and a reason rather than one opaque message. The
`codefly doctor` line for an ambiguous finding still falls through to the generic
remediation, which is a follow-up named in the PR.

- **A mapping that does not say which endpoint it is does not get bound.** The
  filter identifies a mapping by its endpoint's name, with the mapping's API
  checked for consistency against the manifest. Matching a nameless mapping by
  API cannot establish which endpoint carries the address: a mapping of
  `{Name: "", Api: "rest"}` holding the private endpoint's address was judged
  against the first API match, approved as public, and then returned by core's
  interpolator, which matches the retained mapping by API.

Together they leave one identified endpoint per mapping, and — for a reference
whose exact name the consumer may reach — one candidate for the resolution to
pick. **What they do not cover:** an exact name the consumer may *not* reach
loses to a permitted API sibling, and manifest order then decides which address
the value gets, with no error. That case is a follow-up, named in the PR, and the
honest form of it is to refuse with the visibility reason rather than resolve to
something else. The durable fix is still core's: judge visibility for **every**
endpoint a reference can match, prefer an exact name, refuse an ambiguous one,
and resolve only to the endpoint that was judged.

##### A composition root's credentials are not run-wide

A root group's non-secret values reach every service. **Its credentials reach
only the services that declare the group** (`workspace-configuration-dependencies`),
in a run and in a render alike — `withheldCredentials`, decided once per service
and used by the reference check, producer discovery, the plan gate and delivery.

The reason is that making the render resolve root groups, which is the #882 fix,
would otherwise have widened least privilege as a side effect. Before it, a
render delivered declared groups only, so a root group's credential reached the
services that declared it. Afterwards every workload of the composition would
receive every root credential as a mandatory `secretKeyRef`: compromising any one
service would yield all of them, and the environment's store would hold a copy of
each credential per service. Nothing about #882 asks for that.

Both delivery paths withhold, so the parity this section is about is intact — the
run does not give a service a credential its deployment lacks, and the render
does not give it one the run lacked.

A **structured** secret — `configurations/<profile>/<name>.secret.yaml`, which
core loads as an information block with no key/value entries — is withheld whole,
by group. It also has to be: a promotable render refuses a structured secret
outright ("requires typed Kubernetes key references"), so while the root's
`.secret.yaml` reached every service, no service of the composition could be
rendered at all.

And the decision is made **before** anything is checked or resolved, in the
resolution **and at the plan gate**. A value a service does not receive imposes no
obligation on it: a withheld credential whose `${endpoint:…}` names an endpoint
private to the producer's module, or a producer whose address nothing can derive,
used to refuse the render of every service that would never read it — and, while
only the resolver was fixed, still refused their *plan*, which stops `codefly
run`, a render, a dev deploy and `codefly doctor` alike. A guard that refuses
what the thing it guards would have allowed is a contradiction, not a division of
labour. The same reference still refuses the service that *declares* the group,
which is where the obligation belongs.

One step is **not** fixed here: core resolves every root group's secrets inside
`GetCompositionRootWorkspaceConfigurations`, before the CLI can remove what this
service does not receive. So a withheld credential is still read from the secret
backend for a consumer that will never get it, and a missing backend or a failed
authentication fails that consumer's resolution. The value is discarded before
delivery — it reaches no workload, no manifest and no store plan — but the read
happens. Fixing it needs a core API that resolves a named subset; it is listed
with the other core changes below. What an operator meets is that a service
needing a root credential must say so, which is the same thing a declared group
has always required. "Credential" is the render's own classifier: an explicit
`secret:` flag, or a credential-named key (`resources.IsSensitiveKey`) — exactly
what promotes a value to a `secretKeyRef` and what `codefly deploy secrets` plans
a store entry for.

**The durable fixes are in core,** and the above are shims until they land:

- let `configurations.CheckEndpointReferences` take the effective group set, so
  the plan-time check and this resolution stop being two selections of the same
  thing;
- make `configurations.checkEndpointReference` and
  `resources.resolveEndpointReference` agree on which endpoint a reference names
  — judge every endpoint a reference can match, or refuse an ambiguous reference,
  and resolve only to the endpoint that was judged;
- give `configurations.Manager` an accessor for the composition-root group names
  it accumulates across **all** its loaders (in `LoadConfigurations`), so the CLI
  can read the manager's union instead of binding the capability on the one
  loader it registers;
- let a run profile exclude a composition-root group that no service declares:
  `resources.ResolveRunProfile` builds its inventory of known group names from
  service declarations, so such a name is rejected as unknown and the group
  cannot be excluded at all;
- ~~let the dependency mappings a consumer is handed be what
  `PermittedDependencyEndpoints` grants~~ — closed by core v0.14.0 (core#717):
  every verdict on an edge takes the composition's provenance (the
  `*resources.Workspace`) first, and `StateManager.GetDependenciesNetworkMappings`
  now resolves what it hands out through
  `resources.ResolveDependencyNetworkMappings(workspace, …)` — the edge by the
  provenance of its two ends (a solution reaches modules only through the host),
  then each endpoint by the producer's export, run-stage dependencies only —
  before anything reaches an agent request, the output environment file or the
  SDK's `GetDependenciesNetworkMappings`. A hand-out with no composition is
  refused (`resources.ErrUnjudgedProvenance`) rather than assumed to be a
  module's. `World.exportableTo` stays as the filter over what a resolution
  walks, which also covers producer discovery;
- refuse `CODEFLY__WORKSPACE_CONFIGURATION_OVERRIDES` outside a local
  environment in the loader itself, so the guard does not depend on every caller
  having one;
- let a caller resolve a NAMED SUBSET of the composition root's groups, or
  filter before secret resolution:
  `Manager.GetCompositionRootWorkspaceConfigurations` resolves every root group's
  secrets before interpolation (`configurations/manager.go`,
  `configurations/secrets.go`), so a credential the CLI is about to withhold is
  read from the backend anyway and a backend failure fails a consumer that does
  not receive it;
- expose the manager's authoritative inventory of composition-root group names
  (the same gap as the accessor above), so a World cannot resolve groups it
  cannot classify — the CLI refuses that construction now, which is a guard on
  the binding rather than on the inventory;
- make the shared configuration resolution safe for simultaneous readers.
  `Manager.resolveWorkspaceConfiguration` mutates the loader's `Info` protos in
  place and publishes into `resolvedWorkspace` without a lock
  (`configurations/manager.go`), and the secret cache and value publication in
  `configurations/secrets.go` do the same, so two concurrent cold reads of one
  manager race. The CLI reaches it through this resolution and through
  `pkg/control/checks.go`'s `Configurations()`; the normal playbook executes
  serially, so no CLI path is known to trigger it today.

The root's group names come from the manager's own loaders (core's
`configurations.Loader.CompositionRootWorkspaceConfigurationNames`) and are bound
on the `World` at the one place a loader is registered. A `World` that cannot
name a root group would plan producer discovery without it, so
`requireKnownRootGroup` refuses such a group rather than delivering it with its
references resolved against nothing.

#### The three asymmetries that remain, and why none is the fault above

- A [run profile](commands.md#codefly-run-service)'s
  `exclude-workspace-configurations` trims the **run** only — build and
  deployment operations ignore profiles.

- **A root group's `${endpoint:…}` does not order the run.** Core's dependency
  graph orders a consumer after the producers of the groups it *declares*
  (`ServiceDependencies.addConfigurationReferenceEdges`, core
  `architecture/service_dependencies.go`, reads a consumer's
  `workspace-configuration-dependencies` and no more), so nothing puts the
  producer of a root group's reference first.

  A consumer that merely starts early still resolves, because a producer's
  address is derived from the endpoints it recorded at **Load**, and every
  service of a run loads before any initializes. Under `--temporary-ports`
  (`codefly ci`, `test --temporary-ports`) the first mapping that names a
  producer allocates its ports and pins them, so its own Init proposes the
  address its consumers already read; two services whose groups reference each
  other resolve the same way
  (`TestMutualReferencesResolveToTheAddressEachInitProposes`). The value is
  lost only where the producer recorded no endpoint at all. There it is
  dropped; a *declared* group's reference is ordered, so the same failure there
  stays a hard error.
  `TestARunWithTemporaryPortsResolvesARootReferenceBeforeItsProducerInitializes`
  pins the resolution, and `TestARenderRefusesARootReferenceNoAddressCanBeDerivedFor` pins that the
  render refuses rather than emitting a manifest with the value missing.

- **A run of fewer services than the composition does not contain the producer**
  a root group references. `codefly run payments/worker` runs the worker and its
  dependency closure, and a root group's reference adds no edge to that closure,
  so the producer is not in the run and has no local address: the value is
  dropped. The render of that same one service derives the producer's address
  anyway — a deployed address is a function of identity and namespace rather than
  of run membership — so it delivers the value.
  `TestASingleServiceRunDropsARootReferenceTheRenderResolves` pins both halves.

All three leave the **run** with less than the render, never the reverse, which
is the direction that cannot produce "works locally, unconfigured once
deployed". None of them is a reason the **render** may lose a value: a render
refuses a lost value whenever the workspace has the producer, whatever this
render's flow happens to cover.

A value dropped for any of these reasons is logged at **WARN**, naming the
consumer, the producer and the reference. Core's own drop is a DEBUG line, and a
configuration value going missing without a word is the fault this section exists
to remove.

#### A root override of a composed group: per key for a module, wholesale for a workspace

This is **core's** behaviour, not this package's, and the two halves differ in a
way worth knowing because it interacts with the rule above.

A consuming workspace that declares a group a composed module also provides wins
the name — that is the intended rule, so a solution can override a composed
configuration without redeclaring everything the host brings. For a composed
**module's** group it wins **per key**
(`configurations.composeModuleWorkspaceConfigurations`, core
`configurations/local_reader.go`):

- a key the root does not supply keeps the module's value;
- a `${profile}` requirement the root does not discharge survives the override
  and is reported, so `Load` fails naming it;
- a root value that **empties** a `${profile}` key is refused by name
  (`configurations.ErrEmptyProfileValue`), and a key the module's group does not
  declare is refused by name (`configurations.ErrUndeclaredProfileKey`) — the
  root is overriding nothing, which is a typo rather than a declaration;
- the group **stays composed**, so this package delivers it to the services that
  declared it and not to every service of the composition.

That is a change: until `core v0.9.1` the override was wholesale, which lost the
module's defaults for every key the root did not mention, discarded the
`${profile}` markers among them (so an empty override discharged a value that
must differ per environment — exactly what the marker exists to refuse) and
reclassified the group as the composition root's own, widening its delivery to
every service. It was filed as
[codefly-dev/core#693](https://github.com/codefly-dev/core/issues/693) and fixed
in [core#694](https://github.com/codefly-dev/core/pull/694), released as
`v0.9.1` and pinned here. The interim operator rule that stood in this section —
declare every key of the group or none — is gone with it.

One case still replaces whole: a group inherited from a composed **workspace**
(the product model), because the precedence there has to be decided per key for
the product model first. So when a *workspace* is the thing you compose, declare
**every** key of the group you override, or override none of them. An
invocation-scoped override is unchanged either way — still attributed to the run,
still composition-root even on a composed name.

`TestAPartialRootOverrideOverlaysAComposedModuleGroupPerKey`
(`pkg/orchestration`) pins all of this against core directly and names the core
function, so the CLI's expectations move when core's do.

One reporting gap follows from the provenance rule and is not yet addressed: an
overridden group stays attributed to its module, so `codefly doctor workspace`
credits the module and lists nothing under the workspace's own configurations,
even though the operator's file is sitting in `configurations/<env>`. The
override is applied; only the report is quiet about where it came from.

#### The consequence an operator meets

A root group's values are subject to the render's own rules, which is the point
of there being one resolved set: a credential-named value (or one declared
`Secret`) is promoted to a `secretKeyRef` on the service's own Secret rather than
rendered inline, so the environment's `service-secrets` store must hold that key
for the projected ExternalSecret to materialize it.

`codefly deploy secrets` discovers that key from the render. It does **not**
necessarily supply the value: see [the render's secret
consequence](commands.md#codefly-deploy-gitops-render-secret-consequence) for the sources its
planner can reach and the refusal it reports when none of them covers the key.

## Playbook

The `Playbook` is the execution engine. It receives actions, executes them through a policy, and produces follow-up actions.

```go
playbook, err := NewPlaybook(ctx, world)
playbook.WithPolicy(policy)
playbook.WithStoppingAfter(func(ctx, action) bool { ... })  // When to stop
playbook.WithIgnore(func(ctx, action) bool { ... })          // What to skip
```

**How it works:**

1. `Begin()` restricts the dependency graph to the target service, then seeds the initial action
2. `Work()` runs the main loop: receive action groups from a channel, execute each through the policy
3. The policy returns follow-up actions, which are sent back into the channel
4. Execution stops when the `StopAfterFunc` returns true, or the context is cancelled

**Action flow through Work():**

```
Receive ActionGroup
    │
    ├── Check PauseManager (service failing? skip)
    ├── Check IgnoreFunc (standalone mode? skip non-target)
    ├── Check previously executed (idempotency)
    │
    ├── Record action
    ├── policy.Execute(action) → next actions
    │
    ├── If pause returned → log warning, signal, continue
    ├── Add next actions to plan
    ├── Signal completion
    ├── Check StopAfterFunc → return if done
    │
    └── Send plan's actions back to channel
```

**Concurrency:** Actions at the same DAG level are grouped and sent together. The policy determines which can execute in parallel based on the dependency graph.

## Actions

Actions are the atomic units of work. Each has a `Type` and targets a specific `Service`.

**Runtime actions (for `run` and `test`):**

```
RuntimeBegin → RuntimeLoad → RuntimeInit → RuntimeStart → [RuntimeTest]
```

**Builder actions (for `build`, `sync`, `deploy`):**

```
BuilderBegin → BuilderLoad → BuilderInit → BuilderBuild → [BuilderSync] → [BuilderDeploy]
```

**Action structure:**

```go
type Action struct {
    Type    ActionType  // e.g. RuntimeLoad, BuilderBuild
    Service string      // unique service identifier: "module/service"
    Failed  bool        // marks a failing action (triggers pause/retry)
    Round   int         // execution round for ordering
}
```

## Policies

Policies implement the `PlaybookPolicy` interface and define the state machine transitions.

```go
type PlaybookPolicy interface {
    ExecutorManager                                           // Maps action → executor function
    Execute(ctx context.Context, action Action) ([]Action, error)  // Run action, return next actions
    Restrict(ctx context.Context, service string) error       // Scope the dependency graph
}
```

### RuntimeStartPolicy

Used for `codefly run service`. State machine:

```
RuntimeBegin → RuntimeLoad (for all services in dependency order)
RuntimeLoad  → RuntimeInit (once load completes)
RuntimeInit  → RuntimeStart (once init completes)
RuntimeStart → done (service is running)
```

At each transition, the policy checks the dependency graph: if service B depends on service A, then B's `RuntimeLoad` won't fire until A's `RuntimeLoad` completes. The playbook executes queued actions synchronously; a callback cannot wait for another action later in that queue to start its prerequisite. Required ordering belongs in the dependency graph.

If an action fails (executor returns `Wait`), the action is marked as `Failing` and the PauseManager handles retry.

### RuntimeTestPolicy

The agent's test dependency mode selects what starts before the target's test:

- `NONE` initializes only the target and starts no process.
- `START_DEPENDENCIES` starts the dependencies, then passes a sequencing barrier
  for the target without starting it.
- `START_STACK` starts dependencies and target.

Successful real starts emit Running through the same lifecycle hook as an
ordinary run, making them visible to readiness and delivery. The target barrier
emits no Running event and calls no pre-start admission hook. Failed, waiting,
or canceled starts do not become Running. The playbook stops after the target's
test action completes.

### BuilderBuildPolicy (BuildPolicy)

Used for `codefly build service`. State machine:

```
BuilderBegin → BuilderLoad → BuilderInit → BuilderBuild → done
```

### BuilderDeployPolicy (DeployPolicy)

Used for `codefly deploy service`:

```
BuilderBegin → BuilderLoad → BuilderInit → BuilderBuild → BuilderDeploy → done
```

Every builder deployment request carries `composition_provenance`, a snapshot of
`World.Workspace.Members()`: every composed name, its declared module/solution
role, and its declaring workspace, preserved through imports. The final handoff
sets `services.BuilderInstance.Workspace` to that same loaded workspace before
the CLI judges dependency addresses. This applies to checkouts and pinned modules,
including requests without dependency mappings. The agent judges with the request;
the development workspace above a module cache is not a second authority. For
example, a package locally called `starterkit` but composed as `saas` is sent as
`saas`. A solution's direct route to a module endpoint still refuses with
`ErrSolutionReachesThroughHost`.

Deployment requires the running builder's `AgentContract` to advertise
`deployment-composition-provenance/v1`. A missing capability refuses before the
Deploy RPC; the CLI's linked Core version cannot establish agent adoption.
The wire field and request-backed judge are supplied by
[core#752](https://github.com/codefly-dev/core/pull/752). This CLI change alone
does not qualify released agents or an end-to-end staging render.

For a full module GitOps render (`codefly deploy gitops render`), the render
inventory's contract provenance — a service's exposed API contracts (from the
module's `contracts/api/catalog.codefly.json`) and its package identity (from
`module.package.codefly.yaml`) — is assembled outside this Flow, in
`pkg/gitops.renderModuleTree` (`pkg/gitops/orchestrate.go`), once per module
render, after each service's `Flow` has produced its deployment output.

### SyncPolicy

Used for `codefly sync service`:

```
BuilderBegin → BuilderLoad → BuilderInit → BuilderSync → done
```

## StateManager

The `StateManager` tracks shared state across services during orchestration:

- **Endpoints** -- each service registers its endpoints after `Load`
- **NetworkMappings** -- each service registers the port assignments its agent accepted at `Init`
- **Configurations** -- runtime configurations exposed by services for their dependents

```go
type StateManager struct {
    endpoints       map[string][]*basev1.Endpoint
    networkMappings map[string][]*basev1.NetworkMapping
    configurationManager *providers.Manager
    dependencies         *architecture.ServiceDependencies
}
```

Key methods:

- `RecordEndpoints()` -- called after a service loads, stores its API endpoints
- `RecordNetworkMappings()` -- called after init, stores the agent-accepted host:port assignments
- `GetDependenciesEndpoints()` -- returns endpoints of a service's direct dependencies
- `GetDependenciesNetworkMappings()` -- returns network addresses of dependencies
- `GetDependentConfigurationsFor()` -- returns configurations from dependency services

## Runner

The `Runner` manages a single service's runtime lifecycle via its agent (a gRPC plugin process).

**Lifecycle phases:**

| Phase | What happens | Agent gRPC call |
|-------|-------------|-----------------|
| **Load** | Agent starts, reports endpoints | `Runtime.Load()` |
| **Init** | Receives dependency info, network mappings, configurations. Returns its own mappings. | `Runtime.Init()` |
| **Start** | Receives dependency network addresses. Service starts listening. | `Runtime.Start()` |
| **Test** | Runs the service's test suite | `Runtime.Test()` |
| **Follow** | Polls agent for desired state changes (hot reload) | `Runtime.Information()` |
| **Stop** | Graceful shutdown (10s timeout, then SIGKILL) | `Runtime.Stop()` |
| **Destroy** | Clean up resources | `Runtime.Destroy()` |

**Accepted network mappings:** `Init` proposes an address per endpoint
(`InitRequest.proposed_network_mappings`) and the agent answers with the ones it
will actually serve (`InitResponse.network_mappings`) — it may bind a different
port. The answer is validated and then becomes the single published set: the
runner, the shared state every consumer reads (dependents' `Start` requests,
readiness probes, the dashboard) and the exported environment all take it.

The answer is judged against the proposal, not in the absolute: an address the
agent echoed back unchanged is acceptable whatever shape it has, because the CLI
generated it. Only what the agent added or altered has to stand on its own. It
must name exactly the proposed endpoints — membership in the proposal is what
establishes ownership — answer each access view at most once, leave every
endpoint at least one address, keep a public address off an endpoint the CLI
would not have proposed one for, and neither blank a field nor move a container
address onto loopback. It may drop a view it cannot serve and add one the CLI
would itself have proposed. Anything else fails `Init` before a single value is
published.

The accepted set is re-ordered onto the proposal's endpoint order and the
canonical access order (container, native, public). `NetworkMappingHash` is
order-sensitive and gates propagation, so without this an agent that merely
re-orders its answer between Inits would re-Init and re-Start every dependent.

An agent that returns no mappings at all is taken to accept the proposal
unchanged (the legacy contract, from before `InitResponse.network_mappings`),
and says so at `WARN` naming the addresses assumed; a partial answer is never
merged with the proposal endpoint by endpoint.

**Hot reload:** The `Follow` phase polls the agent every second. If the agent signals `DesiredState.LOAD`, `INIT`, or `START`, the runner sends a callback action to the playbook, triggering a re-execution of that phase.

## Builder

The `Builder` manages build/deploy lifecycle via the agent's builder API.

**Lifecycle phases:**

| Phase | What happens | Agent gRPC call |
|-------|-------------|-----------------|
| **Load** | Builder starts, reports endpoints | `Builder.Load()` |
| **Init** | Receives dependency endpoints | `Builder.Init()` |
| **Sync** | Synchronizes service configuration | `Builder.Sync()` |
| **Build** | Builds container image (Docker context) | `Builder.Build()` |
| **Deploy** | Deploys to target environment | `Builder.Deploy()` |

### Image reuse

`Builder.Build` executes the recipe the plan phase emitted, and before it runs
`docker buildx` it asks whether the image it would produce already exists. The
question is answered by a digest over the image's inputs — every byte of the
build context Docker would send, the verified recipe tree, and the normalized
buildx invocation — held in `pkg/orchestration/image_cache.go`. A key that has
an entry, whose recorded image the registry or the daemon can still produce,
stands in for the build: the digest a snapshot pins and the resolved images
every SBOM subject binds to come from the entry, so nothing downstream can tell
a reused image from a freshly built one.

The identity is taken over bytes and never over a declaration about them — a
dependency manifest, a lock file, a recorded tree digest. Keying on a manifest is
what makes a source-only edit in a language whose manifest did not move
invisible to a cache, which serves a stale binary while every digest looks
correct. Anything the digest cannot account for declines rather than guesses, and
`World.RebuildImages` (`--rebuild`) bypasses reuse entirely.

Two inputs a build reads without reading the context are bound separately: the
`go.mod`/`go.sum` of every declared Go module root, hashed by path so no ignore
policy can drop what the prefetch acts on, and the resolved manifest digest of
every base image, because a `FROM` tag is re-pushed whenever the base is patched.
The identity also carries the context digest it was taken over, so the tree can
be proven unchanged after the build; a context that moved mid-build records
nothing, since the entry would claim inputs the image does not match. The
context digest covers every file Docker is sent, including one the
repository's own rules ignore: a generated file the recipe's ignore policy lets
through changes the image, so it changes the identity and reuse rebuilds.
Scratch that should never reach an image is the recipe's ignore policy's to
drop, which leaves it out of the build and the identity alike.
A pinned release the CLI materialized (`modulecache.Owned`) is read from its
commit (`committedSourceContext`): the identity and the build share a private
copy of the committed tree at `HEAD`, plus the ignored entries Docker would
send, so a tracked edit or an untracked file a local run leaves in the module
cache moves neither the identity nor the image. The carried entries (an
agent's generated build inputs) are bound to the identity as the agent's
outputs, in the Recipe class: a changed one rebuilds, while the Code class the
published label is judged by stays the commit's.

**The identity binds what the agent emitted.** For a service whose module
replaces a sibling by filesystem path, the agent assembles a build context
carrying that sibling and the identity is taken over the assembled tree — so an
edit to the shared source reaches the key through the agent's re-emission. An
agent that cached its own assembly would hand over stale bytes that this hashes
and confirms, which is the one way the guarantee can be defeated from outside.

Two costs a reused image still pays: the agent's plan phase still runs, so the
recipe is re-emitted and any Go module graph the recipe declares is still
prefetched on the host before the reuse decision is taken. Computing the identity
earlier would avoid the prefetch, and is achievable with a single construction of
the key cached on the planned build; it is left as a trade-off taken, not a
constraint.

## Service Dependency Resolution

The DAG is built from `service.codefly.yaml` files. Each service declares its dependencies:

```yaml
service_dependencies:
  - name: db
    module: backend
    endpoints:
      - postgres
```

The `architecture.ServiceDependencies` package resolves these into a topological order. For example:

```
frontend → api → db
                → cache
```

Results in execution order: `[db, cache]` (parallel) → `[api]` → `[frontend]`.

The `Restrict()` method scopes the graph to only the services needed for a given target.

## Readiness

`Flow.Readiness(ctx)` evaluates the gate and returns the first requirement that does
not hold (`*ReadinessFailure`: service, endpoint, predicate, last error).
`control.WaitReady` is the shared waiting seam used by interactive and headless runs:
it preserves the last complete diagnosis, retries with exponential backoff (150ms up
to 5s), and stops on the caller's deadline. `codefly run service` and `codefly run
solution` default to five minutes. `codefly run workspace` defaults to ten minutes.
Each command accepts `--readiness-timeout` to override its own deadline.
When the service command reaches this deadline, it reports the stack timeout and the last
pending readiness requirement. In-flight image builds and startup operations are canceled.
`Flow.Ready(ctx)` remains the bool projection for one-shot status surfaces.

A run is ready when every one of these holds:

| Requirement | Predicate | Holds when |
|-------------|-----------|------------|
| Lifecycle | `lifecycle` | The service's `RuntimeStart` returned successfully (the run emitted `StateRunning`). A dependency with no endpoints -- a one-shot job -- is satisfied by this alone. |
| Runner | `runner` | No started runner has reported a failure. A process dying after start revokes readiness. |
| Endpoint mapping | `endpoint-mapping` | A consumed endpoint has a recorded network mapping with an address. |
| Transport | `tcp-connect` | The endpoint accepts a TCP connection. HTTP endpoints use this unless they declare a health path, so readiness never renders an application page. |
| gRPC health | `grpc-health` | The endpoint's gRPC health service reports `SERVING`. A server that answers `Unimplemented` declares transport-only readiness and is accepted as such -- Health is never assumed on an arbitrary server. |
| HTTP status | `http-status` | An explicitly declared health URL answers `HEAD` without a server-side failure. Redirects are not followed. The current endpoint schema does not yet declare such a URL. |

The endpoints that must be healthy are the ones the run's services actually
declare (`service-dependencies[].endpoints`, empty meaning all of them), across
the whole resolved graph -- not the target's direct socket list. An endpoint no
consumer declares cannot stand in for a required one, and an open admin port
cannot mask a closed gRPC endpoint. The excluded target of an exclude-root run
is still what selects those endpoints, but its own lifecycle is not required.

The predicate comes from the endpoint's declared capability. `grpc` gets gRPC
health; HTTP and everything else (`rest`, `tcp`, `connect`, undeclared) stay
transport-only until the endpoint can declare a health URL. In particular, the HTTP
API label is not permission to probe `/`: for a frontend that route may compile and
server-render the full page.
gRPC health asks about the protobuf services the endpoint declares
(`api_details.grpc.rpcs[].service_name`, package-qualified) and falls back to
the server-wide status when it declares none; TLS comes from the endpoint's
`secured` declaration, never from guessing at its address.

When a run stays "Starting", `control.WaitReady` reports the requirement that held it
when the readiness deadline expires. Every predicate is satisfied by what the
endpoint already advertises, so the fix is to make the service serve what it
declares, never to relabel its `api` -- that field also drives address schemes,
environment variable interpolation and client generation.

Until [core#418](https://github.com/codefly-dev/core/issues/418) lands there is
no place to declare a health route, a success predicate or a body predicate, so
HTTP readiness deliberately stops at TCP reachability. Probing `/` would invent a
health contract and can itself keep a development server unready.
## Teardown

A run stops in order — its services stopped, its agents closed, what they left
reclaimed — on each of these, and they are one path (`cmd/common.SignalContext`
and `cmd/run/owner.go` cancel the same context):

- **SIGINT, SIGTERM and SIGHUP.** A hangup (a closed terminal, a parent shell
  that was stopped) stops the run like the other two; it is never the second
  signal that forces the exit. A run that must outlive its terminal is started
  detached from it.
- **The process the run was started for is gone.** The SDK declares itself the
  owner of a dependency stack it starts (`CODEFLY_RUN_OWNER`, core's
  `runstate.OwnedBy`); `run service` watches that birth and stops when it
  ends, however it ended, because a test binary that timed out or was killed
  calls nothing. The owner is never signalled, and the declaration is removed
  from the environment the run's own agents and services inherit. A stack kept
  running (`sdk.WithKeepRunning`) has no owner.

**A repeated signal forces the exit only after an interval.** A SIGINT or
SIGTERM that arrives at least two seconds after the first
(`common.ForceQuitInterval`) is a person insisting on a stop that does not end,
and exits at once with status 130. One that arrives sooner is the same request
delivered again and is dropped, with a line saying when to insist: whatever
stops a process group signals every member, and a parent in the group (`make`,
a shell) forwards the signal to its child a second time, milliseconds later.
That second delivery used to force the exit 0.2 s into the stop and left every
agent, server and store of the run behind. Two seconds is longer than any
machine takes to deliver one request twice and short enough for a person
watching a stop that hangs.

A forced quit abandons the stop that was running. For a **disposable** run it
still takes the run back in the ten seconds it allows itself
(`common.OnForcedQuit`, `Flow.TakeBackOnForcedQuit`): the run's own agents are
sent SIGTERM, which is what stops what they run, and then what the run left is
reclaimed as at its ordinary end — process groups, native state, containers.
Nothing runs that scope again, so nothing else would. A developer's run is left
as it stands, as before.

`kill -9` of the CLI itself runs nothing here. Its agents notice that their
launcher is gone and stop what they run (core's `agents.Serve`, see core's
`docs/agent-contract.md`, "Native run state"); an agent built on a Core older
than that keeps running until `codefly clear` or the next run's sweep.

`codefly stop` discovers supported process-group registrations through Core,
which authenticates their recorded identities and owns signaling and removal.
The command does not kill CLI/agent processes by executable name or path.
The CLI selects the current workspace using the authenticated launch workspace
persisted at spawn. This survives an exited controller and children that rewrite
their environment. Independently built agents must adopt this Core producer;
older registrations without that metadata retain environment/cwd attribution.
Historical root records remain a separate compatibility path. A root record cannot override
a surviving supported registration's refusal or workspace selection.

Signature scans can find additional frontend/native candidates, but a process
name or environment marker grants no signal authority. Missing or unproven
registered ownership leaves the process running and reports an error. Registry
inspection failure also prevents the legacy and signature fallback paths from
overriding the refusal. An older CLI that cannot read the new namespace cannot
recover its groups; upgrade the cleanup consumer along with the producer.

`codefly stop` retains an authenticated process-group record and returns an
error when a live leader has the recorded start identity but a different boot
identity. Older Darwin agents wrote a boot timestamp where current agents write
a boot-session UUID. This mismatch does not prove PID reuse: cleanup neither
signals the group nor discards its recovery evidence. Such a group is kept and
named, with `codefly recover process-group PGID --preview`, in the error; it
does not stop a preview (`codefly clear --dry-run`) from listing every other
group, nor a stop from handling them. Recover the owning run
and update its agent before restarting. A successful stop must not hide a
process it could not authenticate. If registry cleanup fails, stop also skips
the signature-based orphan fallback so it cannot bypass that refusal.

A run that exits makes the same machine-wide stale sweep, and a group it
cannot decide about is kept there too. It fails the run only when the group is
the run's own: one of the agents this run spawned started it (the group's
leader is that agent's child, or Core's recovery names the agent as its
recorded owner). Any other undecided group is reported as a warning, with the
same `codefly recover process-group PGID --preview`, and the run's exit status
says how the run ended: an agent built on an older Core registers such a group
for as long as it runs, anywhere on the machine, and that is not a failure of
every other run.

An operator can separately select a retained orphan generation using
`codefly recover process-group PGID --preview`, review its Core-produced receipt,
then supply it with `--expect FILE`. This adds no admission to scoped stop or
startup reaping and infers no workspace membership. Core owns legacy boot-format
authentication, unchanged-generation checks, current identity-bound delivery and
conditional removal. The CLI reports completion only when Core returns no error,
the group is dead and the exact record was removed; partial failures remain
errors. See [the command workflow](commands.md#codefly-recover-process-group).

`Stop()` and `Shutdown()` do not fan every manager out at once. Launch order is
not completion order, so stopping a database concurrently with the API draining
into it can cut off that API's last write. Both walk **reverse topological
layers** instead:

1. Layer 0 is every participating service no other participating service depends
   on. They are stopped concurrently.
2. The flow waits for that whole layer to settle -- a barrier, not just a launch
   order -- before touching the layer it depends on.
3. A shared dependency is stopped once, after every consumer of it has finished.

Managers carrying no edges among the participants -- an excluded root's
`NoOpManager`, or a dependency whose consumer was never created because init
failed partway -- land in layer 0. A dependency cycle (which the DAG rejects
before it gets here) would tear the remainder down in one final layer rather
than leaking it.

**Budget.** Each layer is bounded by `defaultTeardownPhaseBudget` (15s), so a
whole teardown is bounded by that budget times the number of layers. The budget
is per layer, not aggregate, because the resources that hold state are in the
*last* layer: an aggregate deadline burned by slow consumers would leave nothing
for exactly the resources whose clean stop matters most. A layer that overruns
its budget is cancelled and the next layer proceeds -- best-effort cleanup of the
remaining owned resources rather than an indefinite hang.

**Receipt.** Each teardown records a per-resource receipt: the operation, the
number of layers, and one entry per resource with its layer, duration, and
outcome -- `stopped` (drained gracefully), `failed` (the agent answered with an
error) or `timed-out` (the drain was cut short by the budget, so the resource may
still be running). Entries are ordered by layer, then by hub registration order,
regardless of which goroutine finished first. The receipt is internal: what
reaches callers is the aggregated `go-multierror` (which names each failing
resource) plus an `OutputSink` error line for every resource the budget forced,
because a forced resource may still be running and some callers -- `pkg/control`'s
`stopFlow` -- discard the returned error.

Builder-only flows (`BuildMode`, `SyncMode`, `DeployMode`, `SnapshotMode`) have
no runtime to stop; `Stop()` returns immediately for them.

## Error Handling

- **Agent load failure:** The `RunnerLoadManager` captures the error. The policy returns a `Failing` action, which the `PauseManager` handles. The service enters a wait-and-retry loop.
- **Context cancellation:** All gRPC calls check for `codes.Canceled` and return gracefully.
- **Partial failures:** Every manager is torn down during `Flow.Stop()`, including ones a partial `InitManagers()` created but never started. Errors are collected via `go-multierror` and returned together; a resource the teardown budget forced is additionally narrated through the flow's `OutputSink`, since it may still be running and some callers discard the returned error.
- **Init failure:** If `Init` returns a non-READY status, the output manager marks the result as failing, triggering a pause and retry from the Load phase.

## Shared run server preflight

Some store agents run ONE server for a whole run and attach every service of
that agent to it; the server is recorded on the run's directory by the agent
that started it and read back by the others. Two versions of such an agent in
one run are two readers of one record: service-postgres 0.0.150 and 0.0.152
write it differently, so the second store to initialize refused the server the
first one started (`held by pid N, which this run did not start`).

`InitManagers` (and `Extend`) therefore refuses a run whose services would
share a server at more than one version of its agent
(`pkg/orchestration/shared_run_server.go`), before any agent is spawned, and
once more when every `free` service has its concrete backend. The refusal names
each service and its version, the server they share, and the line that
converges them — an [`agent-overrides`](commands.md#moving-the-agent-version-of-composed-services)
entry, or the same pin in each module. Services bound to a remote environment
and services outside the run set are not judged.

The agents concerned are the short `runServerAgents` list, by agent reference
and by the runtime contexts in which they share: `codefly.dev/postgres` under
`nix`. `codefly.dev/redis`, `codefly.dev/clickhouse` and
`codefly.dev/object-storage` keep a server per service and are not listed; add
an agent only when it shares one. `codefly doctor workspace` reports the same
condition as the warning `shared_server_agent_versions`: it has no run to ask
which services start together, or in which context.

## Validation capability preflight

Lint, native compile and test inspect the origin agent's authoritative validation
advertisement before initializing its runtime or any runtime dependency. An
explicitly unsupported operation stops after discovery: no Load, Init, validation
RPC or disposable Destroy is sent, and no Docker backend is required. The flow
still owns and closes the discovered agent connection.

Supported operations retain their initialization and dependency requirements.
Agents without a validation advertisement retain compatibility probing; an absent
advertisement never grants a skip. A supported operation that returns Unimplemented
remains a contract failure. CI records unsupported operations as skipped with
`agent_no_lint_capability`, `agent_no_compile_capability`, or
`agent_no_test_capability`, rather than reporting a successful check.
## Published hop routes

A hop declaring the `hop-routes` workspace group receives a generated route
snapshot for the principals named by `hop/MODULES`. Do not author that group or
an RPC-to-address table. Codefly reads the selected modules' published API catalogs,
checks their package identity and contract digests, and derives exact endpoint
references. Run and render feed those references through the same Core loader,
dependency graph, visibility checks and address resolver. Only the declaring
consumer receives the generated group; it is not a composition-root group.

**A module receives traffic only from its hop.** The route table is also what a
render admits at the mesh. Outside a declared local k3d cluster, each endpoint of
a module named by `hop/MODULES` admits the hop's principal — where the table
routes that listener, and nowhere else — plus whatever the service's own manifest
admits by name and the ENVIRONMENT co-declares (`admitted-sources` on both: an
admission is a waiver of the hop, so module code cannot grant it alone), and
nothing else; every other declared reach refuses the render, naming the caller and
what to change — a sibling service of the hop, in the hop's own module, included. The reason is the reason the hop
exists: a module's code must have no way to receive traffic except through the
proxy that checks the call, or requiring client code to install the verifier
correctly is what the composition rests on. See
[module-manifests.md](module-manifests.md#a-module-service-is-reachable-only-from-its-hop)
for the whole rule, the `runnable-call-endpoint` that routes prepared calls
through the hop, and the STRICT mTLS without which a principal is not a fact
about a connection.

This requires published catalogs from `codefly generate contracts`. A source
file that has not been exported does not create a route. Unknown principals,
stale contract artifacts, conflicting destinations, and unreachable exact
endpoints refuse before a hop starts. The hop keeps authority enforcement:
routes identify a listener and policy method, never grants or readiness.

Each listener's methods are the method policy table delivered to the
authority for that listener, read by the same reader from the digest-checked
contract bytes: a protobuf listener's served procedures, an OpenAPI listener's
operations, `<VERB> <basePath><path>` (a Swagger 2.0 `basePath` prefixes both
sides alike). The catalog's own route list never names a route, so a catalog
that omits a stricter route its document declares cannot make the hop check that
call against a looser template. Which procedures a protobuf listener serves is
the catalog's record, for the routes and the delivered table alike. Inventory
comes from `codefly generate contracts`. This path does not
prove that unexported source is current or that a running listener registers
every published method; generation checks and live module qualification remain
separate requirements.

The snapshot lasts for one run. Ordinary source reload keeps accepted endpoint
addresses. Changing the published route inventory or a used address requires
stopping and restarting the run. `SIGUSR1`, withdrawal, extension, loader
reload, source-watch admission, startup admission and readiness delivery reject
a changed snapshot before stopping services, adopting declarations or
delivering a policy table read since; endpoint publication cannot
replace an address already handed to a snapshot. An address first learned from
an agent's Init response is rejected before publication; this does not undo that
agent's process effects. This is an explicit restart
boundary, not live route reconfiguration. Existing hop versions that do not
declare `hop-routes` keep their existing configuration mode; a new hop requires
both the CLI projection and the generated group.

**The edge routes what a module declares.** A service declaring the
`edge-routes` workspace group (a composition's browser edge) receives one
generated document, `ROUTES` (schema `codefly.dev/edge-routes/v1`): for every
module the edge mounts (`edge/MODULES`) that is published through the hop
(`hop/MODULES`), the procedures its own published catalog declares on a Connect
listener. It comes from the same catalogs, read by the same reader, as the
hop's routes, so a composition no longer types a `<MODULE>_RPC` list and cannot
forget a service its module publishes. The group carries no address: where a
module's face is stays the composition's `<MODULE>_CONNECT` endpoint reference.
It holds every Connect procedure a mounted module publishes, whichever caller it
is meant for, since the hop decides admission; it leaves out a foreign method
(another module's protocol, which several mounted modules may serve) and a
mounted module that is not behind the hop. Like `hop-routes` it is supplied to
the declaring service only, is never authored, and lasts for one run. Declaring
it makes a service a reader of the document and nothing else: declaring
`hop-routes` is still what makes a service the hop.

### Try one local solution app

Add both lines to the playground workspace's
`configurations/local/edge.env` and restart the playground.

```dotenv
SOLUTION_APP=sample/viewer
SOLUTION_APP_GRANTS=[{"organization":"acme","solution":"sample","app":"viewer","team":"staff","role":"user"}]
```

The operator can supply either or both keys through invocation-scoped
workspace configuration overrides. Each key must have one public, nonblank
literal value from the workspace root or an override. A module default cannot
supply either key. The CLI rejects a lone key and permits the pair only in a
native run of the `local` environment. Hosted runs, deployments and snapshots
reject the pair even with the local profile. Remove both keys and restart to
return to the ordinary page.

Use an edge that declares both `edge` and `edge-routes` and enforces app
grants. The CLI passes the JSON array unchanged in `edge/SOLUTION_APP_GRANTS`.
Edge parses and validates it and checks the signed-in person's access using
authority-core. Grants stay out of the generated routes and solution manifest.

Restart the run after changing the selected app, its grants or the generated
app actions. Incremental refresh rejects these changes even when the hop
routes stay the same. The running edge keeps its startup policy until you
stop it, so removing a grant takes effect only after restart.

Selected routes carry `"appAccess":"team-grants/v1"`. Older strict edges
reject this field even if they recognize `app`. The grant-aware edge
rejects selected routes that lack this marker. Upgrade both together.

The solution (`sample`) and each called module must be in `edge/MODULES`.
Each called module must also be in `hop/MODULES`. Its `<MODULE>_CONNECT`
in the edge group must reference the `http` listener of the single service
declaring `hop-routes`, for example `${endpoint:authority/hop/http}`.
Core loads the selected view and its approved calls from the solution root,
including
`solution.app-bindings.codefly.yaml`. The solution must declare
`owner_aware: true` in its module contract. A call must appear in the solution
contract binding's `calls.invoke`, resolve to the named audience and match
one published unary Connect read. A configured binding key must match the
binding ID. Scopes must equal the method's required read or list scopes.
Optional permissions in `carries` contribute to the binding ceiling only.

The edge uses the signed-in person's session and supplies either an empty
request or the session's organization ID. The browser can choose only an
action. An action without an approved call stays unavailable.

### Local endpoint ports

A local run's port for an endpoint starts from the one derived from the
workspace, the service, the endpoint and the naming scope, and is claimed on
this machine before the first mapping names it (`pkg/portclaims`, a locked
ledger under `~/.codefly/ports/`, or `$CODEFLY_PORT_CLAIMS`). The derived port is
a hash into a few thousand slots, so two scopes, or two compositions of a few
dozen endpoints each, meet on one port by chance; the claim takes the first
port of the endpoint's derived sequence (the derived port, then re-derivations
that keep its API digit) that no other run claims and no other process listens
on — a port held only by the service's own kept container (below) counts as
the service's — and warns, naming both ports, when that is not the derived one.
`codefly run` and the control plane's run claim; nothing else does. The run's
own claim is taken again first on its next start, whatever listens there — its
kept container, or its own leftover, which the guard below tells apart — and
another run's claim blocks while that run lives and for a week after it last
started, so a stopped scope keeps its ports. `codefly endpoint`, `show network`
and `generate runnable-bindings` read the claim, so they name the port the run
serves; bindings generated before a run moved a port name the derived one until
they are generated again. `--temporary-ports` and `--override-port` claim
nothing: the kernel, or the caller, already chose. An unreadable ledger is set
aside as `claims.json.corrupt-<time>` with a warning; a ledger that cannot be
used leaves the run on its derived ports, which the guard below still checks.

A chosen port is also held. Claiming a port, or probing for a temporary one,
only writes the choice down, and every agent the run starts serves its own gRPC
on a loopback port the kernel assigns — a range that overlaps the derived ports
and is the whole of the temporary ones — so a chosen port nothing bound was
handed to another service's agent of the same run before its own service bound
it. The run listens on each chosen port, on both loopback families, from the
choice until that service's first Init, where the port guard and the agent take
it over; a stopping run releases the rest. Between that Init and the service's
own bind the port is free again: the hand-over is narrowed to one service's
start, not closed. A consumer that dials a producer before the producer
initializes connects to the reservation and is not answered, where it used to be
refused (`pkg/orchestration/local_port_reservations.go`).

A routed module ordered after the hop — one that calls through it is — has
loaded but not initialized when the hop starts. The snapshot routes it at the
address its own Init will be proposed, the claimed address above, and that
Init is the check: the proposed address is
accepted; an Init that accepts another address, or drops the routed endpoint,
is refused naming the route, the address the snapshot holds and the one
offered. A restart derives the same address again, so the remedy is the
module's agent serving the proposed address or, for a module that does not
call through the hop, ordering it before the hop.

Until that Init, the hop routes to a loopback port nothing holds yet, and a
local process that binds it first receives what the hop forwards until then.
The module's first Init ends that: before the agent's Init, the run dials
every native port the Init proposes on 127.0.0.1 and on ::1 and, if anything
answers, refuses the Init naming the port and its holder, so the run does not
come up with the hop routing to a squatter. Each loopback family is probed
because on macOS a squatter on 127.0.0.1:P and a service listening on the
wildcard :P both bind. The one listener that is not a squatter is the
service's own kept container: a Docker store with `keep-running` leaves its
container up for the next run to adopt, still publishing the service's port.
An address is let through only when the container listening there is the one
the service owns: Core's exact parent-service label must match the loaded
module/service, and the logical name label must match an actual Docker name.
The container must also be codefly-owned, labelled with this run's recovery
scope and a compatible namespace, running, not ephemeral, and publishing that
port on that loopback family. Agents bind each Docker environment through
Core's `WithServiceIdentity`; CLI does not infer parent identity from suffixes.
For older unlabelled containers, the existing exact bare name in this run's
workspace and naming scope remains the only compatibility exception. A present
conflicting or malformed parent label refuses even that exception. Old suffixed
containers need owner-directed recovery preserving their data; the CLI does not
relabel or delete them. Parent attribution proves ownership, while the agent
owns actual reuse of its concrete containers. Any other holder,
including one on the other family beside it, is refused. Not covered: a
process that binds a loopback address on the port after that probe, and a
routed module that crashes or is withdrawn mid-run, whose port the hop keeps
routing to. `--temporary-ports` derives no
address, so a reference that needs one is refused before the hop starts.

### Composed fixture fragments

When a service declares `fixture-composition`, the shared workspace configuration
reader supplies one document merged from every composed module's fragment using
Authority's fixture-composition library. This includes modules inside the workspace
and foreign modules. Doctor, CI and run planning use that reader; a single module's
resolved default does not substitute for the full merge. The document is schema
v1: it states installations (and who is seated on their roles) and stand-in
modules, and grants no organisation role anything. A fragment stating
a `roles` section or an unknown schema is refused by the library's own sentence, naming
the fragment. Duplicate installations or stand-in modules fail the merge even
when their source documents are identical.
Other workspace groups retain Core's ordinary provider ambiguity rules.

An explicit workspace document retains precedence, including a document written
by `codefly generate fixture-composition`. Generation and the read-only provider
share the same fragment discovery and merge. Direct Core configuration reads do
not synthesize this CLI-owned group; consumers that need it use the shared reader.

### Identity for dependency clients

A native dependency run using `--exclude-root` keeps a root declaring
`module-identity: true` in the authority declaration set. After the dependency
barrier, the launcher prepares that root's own credential and waits for the
ordinary signed admission to apply. The root is not started by an agent, is not
marked Running, and contributes no ready endpoint. Its credential refresh belongs to the
flow lifetime and ends on Stop or Destroy. Already-issued bytes retain their
ordinary expiry; teardown makes no immediate-revocation claim.

The dependency SDK receives the prepared workload projection through
`GetConfiguration.ProcessVariables`, alongside the active environment and
service-scoped overrides. The same carriers reach `--output-env`. Reading
configuration never creates or restores a credential, and no dependency's token
is substituted for the root's. Where the environment declares a host, a root
requesting identity in a run with no workload authority fails before its
dependency environment is reported ready.

`module-identity` is a request the environment's host answers. An environment
that declares no host has no authority to admit the root, as when a module's
own workspace boots that module's dependencies for its integration suites. The
excluded root there is not declared to anything and nothing waits on an
admission: it receives the environment a started root receives in that
composition, every other carrier and no workload credential. An identity is
only ever handed out by a run that vouched for it.
