# CLI Command Reference

Codefly formalizes development operations as typed gRPC APIs. The CLI is the user-facing entry point that orchestrates agents (gRPC plugin processes) to execute these operations.

This page is the narrative guide: what a verb is for, and the chains it takes
part in. For the complete list of every command and flag, see
[cli-reference.md](cli-reference.md), which is generated from the command tree —
a command cannot exist without appearing there, and its text is the same one
`--help` prints.

## Quick Start Workflow

```bash
codefly init workspace my-project        # 1. Create a workspace
codefly add module backend               # 2. Add a module
codefly add service api --agent=go-grpc  # 3. Add a service with an agent
codefly run service api                  # 4. Run the service locally
codefly test service api                 # 5. Test the service
codefly build service api               # 6. Build container image
codefly deploy service api              # 7. Deploy to environment
```

## Global Flags

| Flag | Description |
|------|-------------|
| `--source-branch <branch>` | Use sibling checkouts on this branch for local development |
| `--source-root <path>` | Set the directory containing the checkouts |
| `--debug`, `-d` | Enable debug log output |
| `--trace` | Enable trace log output (very verbose) |
| `--focus` | Enable focus log mode |
| `--track <name>` | Enable action tracker (advanced usage) |

---

## Local source selection

Run `codefly --source-branch feature/revenge local-sources --json` from a collection to inspect the revisions and uncommitted changes that Codefly will build. Use `local-sources exec --dir <project> -- go build .` with the same branch to compile a Go project against its local dependencies. The [development loop](development-loop.md#build-across-sibling-feature-branches) covers selecting the branch once per shell and building service agents.

## Help and contextual explanations

Every command provides complete static help without network access:

```bash
codefly build --help
codefly help build service
```

`codefly explain [command...]` prints that same static help and optionally asks
an installed help provider for a workspace-aware explanation:

```bash
codefly explain build service
codefly explain deploy module
CODEFLY_HELP_PROVIDER=/path/to/provider codefly explain run service
```

The provider is a separate executable rather than an LLM client embedded in
the CLI. This keeps the Homebrew CLI independent of a
model SDK, network connection, or API key. When no
provider is installed, or when it fails, `codefly explain` still prints the
static help and exits successfully.

By default Codefly looks for `codefly-help` on `PATH`.
`CODEFLY_HELP_PROVIDER` can select another executable.

```bash
go install github.com/codefly-dev/cli/cmd/codefly-help@latest
export OPENAI_API_KEY=...
codefly explain build service
```

The reference `codefly-help` provider is built and installed separately from
the main CLI. It calls the OpenAI Responses API without an SDK, defaults to
`gpt-5.6-luna`, and accepts `CLI_HELP_MODEL` and `CLI_HELP_API_URL` overrides.
Its protocol and implementation are CLI-agnostic so they can move into a
standalone repository without changing the Codefly integration.

Codefly writes one JSON request to the provider's standard input:

```json
{
  "protocol_version": 1,
  "application": "codefly",
  "command": "codefly build service",
  "static_help": "Usage: ...",
  "context": {
    "workspace": "storefront",
    "layout": "modules",
    "modules": ["backend"],
    "services": ["backend/api"],
    "jobs": ["backend/migrate"],
    "environments": ["staging"]
  }
}
```

The provider returns JSON on standard output:

```json
{
  "protocol_version": 1,
  "explanation": "Use this command when ..."
}
```

The protocol is intentionally CLI-agnostic: another application can provide
its own name, command help, and contextual JSON. Codefly reads only resource
names from `workspace.codefly.yaml` and `module.codefly.yaml`, caps each name
list at 50 entries, and never sends source files or unrelated configuration.

---

## Execution

### `codefly run workspace`

Run the whole composition locally: the host's ingress services, and every
service of every other composed module. Every service, not only what the
dependency graph reaches: a solution's `api.consumes` and a module's
configuration references (`${endpoint:model/model/rest}`) name producers the
graph never sees. It takes no service names and the flags of `codefly run
service` that do not name one root service — `--naming-scope`,
`--temporary-ports`, `--output-env`, `--runtime-context`, `--set` among them,
never `--stand-alone` or `--exclude-root`; `--exclude-dependency` and
`--exclude-workspace-configuration` leave a service or a configuration group
out. The selected environment's `exclude-services` also removes services from
the composition roots; a module withdrawn whole contributes no root, including
its service-entry. CLI and run-profile exclusions still apply on top.

**An operation is held to the environment it selected, never refused because a
DIFFERENT environment's `exclude-services` is inconsistent with the workspace
graph.** Run, build, deploy and `deploy gitops render` each check the one
environment they were given against the graph, and a refusal names that
environment in the message itself rather than only under `--debug`.

This is scoped to the graph-consistency check, which is where the
cross-environment refusal came from. It is not a general rule that other
environments are ignored. The selection covers every check that judges an
environment's declarations against the workspace's current service graph:
`exclude-services`, the service-scoped names (`service-config`,
`service-identity`, `service-mesh`, `service-secrets`) and
`managed-services`. Those are narrowed together because they fail the same
way — a bare `store` key becomes ambiguous the moment a second module
composes a service of that name, and the environment that wrote the key may
not be the one being rendered.

The graph itself is still the whole workspace's. A name is ambiguous because
of what the workspace composes; the selection decides whose declarations are
judged against it, never what it contains.

Two things still hold every environment, deliberately. The check decodes and
validates EVERY environment's declarations before comparing the selected one
against the graph, so a **malformed** declaration anywhere — an unqualified
name, a duplicate, a service withdrawn from itself — still refuses, whatever
was selected; that is a workspace that does not say what it means, not a
disagreement with the graph. (Loading does not refuse: such a workspace still
loads and a clean environment still selects. It is the validation that
refuses.) Module namespaces and host composition are likewise whole-workspace,
being invariants of the workspace rather than of a selection.
This matters because the exclusion graph is the workspace's **current**
composition: an environment imported before a module overlay added a service
carries no `withdrawn-from` for it, so holding every environment to that graph
refused a correct render of a different environment — and the operator could
not satisfy it, since re-importing the offending environment requires the
product intent to declare it.

Every CLI path that checks exclusions against the graph selects an
environment: run, build, test and deploy through the flow, `deploy gitops
render` and the solution and dev renders through the workspace validation, and
`codefly doctor workspace` through its own scope check — doctor selects and
calls the selected check directly, rather than relying on the fallback. The
whole-workspace form, which holds every environment's graph at once, remains
the behaviour for a caller that has selected none.
The deterministic port hash folds every endpoint into a few thousand
buckets, so a `--naming-scope` can hash two endpoints to one port and abort
the run; `--temporary-ports` sidesteps the hash, under the ordering its
allocation needs — a workspace configuration reference to a service that has
not initialized yet cannot be resolved (see [orchestration](orchestration.md)).

**Addresses across a reload.** A service keeps the addresses it was accepted
at for the whole run: under `--temporary-ports` the kernel-assigned ports of
its first initialization are pinned, so a watch-driven reload re-initializes
it on the same ports and its dependents keep a true address, and a
hot-reloading agent whose addresses did move is restarted rather than left
serving where nothing resolves it. The host gateway's route carriers are
derived afresh on each of its initializations, and a native run's envelope
writer follows the gateway's current address. The `--output-env` file is a map
of the run's current environment, rewritten whole: a key written again
replaces its line, so a reader never meets two values for one key.

**What `--output-env` writes, and for which environment.** The file is the
service's process environment as the agent receives it, owner-only (`0600`):
its own configuration and runtime configurations, the workspace groups it is
handed, and — written once at Start, after the dependency barrier — its
dependencies' configurations; secret values are in it, which is why it is
owner-only and never committed. A workspace group that is one YAML or JSON
**structured document** rather than key/value pairs (the composition root's
merged `fixture-composition`, for example) is carried under a key that hashes
the group's origin, its name and the **selected run environment** — the same
key the SDK derives to read it back — so every write names the environment the
run selected (`--env`), the excluded root's file included. A writer handed no
environment refuses by name rather than writing a document no reader could
find.

**What `--output-env` can represent, and what it refuses.** The file is raw
`KEY=value` lines, and the SDK reader that imports it
(`LoadRuntimeEnvironmentFile`) scans lines, strips one trailing CR, cuts at the
first `=`, and refuses the **whole** artifact if any name is not `CODEFLY__`
plus at least one character of `A`–`Z`, `0`–`9` or `_`. So before its first
write the run holds the complete output batch — own, workspace, dependency and
runtime configuration, `--set` and derived overrides, identity, fixture and
endpoint records alike — to exactly that grammar, and refuses any record it
cannot represent:

- a name outside the reader's grammar (no `CODEFLY__` prefix, no suffix,
  lowercase, hyphen, whitespace, non-ASCII, or carrying `=`, CR, LF or NUL);
- a **value** containing LF, CR or NUL, whichever record it belongs to. A value
  carrying a line break is the reason the rule covers every record and not just
  the interesting ones: the reader would read its tail as a further `KEY=value`
  line, so an unrelated note could substitute a value the run never offered.

Empty values, and values holding one or many `=`, remain representable — the
reader splits on the first separator only. A refused batch leaves an absent
file absent and an existing one byte-identical; a malformed record already in
an existing file is refused rather than rewritten under this run's name.
Direct process delivery is unaffected and still carries a value's exact bytes,
line breaks included: this is a limit of the raw file format, not of
configuration.

Two consequences worth stating plainly. An override whose key is not a
`CODEFLY__` carrier (`--set FOO=bar`) now refuses the export rather than
writing a file the reader would reject wholesale. And a **structured
configuration document** is the one carrier outside `[A-Z0-9_]` the format
admits: its name is a document prefix plus a lowercase hex SHA-256, exactly as
core mints it (`resources.ConfigurationDocumentKey`), and the reader (sdk-go
`LoadRuntimeEnvironmentFile`) admits that shape and no other lowercase name.
The name is kept rather than upper-cased because every consumer finds the
document by calling that same core function and looking the result up
exactly; a different spelling would be missed by every consumer built on a
core that mints this one.

**The delivery host's federation surface.** In a host environment the native
run hands the service `host.delivery` names, when it declares the `federation`
workspace configuration, the three keys that turn its delivery surface on,
derived from the host block: `SOLUTION_HOST_COORDINATE` (`host.coordinate`),
`SOLUTION_HOST_OWNERSHIP_DOMAINS` (`host.domain`) and
`SOLUTION_HOST_TRUST_POLICY` (`keys`); a cell's composition declares the same
three for its environment.

**The artifact cache as a native bundle source.** A service that declares the
workspace configuration `artifact-cache` receives `ROOT`, the absolute path of
`.codefly/selection-artifacts`, from a native run (a deployed render hands
`REPOSITORY` instead, the repository it publishes bundles to); the
host's native adapter reads a component's frontend bundle there, read-only, by
the digest the module manifest names, and the run retains that bundle (the
canonical archive of `services/fe-remote/dist`) before it delivers the manifest.

**Adding a component while the run is up.** Compose the module or solution
into the workspace and send the running `codefly run` process — a service, a
solution or the workspace — `SIGUSR1` (`kill -USR1 <pid>`). The run reloads
the composition, admits every root composed after it started (a root the
composition already named when a service or solution run began, outside that
run's closure, stays outside it), and starts that root's closure in the
running flow in dependency order; in a host environment the native cluster projects the
newcomer's identity and delivers its module's manifest (its workloads, routes
and authority request) once it is Running, and the host keeps its process. A component already running is
never restarted or replaced by this: a changed identity is refused by name,
and the run continues as it was.

**Removing a component while the run is up.** Take the module or solution out
of the composition and send the same `SIGUSR1`. A root the run started and the
composition no longer names is withdrawn: the flow stops what only that root
needed, dependents first (what the remaining roots reach keeps its process),
and in a host environment the native cluster takes each stopped workload out
of its module's manifest: a module still running an identity workload is
delivered again listing what remains, and one running none is withdrawn — its
manifest at the next generation with `removed: true` — then forgotten. The
host keeps its process, and the envelope is untouched. A withdrawal is
terminal for the binding at the host, as it is for a published one: the
component comes back under a new instance name. The roots a `run service` or
`run solution` names on its command line are never withdrawn; a workspace run
pins none. An update of a running component is its own restart: a manifest
names no build, so a rebuild changes nothing the host is told.

```bash
codefly run workspace --fixture dev-admin          # the host and every module
codefly run workspace --runtime-context native \
  --exclude-dependency documents/libreoffice,documents/docx \
  --exclude-workspace-configuration document-formats   # container-only services out
```

`--exclude-workspace-configuration` is also accepted by `codefly run service`
and `codefly run solution`.

In a composition whose environment declares a `host`, a native run stands in
for the cell the composition would be delivered to: every `module-identity`
service is issued a workload credential when it is projected, its module's
signed manifest is delivered to the host once it runs, and the module is
offered for installation in the host's own registry. See
[module-manifests.md](module-manifests.md#a-native-run-the-run-answers-as-the-cluster).

A component declaring `solution.frontend.codefly.yaml` has its remote built
before native delivery, only when what the build reads changed: its npm
project's files, tracked or new (never an untracked `.env`), the local
packages it depends on, and its lockfile. It builds a staged copy of exactly
those files with the remote's own `npm ci` (when the lockfile changed) and
`npm run build`, natively, or in the pinned Node image when the service owning
the page runs in a container, and before the run-wide delivery lock. Failure
names the component and includes the build's output; an old dist is never
delivered instead. The complete generated bundle is retained by digest in the
existing artifact cache. See [module manifests](module-manifests.md) for
source and cache semantics.

### `codefly run service [name...]`

Run one or more services locally with their dependency graph.

Naming several services runs them as roots of a single graph: the services they
share are resolved once and started once, and each root is wired to them exactly
as it would be on its own. This is what a product composition needs — several
solutions against one host — because a graph per solution collides on ports and
on container-recovery scope, and `--stand-alone` cannot stand in for it (it skips
the dependency *wiring* too, so a second solution has no host endpoints to
resolve).

`--service-path` and `--stand-alone` each select or carve out a single service,
so naming more than one root with either is rejected. `--exclude-root` leaves
out the first service named; the ones named after it still start.

For a local recovery check, pass `--recover-service-once module/service`.
If that workload exits after startup, its own agent stops the old instance and
the run starts the service again through its normal initialization and admission.
The other services stay in the same graph. A second exit of that workload,
an unselected workload exit, a failed startup or a lost agent ends the run.

```bash
codefly run service api
codefly run service beacon-go/backend quill/backend   # One graph, shared host started once
codefly run service api --standalone              # Run without dependencies
codefly run service api --runtime-context nix     # Use nix runtime context
codefly run service api --service-path ./my-svc   # Override service path for this run
codefly run service api --fixture seed            # Use a named fixture
codefly run service api --remote backend/db:staging  # Use remote dependency
codefly run service api --output-env .env         # Write the full owner-only SDK/runtime env
codefly run service web --output-env .env --output-env-service backend/api
codefly run service api --exclude-root            # Only run dependencies, not the service itself
codefly run service api --profile local           # Use a named workspace run profile
codefly run service api --exclude-dependency infra/temporal  # Omit optional dependency
codefly run service api --silent backend/db       # Suppress log output for a dependency
codefly run service api --cli-server --open       # Run headless with the local dashboard and open it
codefly run service api --readiness-timeout 10m   # Extend the startup readiness deadline
```

**Key flags:**

| Flag | Description |
|------|-------------|
| `--standalone` | Don't start dependency services |
| `--exclude-root` | Start dependencies only, skip the target service; when the root owns `--output-env`, compose its SDK environment without loading its agent or process |
| `--profile` | Select a named run profile from `workspace.codefly.yaml` |
| `--exclude-dependency` | Exclude optional dependency services from this run. Repeatable; accepts `module/service` or an unambiguous service name. |
| `--service-path` | Override the path to the service directory, for this run only and for the service being launched. To override a service durably, on any layout, see [Overriding one service of a composed module](#overriding-one-service-of-a-composed-module) |
| `--runtime-context` | Runtime context (`native`, `nix`, `container`, or `free`; `free` picks each agent's first advertised backend) |
| `--fixture` | Named fixture for test data |
| `--remote` | Use a remote service instead of local (format: `module/service:environment`) |
| `--silent` | Suppress output for named services |
| `--output-env` | Write the root service's full SDK/runtime environment (including configured secrets and dependency connections) to an owner-only file |
| `--output-env-service` | Export a specific running service (`module/service`) instead of the root |
| `--load-only` | Stop after Load phase |
| `--init-only` | Stop after Init phase |
| `--cli-server` | Start the CLI gRPC/Connect server and the embedded dashboard (implies headless output). The address is derived from the workspace name and `--naming-scope`; the run claims it before building the flow and fails if another process holds it |
| `--open` | Open the dashboard in the browser (requires `--cli-server`) |
| `--temporary-ports` | Run as a disposable invocation: ephemeral ports plus a generated naming scope isolating the run's agents, containers and runtime state. The Codefly SDK sets it for test-owned dependency stacks; see [disposable invocations](agent-ci-port-isolation.md#disposable-invocations) |
| `--naming-scope` | Fold a caller-chosen label into port derivation and resource names. Wins over the scope `--temporary-ports` would generate; passing it empty asks for no scope at all |
| `--readiness-timeout` | Maximum time the flow may remain not-ready (default `5m`). On expiry the run fails and names the service, endpoint, predicate, and last probe reason that held readiness. |

For gRPC, startup checks use the standard health service by default. An
endpoint that explicitly declares `health: {readiness: {kind: transport}}`
is checked by opening its TCP socket. This supports services that require
signed admissions for every RPC, including health calls. A successful
transport check alone cannot confirm the application is ready to serve.
For a declared HTTP probe, including Connect admission readiness, the CLI
requests the declared path with GET and checks the expected status and body
without following redirects. It leaves undeclared HTTP routes untouched.

Run profiles define intentional local runtime shapes in
`workspace.codefly.yaml`:

```yaml
run-profiles:
  local:
    exclude-dependencies:
      - users/accounts
      - coordination/work-coordinator
    exclude-workspace-configurations:
      - internal-auth
      - forge-edge-auth
  saas: {}
```

`exclude-dependencies` contains service references (`module/service` or an
unambiguous service name). `exclude-workspace-configurations` contains names
declared by a service under `workspace-configuration-dependencies`. Codefly
validates the selected profile and all references before starting agents.
Repeatable `--exclude-dependency` values add to the profile's service
exclusions.

A profile also says how its services run, and a run can say it for itself:

```yaml
run-profiles:
  built:
    runtime:
      default: native            # optional
      by-agent:
        python-fastapi: container
      by-service:
        users/accounts: container
```

```sh
codefly run service --profile built
codefly run service --runtime-context-for users/accounts=container
codefly run service --runtime-context-for agent:go-grpc=container
```

`runtime` selects a runtime context by service, then by agent, then by its
default. `--runtime-context-for` is repeatable and outranks the profile key by
key. The run's selection outranks `preferences.codefly.yaml`, a developer's
standing default, which outranks `--runtime-context`. An unknown context, an
unknown service and an agent no service uses are refused before anything
starts, in a profile, on the flag and in the preferences file alike; that file
names a service by `module/service` or, when unambiguous, by bare name. A service an agent can
start from its built image runs from that image under `container`; see
[local container runtime images](development-loop.md#local-container-runtime-images).

The two lists are coupled when a workspace configuration names an excluded
service: excluding a producer from the run leaves any
`${endpoint:<module>/<service>/<endpoint>}` reference to it with nothing to
resolve against, so the run is refused naming the group, the key and the
excluded producer. Exclude that group under `exclude-workspace-configurations`
as well (or stop excluding the producer) — a reference is never silently
dropped.

Profiles affect run composition only: they do not rewrite service or workspace
manifests, and build and deployment operations ignore them. In-process callers
select the identical resolver through
`control.RunRequest{Service: "mind/mind", Profile: "local"}`.

#### Generated secrets

A run generates the secrets its environment declares, the way `codefly deploy
secrets` generates a cell's: under `service-secrets.generate`. An environment
run locally names no secret store, since its store is the workspace's own
secret configurations, so it declares the generators alone:

```yaml
environments:
  - name: local
    service-secrets:
      generate:
        - scope: workspace
          configuration: hop
          keys: [PROOF]
        - scope: workspace
          configuration: tracing-read-cursors
          keys: [CURSOR_KEY]
```

Before it loads configuration, the run sets every declared key the
configuration does not hold yet to a value minted by the same generator, into
the file `codefly config generate` writes (`configurations/<profile>/<group>.secret.env`,
0600, refused when git would track it), and says which keys it generated,
never their values. A held value is never rotated. A `service` generator names
the services it covers; a local run guesses none. A `workspace` generator for a
group the workspace inherits from a composed workspace, and does not author, is
refused unless the group is declared under `configuration-extensions`: the
generated file is an own group, which would replace the inherited one whole
(the hop's `MODULES` lost, and every route with it); declared, the generated
keys extend it. An environment whose
`service-secrets` names a store keeps its secrets there, and a run writes
nothing for it; a render refuses a secret in an environment that names no
store, since it carries secrets only as references into one. So a playground
needs no make target or script that calls `codefly config generate` before it
runs: its environment says what is generated.

### `codefly run solution`

Boot a whole solution as a unit from its root. A solution root is a workspace
whose module declares a `service-entry` — the single runnable service the rest
of the composition hangs off. `run solution` resolves that entry and delegates
to the same dependency-graph orchestration as `run service <entry>`, so a
solution boots exactly the way its entry service does — no second sequencing
engine.

```bash
codefly run solution                         # From a solution root
codefly run solution --fixture dev-admin     # With a named fixture
codefly run solution --env local --headless  # Headless (CI, MCP, pipes)
```

The composed modules resolve through the [module resolver](#module-composition):
committed identity (`source` + `version`) plus a gitignored `codefly.local.yaml`
overlay, so the identical command runs in CI (everything pinned, no sibling
checkouts) and against your local worktrees.

The root is the module declaring a `service-entry` that no other
entry-declaring module depends on. A composed host declares an entry of its own
(the module a browser reaches first), but a solution's entry depends on the host
— through its services' `service-dependencies`, transitively, or through its
manifest's `api.consumes` — which makes the host a dependency, not a competing
root. That holds whether the solution is the workspace's own module or one
composed by `source` + `version` beside the host, so a product composition that
composes both runs the solution without naming it. When more than one entry is
left with nothing depending on it, the workspace's own module (`path: .`, or the
one named like the workspace) is the root; it errors clearly when no module
declares a `service-entry`, or when several do and none depends on another.

A solution entry — the `service-entry` of a module shipping a
`solution.codefly.yaml` — boots with what the composition would otherwise have
to hand-set, derived from that manifest wherever the module is (the workspace
root, or the cache checkout of a composed one): `CODEFLY__API_CONSUMES`, the
projection of its `api.consumes` the solution runtime registers each consumed
module's upstream from. The run does not invent endpoints: the host
addresses the entry resolves (the gateway's `rest`, the frontend's `http`) are
the `service-dependencies` its `service.codefly.yaml` declares, and an address it
does not declare is not injected.

The fixture this run uses is resolved against the composed packages' manifests
before anything boots, so a typo fails at load naming the fixtures that do exist
rather than starting the whole stack and failing somewhere inside it. What is
checked is the *resolved* selection, not the flag: an environment declaring
`fixture:` in `workspace.codefly.yaml` is verified the same way when `--fixture`
is absent. The same check runs on `codefly test service`/`test solution` and on
the control-plane and MCP `test_service` path. Run
[`codefly show fixtures`](#codefly-show-fixtures) to see what a workspace
declares.

Only the selected name is judged. A name two composed packages declare
*differently* is refused, because that selection would no longer name one seed;
a clash on some other name is not this run's problem and does not block it. One
package composed under two module references declares its fixtures twice,
identically, which still names one seed and is not a clash.

Two cases pass without verifying anything, and both say so rather than passing
silently. A composed package that could not be read may be the one declaring the
selection, so the run proceeds with a warning naming what went unverified. And a
workspace whose readable packages declare no fixture at all is unaffected — the
name travels to the runtime as `CODEFLY__FIXTURE` as before.

**Behavior change:** once every composed package is readable and at least one
declares a fixture, that set is authoritative, so a name none of them declare is
refused — including one a service implements itself. Select such a fixture for
the service that implements it with
`--set <module>/<service>:CODEFLY__FIXTURE=<name>`, which is layered last and is
authoritative by construction.

Two rules follow from one facade prefix being one route, and the run reports
what it injected rather than leaving a gap to be discovered at runtime:

- Two `api.consumes` entries claiming the same `as` prefix are rejected — one
  `/v1/<prefix>/*` route cannot reach two modules. (`sync` and `package` already
  reject this; the run's lenient decode skips the full schema check, so it is
  enforced here too.)
- An entry binding only part of `module`/`service`/`endpoint` is rejected: it
  would project into an endpoint key built from empty segments.

**In a GitOps render** (`codefly deploy gitops render`, restricted profile) the
same projection reaches the deployed solution: `CODEFLY__API_CONSUMES` is
rendered into the entry service's ConfigMap with the value a run injects. The
projection names routes, not credentials, so it is a plain value; a render never
writes a secret value into the tree.

**The host gateway is handed the routes solutions consume through it, and
each solution's own backend.** A solution calls a consumed module through the
host's gateway (`/v1/<as>/…`), and a browser reaches a solution's page and
backend through it (`/<alias>/…`), so the environment's `host.gateway` service
receives a `CODEFLY__ENDPOINT__…` carrier for every module endpoint a composed
solution's `api.consumes` names and one for every composed solution's backend
and every module's declared page — the one `http`, `rest` or `connect` endpoint
its `service-entry` declares (Connect is HTTP on its own listener, so a gRPC +
Connect backend owns a page; one `rest` beside one `connect` is forwarded to
`connect`, since REST is deprecated; none or several is refused, naming the
endpoints the entry declares) — in a run at the address the run allocated, at
the gateway's own network access; in a render at the producer's in-cluster
address. The gateway resolves both through the Codefly SDK from the carrier and
forwards plain HTTP: a solution reports no address and serves no certificate,
the mesh carries its identity.
No dependency edge is added: the gateway neither waits on nor builds a module
or a solution. The derivation is the one every carrier uses (the producer's
own mappings, judged by its declared visibility for the gateway's module, so a
solution's backend endpoint is `visibility: internal`). A composition with no
single answer — a consume that names a module under another `as` (the host
routes `/v1/<module>`), a module the workspace does not compose, two solutions
reaching one module through different endpoints, or a solution entry with no
or several HTTP endpoints — is refused naming it. One route that cannot be
derived — an endpoint the gateway's module may not reach, a producer outside
the run or not addressed yet, no address at the gateway's network access — is
**refused in a render** (a committed tree never ships a gateway that answers
that module 503) and **warned in a run**, once, naming it: the gateway starts
with every other route.

**A native run is loopback, except the host gateway.** The address a native
run hands every service to listen on (its own `CODEFLY__ENDPOINT__…` carrier)
is a loopback address, the laptop's stand-in for the mesh's reachability rule:
nothing off the machine reaches a service, and only the host's gateway may be
reachable off loopback. A service must listen on exactly the host its carrier
names. Once a service is Running the run dials each of its ports once on each
of the machine's non-loopback addresses and **warns** when one answers, naming
the service, its agent and the address; it is a warning until every agent
listens on its carrier's host, when it becomes a refusal.

A render delivers a service the **same workspace configuration groups** `codefly
run` delivers it: the groups it declares under
`workspace-configuration-dependencies` unioned with the ones the composition root
provides run-wide. For a run of the whole composition only the addresses inside
those groups differ — in-cluster here, loopback or the runtime context's family
under `run`.

**A composition root's credentials go only to the services that declare its
group.** A root group's ordinary values reach every service; a value of it that
carries `secret:` or whose key is credential-named — and a whole
`<name>.secret.yaml` group, which is a credential document rather than a key —
reaches the services that list the group in
`workspace-configuration-dependencies`, and nothing else, under `run` and in a
render alike. This is a **change in both paths**, and the reason
is least privilege: a render now resolves root groups, so without this every
workload of the composition would receive every root credential as a mandatory
`secretKeyRef`, one compromised service would yield all of them, and the store
would hold a copy of each credential per service. If a service needs a root
credential, declare the group:

```yaml
workspace-configuration-dependencies:
    - work-context
```

Nothing else changes for it — a declared group has always delivered its
credentials by reference — and `codefly deploy secrets` plans a store entry only
for the services that receive one.

A root group's `${endpoint:…}` is held to the producer's export boundary exactly
as a declared group's is: a reference to an endpoint whose visibility is
`private` is refused rather than delivered, while `internal` and `public` permit
every module of the composition. Neither a root group nor a **bare** service
dependency is a way to reach an endpoint a declared dependency on that endpoint
would be refused — the addresses a `${endpoint:…}` can resolve to are filtered by
the producer's declared visibility, whichever way they were bound.

Since core v0.14.0 an endpoint declaration has three axes, and the CLI reads
them as core defines them: `visibility` is **reach** (`private`, `internal`,
`public`); `exposure` is **addressing** (`public` for an address reachable from
outside the workspace, `none` otherwise — required on every `visibility: public`
endpoint, and the one condition a Public network instance exists on; a
visibility never means an address); `location: external` is where an endpoint
lives. `allow-modules` is never written: the allow-list of an internal endpoint
is derived from its consumers' declared `service-dependencies`, and a manifest
authoring one, in any spelling, fails to load, as does the former
`visibility: module`. A module's interface entry says `internal` or `public`
and names nobody; omitting an endpoint from the interface keeps it private.

**A reference must name one endpoint.** Core's trailing token matches an
endpoint's name *or* its API, so `${endpoint:platform/authority/rest}` matches an
endpoint named `rest` and every endpoint whose api is `rest`. If more than one of
them is visible to your module **and none is named exactly as you wrote it**, the
reference is refused and names the candidates: write the endpoint you mean. If
exactly one is visible it resolves as before, and if you named an endpoint your
module may reach it resolves to that one — a sibling sharing its API cannot take
its place, including when the named endpoint has no address for your runtime
context (you get an error naming the value, not the sibling's address).

So a producer declaring both `grpc` (api `grpc`) and `admin` (api `grpc`) is
fine: `${endpoint:…/grpc}` means `grpc`. What is refused is a token that names no
endpoint and matches two, such as `${endpoint:…/rest}` against endpoints `api`
and `admin` that both expose `rest`.

Two references into the same producer each resolve to the endpoint they name.
Where that is impossible you get an error rather than the wrong address: if the
endpoint you named has no address for your runtime context while a sibling
sharing its API does, or if two references would need the producer's endpoints
found in opposite orders (each endpoint's name being the other's API), the
reference is refused and the message names what to change.

**One case is not yet right, and it is worth knowing before you hit it:** if you
name an endpoint your module may **not** reach while a sibling sharing its API is
visible to you, the value resolves to the sibling instead of telling you the
endpoint you asked for is private. Name a visible endpoint, or declare the
visibility you need; the refusal this should give instead is a tracked
follow-up.

**What a service is handed is judged with the composition.** The dependency
addresses a service, a job or an SDK process receives — on the agent's request,
in the output environment file and through the CLI server's
`GetDependenciesNetworkMappings` — are resolved with the workspace as the
provenance of every edge: a dependency onto an endpoint private to another
module is refused, a solution's run-stage dependency onto a module's endpoint
is refused (a solution reaches modules only through the host), and only a
run-stage dependency has an address to consume at all.

**This can refuse less than it delivered before, in one case:** a cross-module
bare dependency (`service-dependencies` naming the service and no endpoints) used
to put *every* endpoint its producer published into the set a workspace
configuration value could interpolate, including ones private to the producer's
module. Those are no longer interpolatable. Name the endpoint you consume in the
dependency and declare its visibility to permit your module. A reference naming a producer the workspace
does not have is refused both when the plan is checked and when the value
resolves — including one supplied by an invocation-scoped override
(`CODEFLY__WORKSPACE_CONFIGURATION_OVERRIDES`, which an integration harness
sets; this is not `--set`, which is a per-service runtime environment override),
because the plan check reads a loaded configuration rather than the directory.

**This can refuse a composition that rendered before.** An endpoint with no
`visibility:` declared defaults to `private`, so a composition-root group
referencing one used to have that value silently dropped for every service
outside the producer's module and now fails them by name. Declare the visibility
the reference needs, or stop referencing a private endpoint from a group every
service receives. The former `visibility: module` is refused at load; write
`internal`, which permits every module of the composition.

Three asymmetries remain, and **all three leave the run with fewer values than
the render, never the reverse**, so a deployed workload never loses a value
because of how you ran things locally: a run profile trims the run only; a root
group's reference does not order the run, so under `--temporary-ports` its
producer may have no address yet; and a run of fewer services than the
composition does not contain the producer at all, so `codefly run
payments/worker` drops a value the render of that same service resolves. Each
drop is logged at WARN naming the consumer, the producer and the reference. The
rule, the mechanisms and the tests that pin them are in [the orchestration
engine's workspace configuration
groups](orchestration.md#workspace-configuration-groups).

#### A service whose module ships no secret file

A restricted render promotes every secret key a service's own configuration
declares into a `secretKeyRef` on `secret-<service>`, and reads that
configuration from the service's own `configurations/<profile>/`. A composition
resolves a pinned module into a module cache it never writes to, and a module
that commits no `*.secret.env` (its store's credentials are generated by the run
that composes it) therefore declares no key to the render — where the postgres
agent refuses the deployment: `postgres deployment requires a typed Kubernetes
Secret reference for CODEFLY__SERVICE_SECRET_CONFIGURATION__<MODULE>__<SERVICE>__POSTGRES__POSTGRES_USER`.
A local run has no such gap because it generates the file before loading
([generated secrets](#generated-secrets)); a hosted render's store is seeded
from the render itself.

So the render also reads the environment's `service-secrets.generate`: a
`service` generator naming the service declares that its keys exist and that
the store holds them, and the render promotes each key the service's
configuration does not declare itself as if it had, key name only. The
projected ExternalSecret reads it, `deploy secrets` plans it as `generate`, and
no module tree is written or widened. A key the service does declare keeps its
own declaration, and a generator naming other services, or the workspace, adds
nothing to this one. The render says which keys it promoted this way.

<a id="codefly-deploy-gitops-render-secret-consequence"></a>

#### A root group's credential, and what `deploy secrets` can and cannot seed

A credential-named value in a composition-root group renders the way a declared
group's always has — as a `secretKeyRef` on `secret-<service>`, never inline in a
committed manifest — so the environment's `service-secrets` store must hold that
key for the projected ExternalSecret to materialize it. The key is core's
encoding of the group and the value, e.g.
`CODEFLY__WORKSPACE_SECRET_CONFIGURATION__WORK_CONTEXT__AUTHORITY_TOKEN`.

`codefly deploy secrets` **discovers** that key from the render. It supplies the
value only from a source its planner can reach:

- the store already holds the property (`keep`);
- a federation derivation covers it (`derive`, `update`);
- another remote key in the environment holds the same configuration value
  (`propagate`);
- the environment's own `configurations/<profile>/<group>.secret.env` holds the
  value — the file `codefly config set` writes (`configured`);
- the environment declares a generator for the key under
  `service-secrets.generate` (`generate`).

The render discarded the credential's plaintext — that is what keeps it out of
the committed manifest — so the planner never sees the configuration value *in
the render*. It does see the operator's own file, and that is the source to
reach for: the group a root-group credential lives in is a workspace
configuration group, so

```bash
codefly config set work-context AUTHORITY_TOKEN=$TOKEN --env staging
codefly deploy secrets --env staging
```

plans it as `configured` and writes it, naming the file and never the value. A
credential that is in none of the five sources is reported as `require`: a value
**the operator must supply**, and `codefly deploy secrets --dry-run` lists every
such property as `remote-key#property (key)`.

So re-running `deploy secrets` after a root group's credential first reaches the
render makes the workload startable when its value is in the environment's own
configuration, and tells you which property to supply when it is not.

**First, a prerequisite every source depends on: the key must be read as a
property of a JSON document.** With no `service-secrets.defaults` and no
per-service `remote-keys` entry, a key falls back to the remote key
`<service>/<key>` read as a **bare value**, and the planner refuses that shape
before it chooses any source at all — *"remote key … is read as a bare value;
only a JSON document read by property can be planned"*. Configuring the value or
declaring the generator without this gets you that refusal, not the value and
not even the `require` line. One environment-wide declaration covers every
service:

```yaml
service-secrets:
  secret-store:
    name: cell-secrets
    kind: ClusterSecretStore
  defaults:
    key: "{module}-{service}"
    property: "{key}"
```

With the key plannable, supply the value with `codefly config set` as above, or
declare a generator for it so the verb can mint it:

```yaml
service-secrets:
  generate:
    - scope: workspace
      configuration: work-context
      keys: [AUTHORITY_TOKEN]
```

The full source table, and why each property is resolved by its secret key
rather than by the store property it is filed under, are under [`codefly deploy
secrets`](#codefly-deploy-secrets--seed-the-store-from-the-render).
`TestARootGroupCredentialWithNoSourceIsRequiredNotSeeded` and
`TestARootGroupCredentialTheEnvironmentDeclaresIsGenerated`
(`pkg/deploysecrets`) pin both outcomes against an empty store, and
`TestARootGroupCredentialCannotBePlannedAsABareValue` pins the prerequisite —
each deriving the remote reference from the environment's own declarations
rather than assuming a shape.

Every run and render also carries a service's **self endpoint** —
`CODEFLY__SELF_ENDPOINT__<MODULE>__<SERVICE>__<ENDPOINT>__<API>`, core's carrier
— beside its listen address `CODEFLY__ENDPOINT__…`: the in-cluster address in a
render, the address matching the runtime context in a run.

### `codefly run job [name]`

Run a job (scheduled or one-shot task).

```bash
codefly run job db-migration --module=backend
codefly run job db-migration --module=backend --with-services  # Start service dependencies first
```

### `codefly delivery key`

Create or load this machine's developer delivery key and print its key ID and
public key PEM. A native run (`codefly run service`, `solution` or
`workspace` in a host environment) needs no workspace entry for it: the run
owns a temporary CA and writes the host's local profile itself, admitting this
key for the host's domain, so nothing per machine is committed to a shared
composition. Add the ID under `host.developers` on a declared local k3d
environment before running it. Private custody stays in the OS keychain, or a
0600 file in `~/.codefly/delivery-keys` when no keychain is available. The same
machine key is returned on later calls.

```bash
codefly delivery key
```

### `codefly delivery prepare`

Write the paired documents `codefly delivery apply` sends, from the carriers a
render already settled and the declarations the modules themselves hold.

Each document carries both signed halves: the Core carrier the overlay holds —
settled at its generation by the publish that wrote it — and the authority
declaration signed against that carrier's exact bytes, read from the modules:
method policies, scope ceilings, roles, owner-awareness, the installation
selector and its person-context edges. Core's own manifest has **no roles
field**, so this is the only way a module's roles reach a host.

A GitOps publish toward a host that declares `codefly.dev/composition` writes
these same documents into the overlay itself; `prepare` is for sending a pair
from outside the Job.

Nothing is re-rendered and no generation is re-settled. A manifest the overlay
does not carry is not invented here, and a manifest whose carrier is unsigned
is **refused by name** rather than prepared Core-only — a document that quietly
dropped the authority half would reach the host looking like a success and
compose the module with no roles. A withdrawal declares nothing and keeps its
Core-only identity.

Signing uses release custody (`VAULT_ADDR` + `VAULT_TOKEN` +
`CODEFLY_RELEASE_TRANSIT_KEY`, or `CODEFLY_RELEASE_KMS_KEY`). `--developer`
signs with this machine's developer key instead, which only a local
qualification host admits; it is never chosen implicitly, because a
developer-signed document delivered to a real host is refused there, far from
the cause.

```bash
codefly delivery prepare --overlay deployments/environments/aurora/modules/quill/delivery \
  --out ./prepared --env aurora
codefly delivery prepare --overlay ./delivery --out ./prepared --env local --developer
```

### `codefly delivery apply`

Send the prepared paired delivery documents a render wrote to the host's
composition interface — `host.composition.v1.CompositionService/ApplyManifest`.
This is what a cell's delivery Job runs: a GitOps publish toward a host whose
delivery endpoint declares `codefly.dev/composition` writes one paired document
per manifest into the delivery overlay and renders the manifest Job to run
`/bin/codefly delivery apply` with the projected token, from the codefly
companion `0.0.11`, pinned by digest. `0.0.7` was the first tag whose static
binary carries this verb, but its core refuses the
`authority.source_governance` field this CLI renders; the companion's core must
be at least the CLI's, which `TestThePairedDeliveryImageDecodesWhatThisCLIRenders`
checks against the pinned image.

Each document is one `ApplyManifestRequest` carrying **both** signed halves:
core's module manifest in its DSSE carrier, and the authority declaration
signed against that carrier's exact bytes — method policies, scope ceilings,
roles, owner-awareness, the installation selector and its person-context edges.
Only this interface takes the pair. The host's legacy HTTP manifest route takes
the Core half alone, so a module delivered that way reaches the host with no
roles at all.

A prepared document carries **no credential**. A delivery credential is a
projected ServiceAccount token with a lifetime of minutes, and one written into
a rendered manifest would be a published secret and expired by the time the
manifest synced — so a document that holds one is refused rather than sent. The
credential is read from `--identity-file` at execution, once per request, so a
token rotated between rounds is the one the next round sends. It is sent raw in
the request's credential field, because the host adds the bearer scheme itself,
and it is never printed and never passed as an argument.

Documents are sent in **rounds**: every pending one once per round, then a
pause that doubles up to `--max-pause`, until each is answered or `--budget` is
spent — so a document the host keeps failing never keeps a later one, a
withdrawal among them, from its first attempt. A refusal the host means (an
invalid document, a refused carrier, a stale or rewritten generation, a
withdrawal it keeps terminal) refuses that document and is not retried; only
"not serving yet" — unavailable, out of time, out of capacity — is. The command
fails when any document was not accepted, so a delivery that did not land fails
the Job that ran it.

`--address` is `<host>:<port>` of the endpoint the environment's `host.delivery`
names. A Connect endpoint is one: a Connect server answers the gRPC protocol on
the same listener (h2c in plaintext). Pass `--secure` only for a delivery
endpoint that serves TLS itself.

```bash
codefly delivery apply --documents /etc/codefly/delivery \
  --address accounts.platform.svc.cluster.local:8081 \
  --identity-file /var/run/secrets/codefly/delivery-token
codefly delivery apply --documents ./prepared --address localhost:8081 --identity-file ./token --budget 2m
```

### `codefly run cluster [module...]`

Run the composition on the environment's local **k3d** cluster through the same
signed delivery a cell receives — the local half of solution and module
delivery (cli#918). The environment declares `cluster.kind: k3d`,
`cluster.context`, a `host` block listing `host.developers` and stating
`host.trust_anchor` (the path the host reads its trust anchor from), a `registry.url`
the cluster pulls from, and the gitops `fetch-repo-url` of the local fetch
remote.

```bash
codefly run cluster --env local --app-project platform           # every composed module
codefly run cluster documents --env local --app-project platform --yes
```

It installs Argo CD if the cluster has none (the release pinned by
`argoCDCommit` in `pkg/deployments/local_cluster.go`). It provisions the modules' namespaces, writes the local host's trust
anchor — one public-key verification policy admitting the
listed developer key held on this machine, bound to this cluster's CA fingerprint, re-written (and the
host restarted) when the cluster is recreated — then for each module renders it (images built and pushed),
publishes it signed with your local developer key and
promotes it locally — the developer's signed publish is the approval on a local
cluster, so it fast-forwards the local base branch and generations rise with
each rebuild — serves the latest promotion to Argo CD, applies each module's
Argo bootstrap, and waits for every delivery Job, printing the host's answer
for each module manifest. A refused delivery fails the run. `--delivery-timeout`
bounds each wait. Stopping a run is not removal: a binding is withdrawn by a
published withdrawal. See [module manifests, "Local runs"](module-manifests.md#local-runs),
which also lists what the local host's profile must contain.

No workload is issued a certificate: a workload's transport identity is the
cell's mesh principal, the SPIFFE ID of its ServiceAccount, which the mesh
presents on every hop and the workload never does. A service requesting
`workspace-configuration-dependencies: [module-authority]` is handed that
principal (with the host's two audiences and the internal token) by the
render, and runs as the account it names. The edges the mesh admits are
delivered as data in the render record (`meshEdges` in
`.codefly-render.json`), for the cell's applier to compile; see
[module manifests, "Mesh edges"](module-manifests.md#mesh-edges).

### `codefly build runnable <name>`

Build and verify a native Runnable through its pinned Builder agent. `name` may
be `module/name` or an unambiguous bare name. `--output` selects a new directory
(the CLI-owned default is replaced on each build);
`--json` emits the verified package descriptor. This does not install or invoke.
See [Runnables](runnable.md) for prerequisites, evidence and current limits.

```sh
codefly build runnable word-count --output=/tmp/word-count-build --json
```

### `codefly build service [name]`

Use `--push --metadata-file PATH` to capture the origin service’s registry
identity. After a successful build and cleanup, the command atomically writes
a JSON object such as `{"image":"registry.example/team/web:0.0.0","digest":"sha256:…"}`.
The reference includes registry and tag rewrites and may identify a verified
cached image. A missing digest or multiple output images fail the command
even if a push succeeded. A failed run can leave an older file in place.
Read it only after a zero exit status and pin the digest because a tag can move.


Build a service container image via the agent's builder.

```bash
codefly build service api
codefly build service api --standalone  # Build without dependency resolution
```

To build and push a single service's deployable image for a target environment —
the targeted fix for one image on a live cell, without re-rendering the module's
whole manifest tree — add `--push --env <env>`. The build owns the deployment
platform (`linux/amd64`) and build env exactly as a module render does, and on
success prints the pushed image's immutable digest (`Image digest sha256:…`).
Pass `--stand-alone` to build only the named service. To run the amd64 build on a
native/remote builder instead of local QEMU emulation, point it at a preexisting
docker buildx builder with `--builder <name>`. A service importing a private Go
module builds from modules the host fetched before the build, see [Private Go
modules in image builds](#private-go-modules-in-image-builds):

```bash
codefly build service front --env production --push --stand-alone --builder amd64-remote
```

A successful build also archives the generated build recipe (the `builder/`
Dockerfile and its sibling files) into `services/<svc>/build-recipes/<agent-version>/`,
with a `recipe.codefly.json` manifest recording the producing agent and per-file
digests. The live `builder/` tree is transient — re-rendered per machine and
excluded from composed modules — so this committed archive keeps the reproducible
recipe durable and inspectable for a consumer without the codefly toolchain. The
Dockerfile expects the service directory as the build context (it `COPY`s
`builder/…` paths); restore `builder/` from the archive, then rebuild directly,
e.g. `docker buildx build --platform linux/amd64 -f services/<svc>/builder/Dockerfile services/<svc>`.

### `codefly test service [name]`

Run one service's tests through its agent Test RPC. This is the focused local
runner and supports target, filter, suite, timeout, race, coverage, and native
runner arguments. Unit/default execution initializes only the selected target;
suite dependency modes will explicitly control live dependencies for
integration and end-to-end tests.

```bash
codefly test service api
codefly test service api --filter TestAuth --coverage
codefly test service frontend --suite e2e
```

The test path takes the same composition flags as `run service` — `--env`,
`--fixture`, `--profile`, `--exclude-dependency`, `--output-env`,
`--naming-scope` — so a test boots the graph the way a run does. One flag
behaves differently from `run`:

| Flag | Description |
|------|-------------|
| `--temporary-ports` | **On by default here**, where `run` defaults it off. Each invocation takes ephemeral ports plus a generated naming scope isolating its agents, containers and runtime state — overriding any scope the environment declares — so two concurrent `codefly test` runs in one workspace cannot collide. After the agents exit, the CLI reclaims the generated scope’s runtime data on both success and failure. Pass `--temporary-ports=false` to keep the declared scope and deterministic names, or `--naming-scope` to name the scope yourself |

For repeated local test runs, let the CLI generate the scope. Passing a new
explicit `--naming-scope` on each run leaves a separate persistent database
for each name. Reuse a stable name when the data should survive between runs.

A suite whose agent advertises `START_DEPENDENCIES` or `NONE` never starts the
service under test. The fixture and the process override
(`CODEFLY__API_CONSUMES`) still reach it:
Codefly delivers both on Init, which every service receives, and an agent takes
the first non-empty of the Init and Start values. `--output-env` is the one
input that cannot follow, because the exported environment is composed inside
Start — only there are the origin's endpoints and its dependencies' connections
final — so Codefly refuses that combination rather than writing a file that
silently omits them.

### `codefly lint usage [name]`

Check a service against the usage contracts of what it consumes.

```bash
codefly lint usage backend/api
codefly lint usage backend/api --json
```

A service agent may publish a **usage contract** (`codefly/usage/v1`, read by
core's `contracts/usage`): the rules for code that consumes the services it
manages, each with a reason and what to do instead. `codefly lint usage`:

1. gathers the contract of the service's own agent and of the agent of every
   workspace service it declares under `service-dependencies`, each agent
   asked once. External dependencies are provided outside the workspace;
2. asks the service's language plugin for its semantic index
   (`Code.GetSemanticIndex`). Source inspection also works for services
   without a runtime listener;
3. reports every place a rule's `detect` clause matches, with the rule's
   reason and its alternative.

```
store/open.go:12:9: error PG-OPEN-001 call: database/sql.Open
  Open the database through postgres.Open, never a driver (codefly.dev/postgres:0.0.151)
  why: A pool or connection opened with a driver carries no tenant or user identity ...
  do:  Call postgres.Open with the read-only and the read-write connection ...
```

A finding of severity `error` fails the command; a `warn` is reported and
does not.

The command also fails, with exit status 1, when the check is **incomplete**
and a rule could have matched in what went unread. Two things make it so: a
source file the plugin could not inspect, and a plugin whose analyzer does not
project calls outside functions and methods (module top-level statements,
package-level initializers), which is every plugin built before core recorded
them. The partial report is printed first, findings included; it is not a pass.
When the plugin cannot identify the language of unread source, any detect
clause can make the check incomplete. A partial index with known languages
can pass when none of its rules applies to those languages.

What it does not do yet:

- It reads dependencies on **services**. A solution's consumed **modules**
  are not read, and an interface-only dependency names no agent to ask.
- A call through an import alias (`import pg "…/pgxpool"`) or of a name
  imported on its own (`from psycopg import connect`) is missed, never
  guessed: the index records calls as written.
- There is no exception file, and `codefly lint service` does not run this
  check.

[`codefly sync usage`](#sync-usage) writes the same rules into the service's
`AGENTS.md`.

### `codefly test solution`

Test a solution as a unit from its root. It resolves the same `service-entry`
[`run solution`](#codefly-run-solution) boots, materializes composed pinned
modules, and delegates to the `test service` path with that entry — so a
solution is tested through exactly the orchestration that runs it, with the
solution-derived input (`CODEFLY__API_CONSUMES`) injected on the origin either
way.

```bash
codefly test solution                          # The entry's default suite
codefly test solution --fixture dev-admin      # Against a named fixture
codefly test solution --suite e2e --headless   # A named suite, headless (CI)
```

It also runs the **composition tests the composed modules contribute**. A module
that composes a package declares them under `contributions.tests` in its
`module.codefly.yaml`, and each runs in that module's own checkout at the
declared path — the same directory the composition renderer runs it in. This is
how a module ships a test that every solution composing it runs ("a solution
registered with me is reachable through my gateway") rather than one only its
own repository executes.

Every contributed suite runs even after one fails, and a failure names the
module that contributed it. A contributed failure does not suppress the entry's
own tests: both results are reported, and the command exits non-zero if either
failed. A workspace whose modules contribute no suites is unaffected.

### `codefly deploy service [name]`

Deploy a service to a target environment.

```bash
codefly deploy service api
codefly deploy service api --standalone
codefly deploy service api --env production --render-only
codefly deploy service api --wait-for healthy --wait-timeout 5m
```

`--render-only` writes a validated, inventoried service-owned tree without
calling Kubernetes.

`--wait-for` selects the completion stage the deployment must establish before
it is reported as successful — `applied` (the default: `kubectl apply` succeeded
and nothing more), `bootstrapped` (the owned schema-preparation Jobs also completed) or `healthy`
(the owned workloads also finished rolling out). `--wait-timeout` (default 10m)
is the total observation budget for the command, shared across every service it
observes. The same flags apply to `codefly deploy module`. See
[deployment completion stages](deployment-completion.md).

**The cell file.** A render for an environment that declares a `host:` block
also re-derives that environment's cell file,
`<gitops path>/cells/<environment>/cell.yaml` (`codefly/cell/v1`,
`pkg/gitops/cellfile`): one namespace entry per module tree rendered for the
environment, each workload as rendered — its exact pod selector, the account
and SPIFFE identity it runs as, the container that authenticates, every image
by digest — with the endpoints a serving workload declares (`port` is the
container port the mesh authorizes, `service_port` the Service's), who the
composition says calls them (service dependencies, a solution's
`api.consumes`, and every `${endpoint:<module>/<service>/<endpoint>}` a
service reads through a workspace configuration group it declares or its own
configuration for the environment — the render names each edge only the
configuration declares, and refuses a reference to an endpoint the
composition does not have, naming the service, the key and the target), the ingress routed onto them (a route onto an
endpoint the service does not declare, or does not expose `public`, refuses the render by route, service and endpoint,
as the mesh render does), the presence carrier of every module that renders a module manifest (the Job publish writes
to POST it: its pod labels, the `delivery` account in the module's namespace, its container and digest-pinned image,
declared from the same rule the Job is rendered from — the render never writes that Job, so it is never read off a tree),
and what the environment declares per `<module>/<service>` under `cell:`
and `egress:` (external hosts; a managed service's `egress-cidrs`). The
`cell:` entry names the platform `bindings` the service holds, `cloud-identity`
when it runs under a cloud identity, and `presenter`: the endpoints whose
listener accepts only a protected waypoint's assertion of the caller. The cell
fronts each presenter endpoint with a waypoint, admits the waypoint alone on
that port, hands the service the waypoint's identity and exports the principal
the waypoint runs as; the file carries the fact on the endpoint
(`presenter: true`). A presenter endpoint the service does not declare is
refused at render, by name. The labels that attach the waypoint to the presenter's
Service are the cell's to name and come from the environment's `service-mesh:`
block (`docs/configuration-contract.md`); the cell file does not carry them. A service whose render includes a non-serving
workload (an agent's bootstrap Job) is listed as a consumer of its own
endpoints, so the Job's identity is admitted to the service it bootstraps.

```yaml
environments:
  staging:
    host: {coordinate: region-a, component: platform-host, trust_domain: cell.example}
    telemetry: {otlp-endpoint: otel.internal.ops.example:443}
    cell:
      edge/gateway: {bindings: [identity], presenter: [workload]}
      shop/api: {bindings: [vault, identity], cloud-identity: true}
    egress:
      shop/api: {hosts: [identity.example.test, {name: api.github.com, port: 8443}]}
```

**A service reads its own egress from the same declaration.** A service that
declares the `egress` workspace configuration group receives, on every run and
render for the environment, `egress/HOSTS`: its `egress:` hosts as
comma-separated `host:port`, sorted and with every port explicit
(`api.github.com:8443,identity.example.test:443` for `shop/api` above), or empty
when the environment declares none for it. It is generated, never authored — a
render refuses an `egress.env` — so a service that admits only its declared
hosts never keeps a second copy of the list the cell allows
([workspace configuration groups](orchestration.md#workspace-configuration-groups)).

**Where a service's telemetry goes.** An environment's `telemetry:` block names
the OTLP intake its services export operational traces to: `otlp-endpoint` as
`host:port` (TLS; `insecure: true` for plaintext) or as an `http://`/`https://`
URL. On a hosted environment it is imported from the coordinate contract — the
producer resolves it, as it resolves every other address; `local` names the
developer's own collector. No service declares it and no configuration group
carries it: every service the CLI runs (`codefly run`, native or container) or
renders (`codefly deploy gitops render`) receives OpenTelemetry's own variables,
derived like the self-endpoint carrier and layered beneath an operator's `--set` —
`OTEL_EXPORTER_OTLP_ENDPOINT` (always a URL: a bare `host:port` is delivered as
`https://host:port`, or `http://` when `insecure`, because the scheme is how every
SDK learns the transport), `OTEL_SERVICE_NAME` (`<module>/<service>`) and
`OTEL_RESOURCE_ATTRIBUTES` (`service.namespace=<module>,deployment.environment.name=<env>`).
An SDK that sees them exports; an environment with no `telemetry:` delivers none
and a service exports nothing.

This cell file is the render's inventory of a composition; it is not the
retired `codefly/cell/v1` *import descriptor* that `environment import`
rejects below, which named a cluster's coordinates and never a workload. The file names its repository, branch
and revision (`source`) when the environment declares a gitops `repo-url` and `branch`
and the workspace is a git checkout; the render says so when it cannot. The
`revision` is the commit the render was **based on** (the checkout's HEAD), the
parent of the commit that will hold the rendered trees and the file — a render
cannot name the commit it is committed in — and equal to it only when the
render changed nothing. A consumer that pins the cell to an exact commit sets
`revision` itself (infra-kit's pin writes the commit it reviewed); a cell
tracking the branch reads the branch head. It is
regenerated whole — a workload absent from it is not delivered — and is what
the cell's infrastructure derives its namespaces, mesh contract, admission set
and verifier allows from, instead of transcribing them. The consumer validates
it as another repository's output; this side writes it deterministically and
reads it back through its own reader.

Because absence is removal, **the cell file is never written without a module
the workspace composes.** The per-module render records
(`.codefly/renders/<env>/modules/<module>/.codefly-render.json`) are what each
module's entries are derived from, and they are uncommitted render outputs
under the gitignored `.codefly/` directory: removing `.codefly/renders`
removes them, and a fresh checkout holds none. So a render that finds a
composed module with no record for the environment — none at all, or one
rendered for another environment — keeps that module's entries from the cell
file already on disk, exactly as the file had them, and moves only the
rendered modules' entries to the render's: the same rule a publish applies
against the delivery base's file (below), one step earlier. The render names
the modules it kept (`Cell file keeps the entries of <modules> as it had
them`). It never invents a digest: a module that no record and no file on
disk describes stops the render, which names each such module with the
command that renders it (`codefly deploy gitops render <module> --env <env>`,
or `render --all`) and leaves the file on disk as it was. A whole render
(`--all`) keeps nothing, and writes what the single-module render would have
written had every record been present.

The file is derived from the **composition**, not from whatever records the
checkout holds. A module removed from `modules:` leaves its render record
behind, and so does one that was never composed here; such a record is left
out of the file and deleted by the render that derives it — nothing could
render that module again — and the render says so, one line per record
(`removed .codefly/renders/<env>/modules/<module>: the composition no longer
declares it`). Every render that re-derives the cell file prunes this way, a single
module's and `--all` alike, because that is where the claim about the cell is
made; an environment with no `host:` has no cell file and nothing is pruned.

**A publish carries the cell file.** A cell admits only the builds its cell
file names, so a promotion that delivered a module's tree and left the file
behind would deliver builds the cluster refuses — every refused workload
looking like a fault of its own. `publish` therefore carries the workspace's
cell file into the promotion, at `<gitops path>/cells/<environment>/cell.yaml`
in the delivery repository, beside the module trees it is derived from and in
the same signed commit: it is among the plan's changed files and its diff, and
the plan names it (`cellFile`). **Every** module's publish carries it, not the
host module's alone: the file is derived from the whole composition and a
render refuses to write it while a composed module has no render for the
environment, so the file a publish finds describes every module, and a module's
own build is approved by its own promotion rather than by someone else
remembering to publish first. Every module of one `render --all` carries the
one file that render derived, so their promotions agree and merge; a module
re-rendered mid-round carries a different file and git reports the conflict
rather than merging two approved-build lists.

It is delivered **unsigned**, and belongs in no signed set: the module
manifests and the envelope are carriers a host verifies against the release key
before admitting a generation, while the cell file is regenerated whole and
read by the cell's infrastructure as values straight from the reviewed branch,
by a consumer that takes no envelope. Its custody is the signed promotion
commit that carries it and the review that merges it, like every rendered
manifest beside it.

Two publications to a hosted environment carry none, and say so in the plan
(`cellNotice`) rather than looking complete: a `rollback`, which restores a
module's delivered tree from a revision while the workspace's file names the
builds rendered now — if the file on the base branch does not name the restored
build, render the module at the restored source and publish it forward — and a
checkout with no cell file rendered at all.

**A publish holds the cell file to the base branch's.** The cell file is
committed with the rendered trees, and a cell admits only what it names, so
`plan` and `publish` read the workspace's cell file for a hosted environment
and the one the delivery base branch carries at
`<gitops path>/cells/<environment>/cell.yaml`, and refuse when the workspace's
removes a namespace, a workload, an endpoint or a consumer of an endpoint the
base admits — naming each removal and the modules it concerns. A removal the
composition explains needs no naming: when the module it concerns is no
longer in `modules:` (the namespace of a module removed from the composition,
or its consumer edge on another module's endpoint), **and the checkout has
seen the composition the base's file was rendered from**, the hold lets it
through and the plan reports it (`undeclaredCellRemovals`), and the
publication also removes that module's delivered tree from
`<gitops path>/modules/` with everything else it writes (`removedModules`):
the cell no longer admits anything of it, and the ApplicationSet that tree
carries would keep stamping Applications whose every pod the cell refuses.
The host is told by the module hosting the delivery API: its publish
withdraws every binding a dropped module last delivered, from its own
overlay, and the plan lists each (`hostWithdrawals`; see
[What publish settles](module-manifests.md#what-publish-settles)). A
checkout that never had a module and one that dropped it derive the same cell
file, so the history decides: when the workspace repository is the delivery
repository (it holds the base commit, or the delivery holds the workspace
revision the base's file names as its `source.revision`), the checkout must
contain the delivery base commit itself — the file's source revision is the
render's parent, and a `modules:` edit rides in the render's own commit, so an
unfetched checkout at that parent has not seen it — and the module counts as
declared when the configuration at that base commit, **or at the source
revision the base's file names** (when this history descends from it), declared
it: a `modules:` edit pushed to the delivery branch before the render leaves the
base commit already without the module while the base's file was rendered from
the composition that had it; when the two repositories
are separate, the checkout must contain that source revision, and the
workspace's own configuration **as committed at that revision** must have
declared the module (a render may run on an uncommitted `modules:` edit, and
a module of an imported workspace is another repository's history), or
nothing in this history vouches the module was removed rather than never
composed. A checkout that fails either test — a branch behind the base, an
unfetched one, a base file naming no source, a composition never committed —
is held as before, the refusal says what the history lacked, and naming the
module confirms the removal without pruning the tree. A promotion
of a module owns, on its own branch, the removal of such trees, so continuing
or retrying the publication that removed one is not refused as someone else's
change. A rollback removes none, and a directory under the modules path with
no render record is not a delivery and is left alone. Any other removal — a
module still composed whose render is missing from the checkout, a dependency
dropped, a service withdrawn — is
named with `--allow-cell-removal <module>` (repeatable); a consumer edge is
covered by naming either the endpoint's module or the consumer's, and the plan
lists every removal it lets through. A base with no cell file has nothing to
hold the workspace's to. The file held is the file carried — the same bytes,
read once — and the hold runs first, so a cell file whose removals nobody named
never reaches the promotion.

**A publish holds the module tree to the cell file.** The cell's execution
admission is derived from the file the promotion leaves on the base branch —
the one it carries, scoped to its module, or the base's own when the checkout
holds none — so a forward `plan` or `publish` reads the working render's
workloads exactly as the cell derivation does and refuses when a container of
them runs an image that file does not approve, naming the workload, the
container, the digest the tree runs and the one the file approves. Such a
promotion would merge and create no pod (`a container of this pod does not
run an approved digest`) while the old pods kept serving, so it is never
opened. The file lags the tree only when a render did not re-derive it, so
the refusal says to render the module again. `--allow-cell-removal` does not
reach this: it explains what the file withdraws, not what the tree runs. A
rollback moves no cell file and is not held here (its plan says what to do
when the base's file does not name the restored build).

To review a complete hosted render in one pull request, run both commands in the same checkout.

```bash
codefly deploy gitops render --all --env production
codefly deploy gitops publish --all --single-pr --env production --promotion-branch review/production
```

The second command requires a current render for every active module and a
matching CellFile. It checks dependencies against the proposed modules,
signs each delivery document, and requests an atomic push of the snapshots.
It verifies every remote snapshot before pushing the review branch. If a
server accepts only some snapshots, those revisions can remain advertised
without moving the review branch. Once the server permits all snapshots,
rerun the publish command and review its fresh plan. Leave the accepted
snapshot refs in place so the retry preserves their history.
The delivery branch stays unchanged until review and merge.
Check the exact promotion head against your rendered CellFile
before merging. Use the existing withdrawal procedure separately for
removals. Local self-promotion and unresolved contracts are unavailable
in this mode.

The existing sequential deployment command remains available.

```bash
codefly deploy gitops publish --all --env production
```

It renders the composition (`render --all`) when any module has no render a
publish would deliver — never rendered, its last render failed or never
finished, the composition's pins moved since, or a configuration group it
bakes in changed, or a pin-hold its judgement relied on has ended — and
otherwise renders nothing. It then publishes every
module whose delivery changes, each after the modules its services depend on,
then the composition's hop (its route table is baked in from the catalogs of
the modules behind it), then the module hosting the delivery API; a module
whose delivery base already carries its render is reported `unchanged` and not
published, and a module whose contract check is refused against a producer
this run publishes later is published right after that producer. Each
promotion pull request is merged once the checks its **base branch requires**
have passed on its head — branch protection and rulesets alike — and nothing
else is waited on: a check the base does not require, failing for reasons of
its own, does not hold the merge. The merge is the CLI's one merge loop, the
one `codefly publish` lands a release through: it merges the exact head the
publish pushed, catches a branch up when a strict base moved past it, joins
the merge queue when the base takes merges only through one, and asks GitHub
whether a merge it could not confirm happened. A merge commit is used when the
repository allows one and neither a linear history nor a ruleset forbids it,
so the signed promotion commit stays on the base. A required check that fails, a merge the repository
refuses (a review it requires) or a wait past `--merge-timeout` (default 30m)
stops the run at that module; the modules after it are not published, and
running the same command again picks up where it stopped (what was delivered
is `unchanged`: a publish delivers an unchanged pair — module manifest and
authority half — as the bytes the base branch carries rather than signing it
again, since a fresh signature alone would be a new promotion). A promotion
that falls behind a base requiring branches to be up to date is not caught up
on GitHub — that would be a head nobody pushed — and the run says to publish
again. Progress is narrated per module, and the run ends with one row
per module: its result (`merged`, `unchanged`, `promoted` for a local
promotion, `failed`, `not reached`), its promotion and the commit the base
carries. `--allow-cell-removal`, `--allow-unresolved-contracts`,
`--skip-workspace-readiness` and `--local` apply to every module's
publication; `--promotion-branch`, `--message`, `--title` and `--body` describe
one module's promotion and are refused with `--all`. Without `--yes` it asks
once before rendering, and again for each promotion that withdraws something
(a module's tree, a cell-file entry, a host binding), when its plan is shown. It does not regenerate
`runnable-bindings`: that file is a reviewed input of the render, and a
readiness refusal names `codefly generate runnable-bindings --env <env>` when it
is out of date.

For a complete module promotion, use the GitOps lifecycle:

```bash
codefly deploy gitops render payments --env production --app-project payments
codefly deploy gitops render --all --env production   # Every composed module, the host first
codefly deploy gitops publish --all --env production  # Render if owed, publish and merge every changed module
codefly deploy gitops plan payments --env production
codefly deploy gitops publish payments --env production

# After review and merge:
codefly deploy gitops observe payments --env production \
  --app-project payments \
  --application payments-api

# Recovery is another reviewed promotion, never a direct cluster mutation:
codefly deploy gitops rollback payments --env production \
  --to-revision <previous-reviewed-commit>
```

`observe` waits, bounded by `--timeout`, for Argo CD to report every selected
application Synced and Healthy at the reviewed revision — which is each
delivered workload rolled out. While an application is still Progressing or
Degraded, Argo CD says nothing of why, so `observe` reads the events of the
delivered workloads' controllers (a Deployment's ReplicaSets, a StatefulSet, a
DaemonSet, a Job) through the cluster the environment declares (`cluster:
kubeconfig` and `context`; kubectl's current context when it declares none)
and prints every `FailedCreate` recorded since the application's sync began
verbatim, once, as it is first seen, naming the workload — an event older
than the sync belongs to a previous rollout (a ReplicaSet the Deployment keeps
in its history) and is not this one's:

```
payments/Deployment/api FailedCreate: Error creating: pods "api-5d9f6c7b8-" is forbidden: ValidatingAdmissionPolicy 'cell-admission' with binding 'cell-admission' denied request: no approved execution matches this pod
```

An admission denial — the cell's policy or a webhook, whose message says it
`denied request` — ends the observation at once with a non-zero exit, because
no retry of the controller creates that pod. Any other `FailedCreate` (a quota
exceeded, a service account the admission cache has not seen yet — forbidden
too, but retried past) is printed and the wait goes on; the timeout then
names the workloads it was still waiting on, with
the health message Argo CD attached, and every refusal seen. A cluster that
cannot be read is reported once and does not end the observation: Argo CD's
health is awaited as before, and the timeout says the events were unreadable.

`render --all` renders every module the workspace composes, the host first,
and derives the environment's cell file once at the end from all of them, so
one command renders one composition and a stale sibling tree is never a reason
to run the render again. A single-module `render` re-derives the cell file
from its own tree, the sibling trees already rendered, and — for a composed
module with no render in the checkout — the entries the file on disk already
had for it, so it moves its own module's approvals and nothing else's. The
cell file is the render's output as much as the tree is: a cell file that
cannot be derived (a sibling render the file cannot read, one left at another
inventory schema, or a module nothing describes) fails the render, naming the
render still owed, as it fails `render --all`; the module's tree stays
written. An image whose inputs did not
change is kept rather than rebuilt, and that decision is taken before any Go
module graph is fetched, so a render of an up-to-date composition fetches
nothing; `--rebuild` builds every image regardless. A service that declares
module identity runs as its own ServiceAccount, and a rendered Job without pod
labels is labelled so the cell file can select it.

The images of one render build several at a time, and each build's own
output is captured rather than streamed (it is replayed if the build fails),
so the render says on stdout what the phase is doing: one line when each
image build starts and one when it finishes (`building 7/40 saas/accounts
recipe=app`, `built 7/40 saas/accounts 42s digest=sha256:…`), the same for
a push (`pushing 1/40 …`, `pushed 1/40 … 12s`), and once the phase is over how
many images it kept because no input changed (`25 images unchanged, kept`).
The index is given when a build actually starts, so the indices reached and
the kept count add up to the total. The log lines each build writes are
unchanged; these are for the person watching.

`render`, `snapshot`, `plan` and `publish` evaluate the workspace readiness
verdict for the target environment **before** they do any expensive work, and
refuse with the `codefly doctor workspace` diagnostics and fix hints when it is
not ready. That check is the one in [`codefly doctor
workspace`](#codefly-doctor-workspace), scoped with `--module` to the module the
verb acts on: a configuration only a sibling module requires does not block this
one. Without it, a missing configuration group surfaced minutes later as `no
configuration found for <group>` from deep inside the builder, after modules had
been resolved and container images built and pushed.

```
☠️ workspace configurations — required workspace configuration "openrouter" is
   neither under configurations/local nor shipped by a composed module
   (required by demo/backend/api)
   fix: add configurations/local/openrouter.env (or openrouter.secret.env
   holding provider references)
☠️ Workspace is NOT ready for environment "local" — fix the items marked ✗ above.
Error: workspace is not ready for environment "local": … — refusing to render
(override with --skip-workspace-readiness)
```

`--skip-workspace-readiness` proceeds anyway. It exists for one situation — an
operator mid-repair who must render a module whose *sibling* is unready — is
never the default, and announces itself in the output when taken. The gate is a
precondition of the delivery verbs only: `observe`, `rollback` and the `remote`
verbs act on an already-reviewed revision and are exactly what an operator
reaches for while the workspace is broken, so they are not gated.

The gate runs after the module is resolved, because resolving it materializes
the workspace's composed pinned modules — which is what the readiness check
itself needs in order to judge configuration at all, and which is free once it
has happened. Everything the failure used to hide behind still comes after.

**In-cluster ports are allocated, never declared.** Each endpoint's in-cluster
port is core's `network.DeployedEndpointPorts`: the conventional endpoint of each
API takes the canonical port (`grpc` 9090, `rest` 8080, `connect` 8081, …) and
every other endpoint a stable port hashed from the name the workspace composes the
module under, the service and the endpoint. A tool outside the CLI reads the
allocation from [`codefly show network --json`](#codefly-show-network) or calls
that function. This is the Service port. A workload's container (pod) port is
the agent's to choose and may differ (a database agent keeps its engine's port
behind the allocated Service port), so the allocation does not replace a
module's declared pod ports.

**Declared container ports are checked against what the agent rendered.** A
service may declare `spec.deployment.endpoint-ports` — endpoint name to the
container port its pods listen on, which a module's own manifests (a
NetworkPolicy, say) are written against. No agent reports its container ports
over the builder protocol, so the render reads them from the tree the agent
wrote: it builds the unit's environment overlay with Kustomize, finds the
Service port entry publishing the endpoint's in-cluster port (the one its agent
was handed), and takes its `targetPort` — resolved through the pods that Service
selects when it names a container port. After every service is rendered and
before anything is installed, the render refuses a declaration that differs
from that port, one naming an endpoint that is not rendered in-cluster in the
environment, and one whose in-cluster port no rendered Service publishes,
listing every violation of the service at once:

```
service shop/api: spec.deployment.endpoint-ports disagrees with the manifests its agent rendered for environment staging:
  authority = 9091, but its pods listen on container port 19043 (the Service publishes port 19043 with targetPort 19043)
```

A go-grpc agent binds a named endpoint on its allocated port, so a declaration
there must be that port; a postgres agent publishes the allocated port and
targets 5432, so `tcp: 5432` passes. A service without a declaration is not
read, and a managed service (no workload) is skipped. The check adds nothing to
the rendered output. `codefly show network --json --rendered` reports the same
container ports to tools outside the CLI.

**Image platforms follow the cell.** The images a render (or a deploy) builds
are built for the architectures the environment's cluster nodes run, and for
nothing else, so every image runs natively on every node and no architecture
the cell does not run is emulated:

```yaml
environments:
  - name: staging
    cluster:
      kind: gke
      architectures: [amd64]   # the node architectures, Go/OCI names
```

A recipe declares every platform it can build; the environment picks which of
them to build, and a platform the cell needs that the recipe cannot build is an
error. A local cluster (`k3d`, `kind`, `minikube`) runs on the machine building
the images, so when it declares no architectures its nodes have the container
engine's (an amd64 CI runner builds amd64, an Apple Silicon laptop arm64). A
remote cluster that declares none, or an environment with no `cluster`, is
refused before anything is built. A pushed `codefly build service` for an
environment with no `cluster` builds a portable artifact instead: every platform
its recipe declares.

**Base images follow the environment's registry mirror.** Every agent's
Dockerfile names its base generically (`FROM debian:trixie-slim`), because an
agent is written once and built into every cell — so that reference resolves
against Docker Hub, anonymously, for every service of every environment. Docker
Hub throttles anonymous reads per IP, and one `429` fails a render. An
environment answers that with `registry.mirrors`: a map from a registry's
canonical host to where **this** environment reads it from instead, imported
from a `codefly/coordinate/v1` contract exactly like `registry.url`.

```yaml
environments:
  - name: staging
    registry:
      url: us-east1-docker.pkg.dev/example/images
      auth: gar
      mirrors:
        docker.io: us-east1-docker.pkg.dev/example/dockerhub   # a remote repository
```

The builder applies it in the two places a build reaches a base image:

- the BuildKit builder the CLI provisions is created with a buildkitd registry
  configuration naming the mirror, so `FROM debian:trixie-slim` pulls through it
  with **no Dockerfile naming a cell's registry**. An environment that declares
  a mirror therefore always builds on the CLI's own container-driver builder,
  whatever the platforms, because the default `docker`-driver builder takes no
  buildkitd configuration at all. A builder's configuration cannot be read back
  out of it, so each distinct mirror set gets a builder of its own
  (`codefly-<digest>`); an environment with no mirrors keeps the shared
  `codefly` builder. A `--builder` the caller supplies is still authoritative
  and is used as given;
- the base-image resolution the [reuse decision](#keeping-an-image-whose-inputs-did-not-change) performs
  reads each manifest from the mirrored reference. A reference with no path
  component is in Docker Hub's `library` namespace, which is where a
  pull-through repository serves it, so `debian:trixie-slim` is read as
  `<mirror>/library/debian:trixie-slim`.

It is a read-side substitution only: nothing is pushed to a mirror, the recipe
is unchanged, and **the image's identity does not change because a mirror served
it** — a mirror serves the same content, so the resolved digest is the same and
it is the digest, never the registry it came from, that the reuse key binds.

A mirror is **not** authenticated by `registry.auth`, which is the push side and
covers `registry.url` alone (wired for `ecr`, `acr` and `ghcr`; `gar` is a
stub). Both halves of a mirrored read use the host's Docker
credential store instead: `docker buildx imagetools inspect` for the resolution,
and the container-driver builder for the pull. So log in to the mirror's
registry on the machine that renders before it renders — for an Artifact
Registry remote repository, `gcloud auth configure-docker us-east1-docker.pkg.dev`
— or use a mirror that serves anonymously.

The key is the registry host as a reference parser normalizes it, which is also
how BuildKit looks a mirror up, so the two never disagree about which registry a
reference names. An unqualified reference and `index.docker.io` both normalize
to `docker.io` and read through a `docker.io` key; `registry-1.docker.io` is
folded by neither the parser nor BuildKit, so it is a registry of its own —
declare a second key under that spelling if a Dockerfile writes it.

`mirror.gcr.io` is a public, anonymous Docker Hub mirror and needs no
infrastructure of your own, so it is the quickest way to see the field work
(`docker.io: mirror.gcr.io`); a per-cell remote repository is what a deployed
environment should use, because it is the one whose quota and availability the
cell owns. Either way the mirror must serve the upstream repository path
unchanged — a pull-through registry does; a repository you push copies into by
hand does not, and would resolve a base to a different digest.

That property is load-bearing, because the mirror is not on every path. A
`--builder` the caller supplies runs with its own buildkitd configuration — the
render warns when an environment declares a mirror and a build lands on one —
and BuildKit treats a mirror as a preference rather than a rule: when the mirror
does not serve a manifest or a blob it falls back to the upstream registry. In
both cases the resolution still read the mirror and bound its digest while the
pull went elsewhere. A mirror serving the upstream content makes that
indistinguishable — the digest is the same either way, which is the whole
premise — but it also means neither the build output nor the reuse key records
*which* registry answered, so a mirror serving something else would be
bound as if it were upstream.

**A cell pulls the environment's own images through a mirror too.** A mirror
declared for the host of `registry.url` itself makes the push and the pull two
registries: the build pushes to `registry.url`, and the rendered manifests (and
so the cell file) name the image under the mirror, with the pushed digest. This
is how one canonical private registry serves every cell: each cell reads it
through a same-cloud pull-through repository with its own workload identity,
and no registry credential is ever placed in a cell.

```yaml
environments:
  - name: staging
    registry:
      url: ghcr.io/example            # pushed to, once, by whoever renders
      auth: ghcr                      # requires a ghcr.io url
      mirrors:
        ghcr.io: us-east1-docker.pkg.dev/example/ghcr    # a remote repository of ghcr.io
      artifacts: us-east1-docker.pkg.dev/example/bundles # frontend bundles
```

Here `ghcr.io/example/<module>/<service>:<version>` is pushed and
`us-east1-docker.pkg.dev/example/ghcr/example/<module>/<service>@sha256:…` is
deployed — the mirror's repository path is the upstream path, with the same
normalization a base image is mirrored with. Every registry read the build makes
(the released-version check, the reuse cache, the check that a kept image still
exists) uses the pushed reference. An image the recipe names under any other
repository is untouched. With no mirror for the `registry.url` host, nothing
changes: the image is pushed and pulled where `registry.url` names it.

`auth: ghcr` logs Docker in to `ghcr.io` with a token from `GITHUB_TOKEN`, else
`GH_TOKEN`, else `gh auth token`, as `GITHUB_ACTOR`, else the `gh` login; the
token reaches `docker login` on stdin and is never logged. An image pushed to
`ghcr.io` is labelled (and, multi-platform, its index annotated)
`org.opencontainers.image.source` with the workspace's GitHub repository, which
is what links a private package to the repository whose access it inherits. The
label is added after the image's identity is computed, so it never causes a
rebuild.

`registry.artifacts` is where frontend bundles are published and read instead
of `registry.url`. Bundles are OCI artifacts rather than images, and a
pull-through repository is not proven to serve them, so an environment whose
`registry.url` is mirrored names a registry its hosts read bundles from
directly. Absent, bundles go to `registry.url` as before.

`render` is a function of the workspace and needs no cluster: by default no
service's manifests are sent to a Kubernetes API. Pass `--validate-cluster` to
also dry-run each rendered service server-side (`kubectl apply --server-side
--dry-run=server`) against the environment's declared `cluster.context` — the
environment must then declare one, and the namespace the manifests bind to must
already exist in that cluster: the rendered Argo Application does not create it
(`CreateNamespace=false`), so when it is missing the dry-run is skipped for that
service with a message naming the namespace and context rather than failing the
render. A cluster that cannot be reached is an error.

The destination namespace is provisioned outside the render, by the cell rather
than by the module: every Application the CLI stamps carries
`CreateNamespace=false`. A *service* unit therefore never ships a `Namespace`
object for the namespace it deploys into — it does not own a namespace its
sibling services share — and render drops one that a service agent still emits,
naming the manifest it dropped so that agent gets fixed. This is what lets a
governed cell work: an AppProject with an empty `clusterResourceWhitelist`
refuses `Namespace`, and the render no longer needs it whitelisted. A `Namespace`
naming anything other than the render's own destination is still a cluster-level
claim and is still held to the selected AppProject's authority. A *solution*
renders into a namespace nothing else shares and keeps owning it.

The workspace declares the destination repository, owned path, and Argo target
branch:

```yaml
gitops:
  repo-url: git@github.com:example/platform-manifests.git
  path: environments
  branch: main
```

Render first writes to a temporary sibling, rejects unsafe or non-promotable
manifests, invokes module agents for transport-neutral topology bundles, and
installs the selected environment resources and exact service graph under the
module's **working render** for that environment,
`.codefly/renders/<env>/modules/<module>`. The installed
`.codefly-render.json` contains the sorted file inventory and aggregate digest.

The working render is scoped to its environment and never written into
`deployments/`. A workspace's `deployments/` tree is what its environments
deliver from — `deployments/modules` for an environment on the default gitops
path, `deployments/environments/<env>/modules` for one that declares its own —
and an Argo application follows it. A render written there would put one
environment's tree on another's delivery path, and two environments rendered in
one checkout would overwrite each other. Rendering `aurora` and then `staging`
leaves `.codefly/renders/aurora/…` and `.codefly/renders/staging/…` side by side;
`publish --env <env>` reads only `.codefly/renders/<env>/modules/<module>`
(refusing with the render command when there is none), and a delivered tree
changes only through publish, which copies the working render into a clone of
the delivery repository at the environment's gitops path. `.codefly/renders`
carries its own `.gitignore`, so a working render cannot be committed.

**Publish delivers a working render only while a render still vouches for
it.** A failed render leaves the previous tree in place, so each render also
writes an outcome file beside the tree, at
`.codefly/renders/<env>/records/<module>.json`, which is never delivered. It
says `rendering` before the render starts, then `rendered`, with the
composition's pins (every `modules:` entry as `source@version`), or `failed`,
with the error. `render --all` marks each module it stopped before reaching as
`failed`. `plan` and `publish` refuse, naming `codefly deploy gitops render
<module> --env <env>`, when that file is missing, says `failed` or `rendering`
(an interrupted render), or when a pin has moved, been added or been removed
since. Behaviour change: a working render left by a CLI older than this check
has no such file, so it is refused once and must be rendered again.

Publish clones the selected GitOps repository, commits and advertises the
immutable service/module snapshot, derives exact AppProject authority from that
snapshot, and adds CLI-owned Applications pinned to its commit and paths. It
then creates the signed publication commit and opens or updates a pull request.
An existing promotion branch is continued only when it contains the base
branch; one the base does not contain (its pull request squash-merged and the
branch kept) is restarted from the base and replaced with a push leased on the
tip the plan reviewed, which the plan prints as the revision it replaces. A
stale branch carrying a change outside the module's path is refused, never
overwritten.
Planning does not advertise the snapshot or mutate the remote. Observe requires an
approved, merged pull request and verifies the publication digest, the
snapshot revision bound into every Application, exact service paths, project
authority, cluster identity, sync, operation, and Healthy status before writing
evidence under `.codefly/gitops/evidence/`.
Publishing requires configured Git commit signing and an authenticated `gh`
session; observation uses the active authenticated `argocd` context. Rollback
refuses a target revision unless a prior Healthy reviewed evidence receipt
links that revision.

**Contract admission.** `.codefly-render.json` records, per unit, the API
contracts it exposes (from the module's `contracts/api/catalog.codefly.json`)
and consumes (from its libraries' generated-client provenance), plus the
module's own package identity when it has a `module.package.codefly.yaml`.
At `plan` and `publish`, every consumed contract is checked against the
exposing module's own `.codefly-render.json` in the same GitOps path: the
module must be deployed there, still expose the endpoint, and its package
version must satisfy the consumer's pinned version or declared semver
constraint, with a matching contract digest (a compatible newer host with a
different digest is reported as drift, not a violation). `plan` prints the
resulting checks as a table; `publish` refuses when any check is a violation.
Pass `--allow-unresolved-contracts` to downgrade a violation caused by the
exposing module not being deployed yet to a skipped check, for bootstrap
ordering — every other violation still blocks publication.

#### Service secrets

When the environment declares `service-secrets`, render projects each service's
`secret-<service>` as an `ExternalSecret` that materializes exactly the keys the
service's manifests reference — no secret value ever enters git. A key resolves
to its remote location in one of three ways:

```yaml
service-secrets:
  secret-store:
    name: cell-secrets
    kind: ClusterSecretStore
  services:
    accounts:
      remote-keys:
        # scalar: the remote key, for a store of bare scalars
        SOME_KEY: some-remote-key
        # key + property: address a field inside a structured remote document
        # (an Azure Key Vault JSON secret, a Vault KV path)
        CODEFLY__…__IDENTITY_CLIENT_SECRET:
          key: meridian-identity
          property: client_secret
        # key + property + secret-store: this one key is read through a store of
        # its own (a cell keeps its identity provider's secrets apart); the
        # service's other keys keep the service's store. Rendered as the
        # ExternalSecret data item's sourceRef.storeRef, so one ExternalSecret
        # still owns the service's Secret.
        CODEFLY__…__IDENTITY_CLIENT_ID:
          key: idkit-app
          property: client_id
          secret-store:
            name: platform-identity
            kind: ClusterSecretStore
      # defaults template: applies to every key not listed above; "{service}"
      # and "{key}" are substituted
      defaults:
        key: meridian-{service}
        property: "{key}"
```

A key with no matching `remote-keys` entry and no `defaults` falls back to the
`<service>/<key>` store path. The rendered `ExternalSecret` is the single
source; the store is seeded from it with `codefly deploy secrets`, never by hand,
and nobody hand-authors ExternalSecrets.

#### `codefly deploy secrets` — seed the store from the render

```bash
codefly deploy secrets --env staging --dry-run --metadata-only  # which keys exist; reads no value
codefly deploy secrets --env staging --dry-run                  # full plan; reads the store in memory
codefly deploy secrets --env staging                            # write it (confirms; --yes to skip)
codefly deploy secrets --env staging --module runtime --dry-run  # one module's keys only
codefly deploy secrets --env staging --rotate tracing/evidence/clickhouse:CLICKHOUSE_PASSWORD  # rotate a generated key
```

It reads every `ExternalSecret` the render projected for `--env` into its
working render, `.codefly/renders/<env>/modules` (refusing one edited after the render), resolves the store
behind the `SecretStore`/`ClusterSecretStore` it names from the environment's
cluster (today: `gcpsm`, written through the operator's own `gcloud` login), and
resolves every remote property to a source, never printing a value:

| action | source |
| --- | --- |
| `keep` | the store already holds it; nothing stored is rotated unless `--rotate` names it |
| `propagate` | a configuration value (`CODEFLY__WORKSPACE_SECRET_CONFIGURATION__…`, `CODEFLY__SERVICE_SECRET_CONFIGURATION__…`) is one value however many services read it, so it is copied from the remote key that holds it |
| `configured` | the environment's own `configurations/<profile>/<group>.secret.env` holds the value — the file `codefly config set` writes — and the plan seeds the store from it, naming the file as its source |
| `generate` | declared random by `service-secrets.generate` (below) |
| `require` | nothing produces it: the operator supplies it — an external credential, or a value its producing agent derives |
| `rotate` | `--rotate` names its generated key, or its stored value is derived from one that is ([below](#rotating-a-generated-key)) |

**`configured`: the environment's own files are a source.** `codefly config set
<group> KEY=VALUE --env <env>` writes
`<scope>/configurations/<profile>/<group>.secret.env` (0600, in a 0700
directory, refused when git would track it, never printed), and that is the file
a local run reads. `deploy secrets` now reads it too, so the whole operator path
for an external credential is:

```bash
codefly config set identity OAUTH_CLIENT_SECRET=$SECRET --env staging
codefly deploy gitops render --env staging
codefly deploy secrets --env staging
```

with nothing typed into a store's console or `gcloud`. Both scopes are read —
the workspace's own `configurations/<profile>/` under the workspace carrier and
each service's under that service's — and each value is indexed by the secret
key core encodes for it, which is the same `secretKey` the render recorded, so a
key reaches its value whichever way the group or key was spelled.

Four rules bound it:

- **A stored value still wins and is never rotated** (bar an explicit
  `--rotate`, which refuses a configured key). A property the store already
  holds is `keep`, file or no file.
- **A stored value that differs from the configured one is refused**, like two
  remote keys disagreeing: keeping it would leave the deployed workload on one
  value and every local run on the other, reported as `keep`. Change the
  configuration to match what is stored, or remove the stored property so the
  plan seeds it from the file.
- **An empty value supplies nothing.** A tracked placeholder file — the
  committed shape that declares which keys an environment needs and holds none
  of them — keeps contributing keys and no values, so its properties stay
  `require`.
- **Only `<group>.secret.env` is read.** A reference-only manifest
  (`<group>.secret.ref.env`) holds `op://…` references resolved against a
  backend; writing one to the store would store the reference, not the value. A
  value an environment reaches only through a later profile of a
  `configuration-profiles` chain, or through a profile derivation
  (`derives-from`), is likewise not a source yet and its property stays
  `require`.

A configured value is preferred to a declared generator: a generator mints what
nothing supplies, the same reason a stored value is kept rather than
regenerated, so a key that is both configured and declared random is seeded from
the file. `--dry-run` names the file each value would come from, and no value is
printed on any stream. `TestAConfiguredPropertyIsSeededFromTheEnvironmentsOwnFile`,
`TestAStoredValueDifferingFromTheConfiguredOneRefuses`,
`TestATrackedEmptyPlaceholderSuppliesNoValue` and
`TestReadConfiguredIndexesBothScopesOfTheWorkspace` (`pkg/deploysecrets`) pin
each of those.

**Each property is resolved by the secret key read out of it, not by the
property's name.** An `ExternalSecret` entry has both: `remoteRef.property` is
where the value is filed in the store, and `secretKey` is the
`CODEFLY__…` name core gives the configuration value — what the value *is*. They
are the same string only when an environment files a key under its own name; one
that maps keys to its store's own property names
(`service-secrets.services.<svc>.remote-keys` with `property: postgres_user`)
makes them differ for every key it maps. Every source above is named by the key —
one configuration value shared across remote keys, a `service-secrets.generate`
declaration — so resolving by the property matched none of them there, and each
of those values reported as `require`: a secret to type by hand for something the
CLI derives itself. The plan reports both names,
and `Must be supplied` lists `remote-key#property (key)`.

A property the render recorded no `secretKey` for is refused rather than read as
its own key: nothing could say what that value is, so it would fall to `require`
whatever it actually was. A property read as two keys that
`service-secrets.generate` declares differently is refused too — whichever won
would be an accident of ordering.

Properties connected through configuration-key aliases resolve as one value,
including properties in the same remote document. Every existing holder must
agree.

An existing empty required property is an error: it never authorizes generating
a replacement. Missing externally supplied
values fail apply even when there is nothing to write. `--dry-run` still reports
requirements without writing, and `--allow-missing` permits only the remaining
valid writes. Neither flag authorizes invalid stored values or conflicting
sources. See [deployment secret safety](deployment-secret-safety.md) for migration,
output handling, and the limits of validation.

Apply writes the remote keys in the render's order, refuses while any property
is `require` (`--allow-missing` writes the rest), and refuses a `--metadata-only`
plan, which never saw what existing keys hold. Two keys holding one
configuration value with different values are refused rather than reconciled,
whether or not a third key needs it propagated.

A managed service's remote keys (the environment's `managed-services.<svc>.secret-references`)
are planned like any other: its projection is its bundle's base rather than an
environment overlay, and both are read.

`--module <m>[,<m>]` limits the plan to the remote keys the named modules'
services read. Every other remote key is still read, so a scoped key keeps
agreeing with what the store already holds, but nothing outside the scope is
planned or written.

Which configuration keys are random is declared by the environment:

```yaml
service-secrets:
  generate:
    - scope: workspace            # a workspace configuration group
      configuration: internal-auth
      keys: [CODEFLY_INTERNAL_TOKEN, CODEFLY_API_TOKEN]
    - scope: service              # a service configuration, of every service
      configuration: postgres     # or of the `services` listed
      keys: [POSTGRES_PASSWORD, POSTGRES_READ_ONLY_PASSWORD, POSTGRES_READ_WRITE_PASSWORD]
    - scope: service
      configuration: postgres
      services: [runtime/store]
      keys: [POSTGRES_USER]
      format: identifier          # hex (default), base64, identifier; `bytes` sizes it
    - scope: service
      configuration: signing
      services: [witness/log]
      keys: [SIGNING_KEY]
      format: ed25519-pkcs8       # an Ed25519 private key, base64 PKCS#8 DER; no `bytes`
```

`ed25519-pkcs8` mints a private key rather than random bytes. Like every
generated value it is written only where no remote key holds it, so a key a
service already signs with is never replaced by a second run. It is one
workload's key: a plan in which more than one service reads it is refused, and
the remedy is to remove the extra reader, never to re-mint the key.

#### Rotating a generated key

`--rotate` replaces a stored value. It is explicit and narrow:

```bash
codefly deploy secrets --env aurora --rotate tracing/evidence/clickhouse:CLICKHOUSE_PASSWORD --dry-run
codefly deploy secrets --env aurora --rotate tracing/evidence/clickhouse:CLICKHOUSE_PASSWORD
```

The selector is spelled like the `service-secrets.generate` entry that declares
the key — `<module>/<service>/<configuration>:<KEY>`, `<configuration>:<KEY>`
for a workspace configuration — or is the `CODEFLY__…_SECRET_CONFIGURATION__…`
key itself; it is repeatable. Only a key `service-secrets.generate` declares is
rotated. Each of these is refused with its reason: a supplied key (`require`); a
configured one (change the file instead); an `ed25519-pkcs8` signing key (its
public half is registered elsewhere); an `identifier` key (a new user or
database name in the store renames nothing on the server); and a key no rendered
ExternalSecret reads.

The new value is minted as the generator would mint it and written to **every**
remote key holding the old one; a holder outside `--module` is refused rather
than left behind. Then every **derived** value moves in the same apply. What is
derived is read from the store, not guessed from a name: every stored property
of the store is examined, and one that parses as a URL whose **decoded** userinfo
password is the old value — the connection an agent exports without a template,
stored by hand because the plan reported it `require` — has that password
replaced in its userinfo and every other byte kept. Any other stored value
holding the old one, raw or percent-encoded, is refused, naming
`remote-key#property`, because codefly cannot recompute it and a stale derived
value is the failure rotation must not leave. A connection its producer declares
as a template (below) is not stored at all: External Secrets re-assembles it from
the rotated primitive on its next sync. A configuration read through more than
one store is refused: a plan sees one store. **What is not seen:** a copy of the
value in another store, or one that no rendered ExternalSecret reads (a value
outside codefly's render), is not examined; find those before rotating.

`--dry-run` shows `rotate` rows by property name, no value; with
`--metadata-only` it shows the rotated key's rows only, since derived values are
found by reading the store. Each write adds a **new version** (nothing is
destroyed) and the result lists each remote key, the properties it set and the
version the store assigned. Before each write the key's newest version is
compared with the one the plan read, and a key that moved is refused by name
(the store has no conditional write, so this narrows the race; it does not close
it). A rotation failing part-way writes the previous document of every key it
wrote back as a new version — including the failing key when its write landed
anyway, and never a key someone else wrote since — on a context of its own, so
the source and its derived values still agree and the same command can be run
again. If a restore fails too, the error names the keys that may still hold the
rotated document. After success a plain `deploy secrets` re-run writes nothing;
running `--rotate` again rotates again.

**The CLI changes the store only — not the server's credential.** Whether a new
value in the store changes the credential the server accepts is the producing
agent's behaviour, and the CLI cannot tell which an agent does:

- An agent that **re-applies the credential from its environment on every
  start** follows a restart. The ClickHouse agent is one: its entrypoint
  rewrites `users.d` from `CLICKHOUSE_USER`/`CLICKHOUSE_PASSWORD` on every start
  (service-clickhouse `main.go`).
- An agent whose image applies it **only when the data directory is first
  created** (the official Postgres image, for one) does not: after a restart the
  store and every consumer URL carry the new password while the database user
  keeps the old one. Change the credential on the server yourself (for Postgres,
  `ALTER ROLE … PASSWORD …` with the new value) before restarting consumers, or
  do not rotate that key here.

Then, in order:

1. force-sync the affected ExternalSecrets (`kubectl annotate externalsecret <name> force-sync=$(date +%s) --overwrite`, or wait for their refresh interval);
2. restart (or re-credential, above) the server that reads the rotated value;
3. restart its consumers, which read the derived connection.

**Undo.** Every earlier version is kept. To go back, make each written key's
previous version current again by adding it as a new version, without printing
it — `gcloud secrets versions access <previous> --secret <key> --project <project> | gcloud secrets versions add <key> --project <project> --data-file=-`
for each key the result listed — then repeat the three steps above.

A key its producer declares as a template (core's `ConfigurationValue.template`
— a Postgres agent's `READ_WRITE_CONNECTION`, say: role, address and database
around a reference to its read-write password) is never read from the store.
The consumer's ExternalSecret reads the producer's referenced keys from the
**producer's** remote location — where the producer's own ExternalSecret reads
them — and assembles the value in the cluster with a `target.template`
(`engineVersion: v2`, `mergePolicy: Replace`). The store holds only the
primitives. An environment `template` may not also assemble such a key.

The producer's location is whichever surface the producer itself resolves
through: a managed service's keys come from its `secret-references`
(`remote-key`/`property`), a regular service's from `service-secrets` under the
producer's own scope. A producer resolving through a different `secret-store`
than the consumer is refused — one ExternalSecret reads through one store. A
template may only reference keys the producer's own deployment reads as
secrets; a reference to one of its plain values is refused at render.

`mergePolicy: Replace` is what keeps the primitives out of the consumer's
Secret. They are still listed under `data`, because the template has to read
them, but an ExternalSecret under `Merge` emits everything it fetches — which
would put the producer's raw password in `secret-<consumer>` beside the value
it assembles. Under `Replace` the template is the whole Secret, so every key
the consumer references gets an entry: its assembly, the environment's
expression, or a `{{ .KEY }}` pass-through.

Locally there is no reachable Git host for Argo to fetch from, so the CLI owns a
reproducible read-only fetch remote on the private k3d network:

```bash
codefly deploy gitops remote plan payments --env local
codefly deploy gitops remote up payments --env local
codefly deploy gitops remote status --env local
codefly deploy gitops remote down --env local
```

It serves an exact reviewed revision from a read-only mirror over TLS, binds any
host verification port to IPv4 loopback only, pins its image by digest, stamps
exact ownership labels, and refuses teardown when ownership or network identity
drifts. See [gitops-fetch-remote.md](gitops-fetch-remote.md) for the developer
and recovery workflow. `codefly doctor` audits any remote it finds.

No test starts a cluster: the remote, the render and the publication are
proven in-process (`go test ./pkg/gitops`), and a delivery reconciling on a
cluster is validated by `codefly run cluster` and a hosted dev cell, never by a
test.

### `codefly deploy dev <module>/<service>` — the dev escape hatch

> **Dev escape hatch, not a release path.** After it runs, the environment runs
> code that no module release and no full render describes, until the next full
> `codefly deploy gitops render` of that module.

Push ONE service's current code — uncommitted or unreleased — into a hosted
environment that a full render has already produced, in about the time one
image build takes, without tagging a module or re-rendering everything. Run it
from the deployment workspace the render writes into:

```bash
codefly deploy dev payments/api --env staging --path ../payments/services/api
codefly deploy dev payments/api --env staging            # uses the service override
codefly deploy gitops publish payments --env staging     # deliver it
```

1. **Source.** `--path <dir>` if given; else the machine-local service override
   (`codefly override service <module>/<service>`, i.e.
   `resolve.<module>.services.<service>` in `codefly.local.yaml`); else it refuses
   with "nothing to deploy". A `--path` passes the same contract check an
   override does (same name, agent and endpoints).
2. **Build.** The service is built and pushed through exactly the path
   `deploy gitops render` takes for it: the environment's `registry` (and its
   login), the snapshot flow driving the service agent's Build and Deploy with
   push, and the same `@sha256:` digest capture. `DOCKER_HOST` is honoured the
   way every build honours it.
3. **Patch.** Only that service's digest pin changes, inside its own rendered
   unit (`.codefly/renders/<env>/modules/<module>/services/<service>/`); every other byte of
   the tree is left as the render wrote it, and the render inventory is
   re-derived so the tree still matches it. It refuses when the module was never
   rendered, was rendered for another environment (or another `--app-project`,
   when given), was edited since its render, or does not pin the image the build
   produced — in every case: run the full render first. The delivery overlay
   (`module-manifests/`) is publish's, not the render's: publish settles and
   signs the manifest there and adds its delivery Job after the render, so that
   directory is compared on neither side and carried into the re-derived
   inventory as found; "edited since its render" means a file the render owns.

   When the environment declares a `host:` block, the environment's cell file
   (`<gitops path>/cells/<environment>/cell.yaml`) is re-derived from the
   environment's working renders exactly as a render derives it, written, and is
   among the changed files. A cell admits only the builds its cell file names,
   so a re-pin the file did not carry would be refused at admission and never
   run. The file is held to the one publish holds it to: the cell file on the
   environment's **delivery base branch** (`gitops.branch` of its delivery
   repository), read afresh from that repository, never the workspace's own
   `HEAD`, which a publication does not move. It may move nothing but the
   service's own image digests and the `source` revision against that file (an
   environment that declares no delivery repository is held to the file on
   disk). Anything else — a sibling module rendered and not published, an
   environment change not yet delivered, a sibling tree at another inventory
   schema — would be approved by the dev deployment's publication, so it is
   refused, naming each namespace that moved, before the image is built:
   publish those changes (after `codefly deploy gitops render --all --env
   <env>` if the renders are stale) and let the promotion land, then deploy
   again. That includes an earlier dev deployment of another service not yet
   delivered. After the build, only digests of the repositories it produced may
   move. With no cell file on the delivery base branch there is no approval to
   replace, and it refuses the same way.
4. **Record.** `.codefly-render.json` gains a `dev` entry for the service:
   source origin and path, the source's git commit and whether it was dirty, the
   image and digest, and the time. `codefly doctor workspace` reports each one as
   a `gitops_dev_deployment_active` warning.
5. **Deliver.** Nothing is committed: the working render is gitignored, and a
   delivered tree changes only through publish. The exact command is printed —
   `codefly deploy gitops publish <module> --env <env> --message "dev:
   <module>/<service> from <path>@<sha>[-dirty]"` — and the publish carries the
   re-pinned tree and the cell file together, signed and settled like any
   render. Argo CD then syncs the new digest.

**Leaving dev mode** is a full render: `codefly deploy gitops render <module>
--env <env>` re-derives every image from the workspace, drops the `dev` entries
and says which dev deployments it cleared.

### `codefly deploy solution [name]`

Drive a `codefly:solution` executor: package a solution source into an OCI
artifact and render its manifests into the owned gitops tree, in the solution's
own namespace.

```bash
codefly deploy solution beacon --env production \
  --agent codefly.dev:solution-generic:0.0.1 \
  --source ./solutions/beacon --reference ghcr.io/example/beacon:0.0.1
```

No `codefly:solution` executor is published today, so this command cannot
obtain one for any `--agent`, and it says so: when the executor cannot be
resolved or loaded it fails naming the step and the cause, and points at the
render path a composed solution actually takes. A solution composed into a
workspace by `source` + `version` is a module — its services run on service
agents — and renders like one:

```bash
codefly deploy gitops render beacon --env production
```

### `codefly deploy init`

Initialize deployment configuration for a service.

---

## Management

### `codefly add`

Add resources to the workspace.

```bash
codefly add module backend                                     # Add a module
codefly add module saas --agent=starterkit                   # Scaffold and pin a module template
codefly add module host --source=../saas-host/modules/host     # Compose an out-of-repo module (location → codefly.local.yaml)
codefly add module documents --worktree=northwind/module-document-store@main  # Compose by identity; the resolver finds your local worktree
codefly add service api --agent=go-grpc                        # Add a service with an agent
codefly add dependency api --dependency=backend/db             # Add a service dependency (module/service, or a service of the same module)
codefly add library utils                                      # Add a library
codefly add library-dependency utils --service=api --module=backend  # Add a library dependency
codefly add job db-migration --agent=go-grpc                   # Add a job
codefly add application web                                    # Add an application
codefly add application-dependency web --dependency=backend    # Add an application dependency
```

`add module`, `add library`, `add library-dependency` and `add dependency` ask for
confirmation, and `add dependency` without `--dependency` offers a list to choose
from. Both need a terminal. Without one (CI, a script, an MCP client), pass
`--yes`, and name the dependency: `codefly add dependency api --dependency=backend/db --yes`.
A named dependency is checked before anything is written: the service must exist,
cannot be the service itself, and a service of another module must be exported by
that module's interface.

#### Product-Owned Selections and Approval

`codefly composition` selects nested released components, inspects differences and
stages exact selected executors. See [the complete command contract](composition-selections.md)
for required configuration identity flags and deployment guards.

`composition stage-build` stages Core-selected source builds using
`--build-requests` plus `--render-requests`, an explicit staging parent and
sandbox/principal choices. Build and render configuration share one identity.
It produces verified local build evidence, not a published artifact, signed
derived output or qualification. Keep both request files for subsequent commands.

`composition acquire` supports HTTPS and digest-addressed OCI objects using the
configured Docker registry credentials over TLS. It does not recursively acquire
layers or dependency source. `composition publish-build BUILD.json INPUTS.json
SIGNERS.json --expected-selection DIGEST --expected-build DIGEST --repository REGISTRY/REPOSITORY --output
ABSOLUTE_INPUTS.json` separately publishes verified build outputs by digest and
signs Core derived statements with the package owner's configured build authority.
It re-reads remote bytes, retains them with a digest-named OCI manifest reference,
and preserves existing output records. The output file can be passed directly to
`stage-render`; publication is not qualification or deployment. Registry policy
must preserve the retention roots against explicit deletion/expiration.

`codefly composition --workspace . inspect-local-target local` reads the explicit
local k3d environment's live target binding without applying resources. It needs
no selection/configuration flags. `--expected-identity DIGEST` rechecks an
independently retained binding and rejects namespace recreation or other identity
drift. The binding contains cluster routing/CA identity and actual namespace UIDs,
not credentials. A successful read is not qualification, fencing or deploy authority.

`configure-approval-authority CONFIG.json` explicitly installs a product-scoped
host policy/key/audience/target binding outside the workspace; replacing it needs
`--expected-digest` from `inspect-approval-authority`. This is trusted-local
administration, not a candidate or remote caller's policy choice.

After reviewing a Core admission record, `approve-admission` signs it only after
fresh admission under installed host policy:

```sh
codefly composition approve-admission inputs.json admission.json "$APPROVAL_FILE" \
  --expected-identity "$ADMISSION_ID" --expected-authority "$AUTHORITY_DIGEST" \
  --signing-key "$APPROVER_KEY_FILE" \
  --expires "$APPROVAL_EXPIRY" --render-requests requests.json --identity-key identity.key
codefly composition check-approval inputs.json "$APPROVAL_FILE" \
  --render-requests requests.json --identity-key identity.key
```

These commands neither execute qualification tests nor consume authorization for
deployment. Existing effect guards remain; approval is not observed running state.
`inspect-approval-use ID` reads a protected historical consumption record by the
`useIdentity` returned during approval inspection. A record establishes only
single-use consumption on this host, not deployment or health. There is no CLI
reserve/reset/retry command; the effect-owner consumption API is not yet wired
into a deployment adapter.

#### Module composition

`add module --source <path>` and `add module --worktree <owner/repo>@<ref>`
compose an out-of-repo module — the composition mode for multi-repo solutions
(a solution repo booting the host and runtime modules it does not own).

Composition splits **identity** (what to compose, portable) from **location**
(where it lives on this machine):

- The machine-specific location goes into a gitignored `codefly.local.yaml`
  overlay — a `resolve:` directive per module (`path:` for `--source`,
  `worktree: <owner/repo>@<ref>` for `--worktree`). It never lands in committed
  config, so a local source choice keeps `git status` clean.
- **`path:` and `worktree:` point at different things.** `path:` resolves to
  the module directory itself and does **not** join the composition's
  `module:` subpath, while `worktree:` resolves to the checkout and then joins
  it. So a module composed as `module: modules/host` takes
  `path: ../saas-host/modules/host` but
  `worktree: codefly-dev/saas-host@main`. Pointing `path:` at the repository
  root resolves to a directory with no module manifest, and the failure reads
  as an unresolved reference rather than a wrong path. (Core's
  `module_resolver.go`: the `path` case returns `overlayDir(directive.Path)`
  with no join; the `worktree` case joins `ref.Module` when it is set.)
- When the module is not yet composed, a portable identity (`source` +
  `version`, never a path) is added to `workspace.codefly.yaml`. `--source`
  derives the identity from the directory's `origin` remote when it is a git
  checkout.

At boot the [resolver](#codefly-run-solution) walks the precedence overlay
`path` → overlay `worktree` → overlay `pinned` → committed `path` → committed
identity, so the same committed config resolves on every worktree and in CI.
`codefly doctor workspace` flags an unresolved reference with the
`module_reference_unresolved` diagnostic.

To move a *single service* of a composed module rather than the whole module,
see [Overriding one service of a composed module](#overriding-one-service-of-a-composed-module).

A composition that **vendors** its sources — a git submodule per module, which
is how it gets a reviewable, reproducible pin — states both on one entry:
`source` + `version` records which module this is, and `path` points it at the
checkout already in the tree. No overlay is involved, so the same committed
config resolves for everyone.

**This route is unverified.** A committed `path` wins over `source`, so the
module resolves as a local checkout: nothing pulls the signed artifact, nothing
checks a signature or digest against `module-trust`, and the `version` beside it
is dropped rather than enforced against what the submodule is parked on. It
resolves even in a workspace with no `module-trust` block, where a bare
`source` + `version` reference would be refused. Use it when the submodule
pointer is what your review actually gates on; see #731.

```yaml
modules:
    - name: saas
      source: northwind/meridian
      version: "0.0.62"
      path: platform/meridian/modules/saas
```

A composition that vendors its sources — a submodule per producer repository —
can state the pin and the checkout satisfying it on the same committed entry,
with no `codefly.local.yaml` in play:

```yaml
modules:
    - name: saas
      source: northwind/meridian
      version: "0.0.62"
      path: platform/meridian/modules/saas
```

The resolver prefers the `path` and drops the `version` with it, so a submodule
parked past the tag the entry names runs as if it were that tag. `codefly
doctor workspace` compares the two and reports the divergence with the
`module_checkout_version_drift` diagnostic: it names the pin and what `git
describe --tags` says the checkout actually is.

The same comparison covers a pin satisfied by a machine-local checkout — a
committed `source` + `version` with the location in a `resolve.<name>.path`
overlay entry rather than a committed `path:`. Doctor asks the resolver where
each pin lands rather than re-deriving the precedence, so both spellings of
"this pin is satisfied by this checkout" are checked. Two resolutions are
deliberately excluded: a path a [resolution receipt](#resolution-receipts)
names is a materialization the CLI wrote, reported by `module_resolution_stale`
instead; and a `worktree:` directive names its own git ref, which — not the
pin's version — is what the user asked to run. It is a warning, not a failure
— vendoring a checkout deliberately ahead of its tag is normal while developing
the module, and only a problem unnoticed. Only a checkout that is its own
repository is compared (a `path:` inside the workspace's own working tree is
described by the workspace's tags), and a checkout with no reachable version
tag — a shallow CI submodule clone — is left alone rather than reported as a
version nothing established.

#### Pin currency

Coherent is not current: a composition whose pins fit together can still pin a
producer's commit from last week. `codefly doctor workspace` compares every
pin — each pinned module, each imported workspace, including the modules an
imported workspace pins — with its source's default branch and releases (one
`git ls-remote` per source, all at once; measuring a distance reads a
commit-only history kept under `CODEFLY_HOME/currency`):

- a **commit** pin is current at the tip of the default branch; behind, it
  reports `saas pins codefly-dev/module-starterkit at commit 49d5158e: 4
  commits behind main (188b1fb2)`, or "not in the history of main" for a commit
  no branch reaches (an unmerged PR head);
- a **tag** pin is current when it is the newest release; a range when it
  reaches the newest release.

A stale pin (`pin_stale`) is a warning locally and a failure under
`--require-current-pins` — and always in the readiness gate of `deploy gitops
render`, which refuses to render pins that are behind. Pins that could not be
compared because a source was unreadable are reported as
`pin_currency_unverified`: a warning locally, a failure in a render, never a
pass. There is no offline mode for a render: its only escape is
`--skip-workspace-readiness`, which skips the **refusal** and not the
evaluation — the verdict is still produced and printed, and the verb proceeds
naming that the next delivery verb will refuse until it is fixed. So the override
does not make a render offline: it still spends the currency timeout before
proceeding.

**The render's judgement is the one its publication is held to.** A render
records, beside its working render (`.codefly/renders/<env>/records/<module>.json`,
`pinCurrency`), what the gate judged of the composition's pins: every pin
current or held, or — only under `--skip-workspace-readiness` — the pins it
found behind. `plan` and `publish` of that render do not compare the pins with
their sources again: a render takes minutes, other merges move a pinned
source's main meanwhile, and judging again refused, as `N commits behind
main`, exactly the commits the render was right to ship (on 2026-11-13 a Aurora
round was only published by writing `pin-holds` at what it had rendered). What
the check is for still holds: a publication refuses a render whose pins moved
at all since it rendered (it is of another composition), so what is delivered
is always what was judged; and it refuses a render that recorded pins behind,
naming them, unless it is given `--skip-workspace-readiness` too. A judgement
that relied on a `pin-holds` entry stands only as long as that hold would: past
the earliest such `until:` date, publish judges the pins again. A render that
recorded no judgement — one an older CLI made — has its pins judged at publish,
as before.
The check reads the network (bounded at 10 s, 25 s for a render); a first run
fetches each stale source's history once.

A pin may be behind on purpose. State it in `workspace.codefly.yaml` of the
composition being checked, which may hold any module of the graph:

```yaml
pin-holds:
    - name: runtime                  # a module, or an imported workspace
      pin: b1760e6a6f8d41615cd03bc8df54e0c3f6dcf93b   # the exact value held
      reason: page commands change staging; moved after Aurora QA
      until: 2026-11-20              # a hold ends
```

A held pin (`pin_held`) is still reported with its reason, on every run and
in a render. A hold names the exact pin, so moving the pin ends it; it ends on
its `until` date; one without a reason or a date, or naming nothing in the
composition, fails (`pin_hold_invalid`); one that holds nothing is reported.

A workspace that imports another also **inherits** the holds that workspace
declares on its own pins, read from the manifest at the imported revision. A
product that imports a platform and restates none of its modules therefore
reaches the platform's verdict on them without repeating its holds: the pin is
`pin_held`, the message says `HELD until <date> by imported workspace <name>`,
the `--json` check carries `inherited_from: <name>`, and the summary counts it
(`2 held (2 by an imported workspace)`). An inherited hold covers exactly the
pin its workspace declares, at the value it names, and ends on the date its
owner wrote — after which the pin is `pin_stale` and the message names the hold
that ended. When the checked workspace states its own hold on the same pin,
its own declaration is the one applied, and the message says so and names the
imported one it was applied over; such a check carries no `inherited_from`.

The same run lists every module that runs from a checkout instead of its pin
(`checkout_override_active`) with the checkout's commit and its distance from
the source's default branch, and compares the running `codefly` with the
newest release (`cli_stale`) using the `codefly self update` check.

Only the two tag namespaces a module package is published under are consulted:
`v<version>` and `module-package/v<version>`. A vendored monorepo routinely
carries per-component and nightly tags as well, and `git describe` does not
prefer a version tag among tags on one commit — unrestricted, it would report a
checkout sitting exactly on its pin as drifted. A producer tagging outside both
conventions is therefore not checked rather than checked against the wrong tag.

A `pinned` (committed `source` + `version`) reference resolves through the
producer's verified module package rather than a git clone: `run` fetches the
signed release from GitHub, verifies its signature and artifact digest against
the workspace's `module-trust` policy, and extracts it into
`.codefly/cache/modules/<digest>/` — a moved or unsigned tag is rejected, not
silently trusted. Declare which repositories and signers are trusted in
`workspace.codefly.yaml`:

```yaml
module-trust:
  repositories:
    codefly/starterkit: https://github.com/codefly-dev/module-starterkit
  signers:
    codefly/starterkit:
      <signature identity written into provenance.json>: <base64 ed25519 public key>
```

Signing authority is package-scoped. A key authorized for one package cannot
authorize another package's release, even when signer names match. Flat signer
maps are rejected; migrate each key under only the package IDs its owner authorizes.

A repository is looked up by its `source`; when `module-trust.repositories`
maps more than one package ID to the same repository, add `package: <id>` to
that module's entry in `workspace.codefly.yaml` to disambiguate.

When one GitHub release carries several signed root packages, give each
package a distinct filename prefix under the same `module-trust` block.
For example, add this mapping alongside `repositories` and `signers`.

```yaml
asset-prefixes:
  codefly/billing: billing
  codefly/ledger: entries
```

For `codefly/billing`, publish `billing-module.tar`, `billing-provenance.json` and
`billing-provenance.sig`. Product selections also read
`billing-module.package.codefly.yaml`. Use `entries-` for the second set.
Keep the original filenames inside each archive. Each package needs its
own matching provenance and a trusted signer. Prefixes start with a letter
or digit and may contain ASCII letters, digits, underscores and hyphens.
They must be unique within a repository, ignoring case. Omit a package's
prefix to keep its existing filenames. A configured prefix always requires
the named assets, including when resolving a version range.

A workspace with no `module-trust` block cannot verify a pinned module at all,
so `run` errors for every `source@version` reference instead of falling back
to an unverified clone; `codefly doctor workspace` flags this ahead of time
with the `module_trust_missing` diagnostic. The escape hatch is per module:
`resolve.<name>.git: true` in `codefly.local.yaml` keeps that one module on
the unverified git clone (`run` prints `unverified git clone for <name>` once
per run when it does). An overlay entry selects exactly one of
`path`/`worktree`/`pinned`/`git`, so `run` replaces that entry with the
clone's `path:` once it materializes the module, and says so when it does.
Setting `resolve.<name>.pinned: true` revokes the opt-out and returns the
module to verified resolution.

##### Pinning at a commit (validation)

A module's `version:` may be a full commit SHA — exactly 40 lowercase hex
characters — instead of a tag. This is how a validation environment composes
modules before any tag exists: the cell is built at commits, and the tag is cut
once the cell is green. The pin resolves by cloning `source` at exactly that
commit, lands in the cache beside the tagged checkouts as
`<owner>/<repo>/<sha>/`, and is recorded with mode `commit` in the
[receipt](#resolution-receipts), with the commit in its `commit` field. No `v`
prefix is applied, no tag lookup is made, and the moved-branch check holds by
construction — a commit's name is the hash of its content — so what `run`
verifies instead is that the checkout's HEAD is the pinned commit. The clone
asks the server for that one object shallowly first and falls back to a full
fetch when the server refuses a request for an unadvertised object. Nothing
about a commit pin is signature- or digest-checked, and no `module-trust`
entry can make it so: **a commit pin is for validation; a release still needs
a tag.** It needs no `git: true` or `module-resolution` entry — the pin itself
says it, and `run` prints `commit pin for <name>: cloned at <sha>, unverified`
when it materializes one, while `codefly doctor workspace` reports it as
`module_unverified` with the tag as the remediation. A short SHA or a branch
name is not a commit pin and keeps failing as a tag that does not exist.

Two readers hold the line between validation and release. The render records
the pin in its inventory — `pin: {source, version, mode: tag|commit, commit}`,
absent for a module composed from the workspace's own tree — and judges
nothing: whether a commit-pinned delivery may land is the cell's call, by its
class, and that record is what its loader refuses on. `codefly publish` refuses
at pre-flight, before any version is bumped, anything is signed or a tag
reaches origin, a repository whose committed workspace pins any module or
workspace at a commit: `module <name> is pinned at commit <sha>: a commit pin
is for validation; release from a tag`.

##### Committed git resolution

The overlay is machine-local, so it cannot answer the case where a module has
no signed package *for anyone*: every checkout of the workspace would need the
same opt-out written by hand, which is the per-machine step committed identity
exists to remove. A top-level `module-resolution` block declares it instead,
keyed by module name:

```yaml
module-resolution:
    saas: git

modules:
    - name: saas
      source: codefly-dev/module-starterkit
      version: "0.0.68"
```

`git` — the only value the key takes today — means: resolve that module's
`source` at its `version` by cloning its git tag, **unverified by declaration**.
Nothing is signature- or digest-checked; the workspace is stating in committed,
reviewable config that it accepts that for this module, rather than each
developer accepting it again on their own machine. Every [command that
materializes](#which-commands-materialize) prints `unverified git clone for
<name> (declared in workspace.codefly.yaml)` when it materializes one, and
`codefly doctor workspace` reports it with the informational
`module_resolution_git` diagnostic beside the standing `module_unverified`
warning — writing the opt-out down does not make the clone checked.

Three things are errors naming the module, never ignored keys: any value other
than `git`; a name no composed module answers to; and writing `resolution: git`
on the module entry itself. The last is refused because the entry is the one
place the declaration cannot survive — a workspace carries unknown *top-level*
keys through a save (that is also how `module-trust` survives one), but a module
entry does not, so `codefly add module` would silently delete a per-entry
declaration from every other module in the file and you would commit that
deletion inside an unrelated change.

Precedence is unchanged: an overlay `resolve.<name>` entry still wins on the
machine that has one, so `path`/`worktree` keep pointing at a checkout you are
editing and `pinned: true` still tests verified resolution locally. Because
`run` must replace the directive with the path it produced, an overlay choice is
carried forward on its [receipt](#resolution-receipts) — `git` for the opt-out,
`overlay-verified` for the opt-in — and outranks the declaration until you
revoke it with the opposite directive or drop the module from the record. With
no overlay entry at all, the declaration behaves exactly as `git: true` would:
the same cache, the same receipt (recorded as mode `declared-git`), and the same
rewrite of the overlay to the materialized `path:`.

Leaving it is one edit. Once the producer publishes a signed module package and
`module-trust` names its repository and signer, **drop the module from
`module-resolution`**: it returns to verified resolution on the next run, with
nothing else about the entry changed and no stale record to clean up.

#### Overriding one service of a composed module

Sometimes the module is right and one service inside it is not: you want the
downstream solution to boot exactly as composed, except that `saas/accounts`
comes from the checkout you are editing, or from another published version.

`resolve.<module>.services.<service>` in `codefly.local.yaml` says so. Like
every overlay directive it is gitignored and machine-local — committed config
keeps naming the module as a whole, and only your machine runs the service from
somewhere else:

```yaml
resolve:
    saas:
        services:
            accounts:
                path: /Users/me/module-starterkit/module/services/accounts
            auth-gateway:
                worktree: codefly-dev/module-starterkit@feat/gateway-x
            telemetry:
                version: "0.0.66"
```

Each entry selects exactly one of:

| Key | Resolves to |
|-----|-------------|
| `path` | that directory (absolute, or relative to the overlay file) |
| `worktree` | `<owner/repo>@<ref>`, matched against your local checkouts exactly as a module `worktree:` is, then `<checkout>/<module>/services/<service>` |
| `version` | the module package at that version, pulled under `module-trust` like any pinned module, then its `services/<service>` |

The entry is orthogonal to the module directive. An entry carrying **only**
`services` is valid, and the module itself keeps resolving from committed
config exactly as if the entry were absent — so overriding one service never
implies pinning or relocating the module. Per service the precedence is overlay
`services.<svc>` → the module's own committed `services[].path` → the
`services/<name>` default.

`codefly override service` writes these entries for you, but the YAML is the
interface: hand-editing `codefly.local.yaml` is equally supported and is what
the resolver actually reads.

```bash
codefly override service saas/accounts --path ~/module-starterkit/module/services/accounts
codefly override service saas/auth-gateway --worktree codefly-dev/module-starterkit@feat/gateway-x
codefly override service saas/telemetry --version 0.0.66
codefly override service saas/accounts --clear   # back to the module's own copy
```

**The override must be the same service the module composed.** The module's
other services and its `interface` bind to the composed service's name, agent
and endpoints, so the directory is refused at load unless its
`service.codefly.yaml` declares the same `name`, the same `agent.name`, and at
least the endpoints the module declares (more is fine). The agent *version* may
differ — running a service at a different agent version is a reason to override
it — and is reported rather than refused. `run` announces each override once:

```
service saas/accounts resolves to /Users/me/… (overlay services.accounts.path, agent go-grpc 0.1.44 vs module 0.1.43)
```

A `version:` override is materialized by `run` exactly as a pinned module is —
same `module-trust` requirement, and the same escapes from it: `resolve.<module>.git:
true`, or the module's committed [`module-resolution`
entry](#committed-git-resolution).
An override never resolves differently from the module it belongs to, so
overriding one service of a declared-git module pulls that service's version
from the clone too, and leaves the rest of the module on the declaration. The
directive is then rewritten to the `path:` it produced, with a
[receipt](#resolution-receipts) keyed `<module>/<service>` recording the request
it answered.

A per-service override the CLI materialized for a module you later remove from
`workspace.codefly.yaml` is collected with that module; one you wrote yourself
is left in place, and `doctor` lists it again the moment the module is composed
back.

`codefly doctor workspace` reports `service_override_active` for each override
in effect (they are invisible in committed config, so the healthy ones are
listed too), `service_override_unresolved` when the directory is missing or the
module declares no such service, and `service_override_contract_drift` when the
directory is not the same service. It also reports
`gitops_dev_deployment_active`, a warning, for every
[dev deployment](#codefly-deploy-dev-moduleservice--the-dev-escape-hatch) a
rendered module tree carries. `codefly ci plan` and `codefly ci run`
**refuse** to run while any service override is in effect, because a CI plan is
a claim about the committed workspace; pass `--allow-service-overrides` to plan
against them deliberately, in which case each override's tree is part of the
cache identity like any other service directory.

There is deliberately no *committed* per-service version. The module is the unit
of identity and trust, and a committed per-service pin would fragment it and
bypass `module-trust`; the only committed spelling stays the module's own
`services[].path`.

This works on **every workspace layout**. On a flat (single-module) workspace the
module name is the workspace's own name:

```yaml
# workspace.codefly.yaml declares `name: solution`, `layout: flat`
resolve:
    solution:
        services:
            api:
                path: /Users/me/api-checkout
```

[`codefly run service --service-path`](#codefly-run-service-name) remains the
per-run spelling for the one service you are launching; an overlay entry is
durable and applies to every service, on any layout.
#### Moving the agent version of composed services

A composed module pins the agent each of its services runs on. When an agent
ships a fix (say `go-grpc` 0.1.46 → 0.1.47), a workspace that composes modules
by tagged version would otherwise have to wait for every module using that
agent to be re-tagged. A top-level `agent-overrides` block in
`workspace.codefly.yaml` moves the agent version in **committed** config
instead:

```yaml
agent-overrides:
    codefly.dev/go-grpc: 0.1.47   # <publisher>/<name>: exact version
```

Every composed service whose agent is that publisher and name runs against that
version — in `codefly run`, `codefly deploy gitops render` and every `codefly
ci` verb alike, because core applies it at the one place a composed module
loads a service. Only the version moves; the agent's publisher, name and kind
never do, and the module's own files are untouched. A release built under an
override is not the release's build, so its image is tagged apart from the
release ([Keeping an image whose inputs did not
change](#keeping-an-image-whose-inputs-did-not-change)). Each run or render
states it once per overridden agent:

```text
agent codefly.dev/go-grpc overridden to 0.1.47 by workspace.codefly.yaml (3 services; module pins: 0.1.46)
```

The command refuses, naming the key, a key that is not `<publisher>/<name>`, a
version that is not an exact semantic version (`0.1.47`, not `^0.1` or
`v0.1.47`), and a key no composed service's agent answers to — the typo surface
of a top-level map, as with `module-resolution`. The block is top level, not a
key on a module or service entry, for the same round-trip reason: core
preserves a top-level key it does not own across a load-and-save.
`codefly doctor workspace` lists each override in force as
`agent_override_active` (informational) and reports the refusals as
`agent_override_invalid`.

This is distinct from [overriding one service of a composed
module](#overriding-one-service-of-a-composed-module), which stays machine-local
because the module is the unit of trust and a committed per-service pin would
bypass `module-trust`. An agent is not module content: it is published and
versioned on its own, so pinning its version in committed config changes which
released agent interprets the module, not what the module contains, and the
module is still resolved and verified exactly as before.

Leaving it is one edit: once the modules pin that version themselves, drop the
key.

#### Which commands materialize

Materialization — pulling a composed pinned module into the module cache,
recording its [receipt](#resolution-receipts), pointing the overlay's
`resolve.<name>.path` at the result and gitignoring both files — is not a
`run`-only step. Every command that loads composed modules in order to act on
them materializes first, through one entry point, so a fresh checkout of a
workspace composed by identity works for each of them with no prior run:

- `run service`, `run job`, `run command`, `run solution` (which alone
  re-resolves a floating reference forward), and the dependency stacks the SDK
  spawns;
- `test service`, `test solution`, `test composition`;
- `deploy gitops render`, `snapshot`, `plan`, `publish`, `observe`, `rollback`,
  `deploy module`, `deploy service` and `deploy dev` — a CI render always starts from a fresh
  checkout, so it materializes exactly as `run` does;
- every `ci` verb (`plan`, `build`, `test`, `run`, `validate`, `push`,
  `deploy`);
- `generate client`, `generate contracts`, `generate runnables` and `generate
  runnable-bindings` (their `--check` included: a drift check writes no
  generated output, but it materializes a pinned module first — dependency
  cache, overlay, receipt and `.gitignore` entries — so it runs on a fresh
  checkout; a service declaring an `interface:` makes core load every composed
  module, so the module asked for being a local checkout is not enough), `sync
  solution-sdk` and the fixture listing, which read a composed module's tree.

All of them share the fast path: once a receipt answers the request the
workspace makes, a later command compares and pulls nothing, takes no lock and
rewrites no file, so a render after a run, or a second render, costs nothing.
All of them print the same `unverified git clone for <name>` warning when the
clone is unverified, and write the same overlay, receipt and `.gitignore`
entries.

The one command that reads composed modules and **never writes** is `codefly
doctor workspace`. When a declared module is not materialized on the machine it
reports `module_not_materialized` — "module X is declared but not materialized
yet" — with the commands that materialize it as the remediation, and skips the
service-scoped checks it cannot perform, rather than relaying core's refusal to
load the module as if the manifests were broken.

#### The module cache

`CODEFLY_MODULE_CACHE` names the directory composed modules are cached in. It
must be an absolute path; a leading `~` is expanded. Both caches follow it, so a
workspace repository that composes everything by identity holds no module bytes
at all:

| | default | under `CODEFLY_MODULE_CACHE=<root>` |
| --- | --- | --- |
| git clone | `<CODEFLY_HOME>/modules/<owner>/<repo>/<tag>/` | `<root>/<owner>/<repo>/<tag>/` |
| verified package | `<workspace>/.codefly/cache/modules/<digest>/` | `<root>/.packages/<digest>/` |

A module's optional `module:` subpath is joined after that, so with
`CODEFLY_MODULE_CACHE=~/development/vendors` a module composed as
`codefly-dev/module-starterkit` at `0.0.68` is browsable at
`~/development/vendors/codefly-dev/module-starterkit/v0.0.68/`. A verified
package stays addressed by digest under either root — that addressing is what
makes every cache hit checkable against what was verified — so it keeps its own
reserved subdirectory rather than sharing the browsable tree. A value that is
not usable as a root is an error rather than an ignored setting: falling back
silently would put the modules somewhere other than where you said, and you
would go looking where you asked. Resolution receipts record the path the module
actually landed at and every materializing command checks it against the root in
force now, so moving the root — or deleting the cache — re-materializes on the
next materializing command of any shape rather than leaving a module pointed at
where it used to be. A root you configure is yours, not the CLI's: a checkout of
your own inside it keeps its `resolve.<name>.path`, because there the CLI treats
only the path on a receipt as its own output.

Two names under the root are reserved for the CLI: `.packages/` holds the
digest-addressed verified packages, and `.staging/` holds in-flight clones being
promoted. Everything else is the browsable `<owner>/<repo>/<tag>/` layout. If you
point the root inside a git repository, `run` says so once — cached modules are
regenerable machine output and will otherwise sit there as untracked files. It
does not write a `.gitignore` for you: a root you configure may also hold module
checkouts of your own, and the blanket rule that would cover the cache would hide
those too. Ignore the two reserved names, or point the root outside the
repository.

#### Resolution receipts

Everything the CLI materializes — by any of the [commands that
do](#which-commands-materialize) — is recorded as a receipt in
`codefly.local.resolved.yaml` beside the overlay (gitignored like it). A
receipt binds the request it answered — canonical source, module subpath,
requested version or constraint — to what that request resolved to: the
materialization mode (`verified`, `git` for the overlay opt-out, or
`declared-git` for the committed `module-resolution` entry,
`overlay-verified` for a `pinned: true` the CLI has consumed, and `commit`
for a [commit pin](#pinning-at-a-commit-validation)), the exact
resolved version,
the path, and for a verified package its artifact digest and commit.

```yaml
resolved:
    saas:
        source: codefly-dev/module-starterkit
        requested: "0.1.0"
        mode: verified
        version: 0.1.0
        path: /path/to/workspace/.codefly/cache/modules/<digest>
        digest: sha256:…
        commit: …
```

That record is the boundary between a checkout you manage and output the CLI
manages. An overlay `path:` matching a receipt is one `run` wrote and may
refresh; one that does not is you editing the module in place, and `run` never
touches it. It is also what keeps a module on its git opt-out after the
directive has been replaced by a path, and what lets `codefly doctor
workspace` report the module as unverified. A committed `module-resolution`
entry is the exception: it is recorded as `declared-git` but never read back to
decide the mode, because the workspace manifest still says it — and stops saying
it the moment the key is dropped.

Because the receipt names the request, a materialization can be checked
against the request being made *now*. When a module's requested version (or
source) changes and the new request cannot be resolved, `run` does **not** keep
running the previous version: it drops the materialized path from the overlay
and fails with both versions named —

```
module <saas>: cannot resolve requested version v9.9.9: …;
its previously resolved version v0.0.1 at … no longer answers that request
and has been dropped from codefly.local.yaml
```

The cached files may remain on disk, but nothing routes the composed reference
to them any more, so a failed upgrade cannot silently keep shipping the old
module. A module the CLI has *never* materialized is unaffected: it is left
unresolved with a warning, and only a target whose dependency closure needs it
fails. `codefly doctor workspace` reports a materialization that answers a
different request than the workspace now makes with the
`module_resolution_stale` diagnostic, before a run is attempted. A record
written before receipts existed is read for its git opt-out and its path, but
records no request, so it cannot vouch for its checkout under a request that
fails.

An unchanged request still resolves offline: the git clone cache is
version-keyed and the verified package cache is digest-checked on every reuse,
so a warmed-up workspace boots with the producer unreachable.

**`add runnable`:**

```sh
codefly add runnable word-count --agent=python:0.0.1 --handler=handler.py --json
```

`--agent` and `--handler` are required. `--module` selects the owner, defaulting
to the current module. Creation uses the agent over gRPC; edit the generated
contract and handler before building. See [Runnables](runnable.md).

**`add service` flags:**

| Flag | Description |
|------|-------------|
| `--agent` | Agent type (required). Examples: `go-grpc`, `python-grpc`, `nextjs`, `krakend` |

**`add solution`:**

```sh
codefly add solution quill --package-id northwind/quill \
    --consumes connect:documents/documents/grpc --consumes connect:sidekick/chat/connect
```

**The backend is scaffolded by a solution agent, not a service agent.** The two
are different things and the CLI refuses the wrong one rather than quietly
substituting it:

```
$ codefly add solution demo --package-id northwind/demo --agent go
--agent go is the SERVICE agent: it scaffolds a service, not a solution — no
declared operation, no published policy, no page remote, and delivery refuses
the result. Pass --agent solution-go
```

`solution-go` builds on **solution-runtime-go**: the viewer's Work Context, the
authority's check against each route's published policy, the passthrough that
relays a module call *as the viewer*, the interface document, and the `./Page`
remote a host federates. The refusal happens before anything is written.

Scaffolds a solution — a module a host installs and runs as a product surface —
in the one shape a solution has. There is no shape flag: a second shape beside
it is what produced nine solutions that do not look alike.

It composes verbs that already exist (`add module`, then `add service` for each
of the two services) and writes the documents Core already specifies, by
marshalling Core's own types and reading each file back through Core's own
reader. It adds no executor protocol and no new agent.

What it creates:

| | |
|------|-------------|
| `services/backend` | the entry service: presents the solution's identity, serves the API the page calls, and is the workload a host installs |
| `services/web` | the shell that serves the page where no host shell mounts it — not published, because a host that federates the remote needs no shell. It **mounts the solution's own `./Page`**, the same module a host federates, and its generic login/signup routes are removed: a solution has no sign-in of its own, the authority's edge signs the person in |
| `solution.codefly.yaml` | what the solution exposes, and the route name it addresses each consumed module by |
| `module.contract.codefly.yaml` | the principal its credentials are issued to, with `owner_aware: true`, the solution's own `scope_ceilings`, and the two page roles **admin / user**, nothing else. Core refuses any other role name, and roles without either: `admin` is what whoever installs the solution holds and administers the installation, `user` is what a person does with it day to day |
| `module.package.codefly.yaml` | the published identity; without it the render declares no presence and nobody can install the solution |
| `services/backend/solution.frontend.codefly.yaml` | the page's title, order and `./Page` remote |
| `configurations/local/fixture-composition.yaml` | who, in the development fixture, has this solution **installed**. Without it the authority refuses every capability ("not installed in this organization") and the page can only render its not-installed branch. `teams` is what admits anyone but the owner |
| `workspace.codefly.yaml` + `configurations/local/` + `Makefile` + `LOCAL.md` | the composition that runs the solution LOCALLY on the development authority — `make run`, at the solution's own root, where all nine solutions keep theirs. It names `authority/edge` explicitly, because the edge is not a dependency of the backend and nothing elects it as ingress, so neither `run solution` nor `run workspace` starts it |
| `contracts/api` + the package's `api-contracts` | the backend's published http contract, generated as the last step. The authority derives the method policy of **every route** from it, so a solution carrying none admits no call to any route it serves — and says so only as a warning in the authority's log, during a run |

`services/fe-remote` — the `./Page` remote itself — is written by the solution
agent, not by this command: it is an npm package, not a Codefly service.

**Running it.**

```sh
export NODE_AUTH_TOKEN=$(gh auth token)   # read:packages, for the page's kits
make run
```

The token is a prerequisite, not a nicety: the page's `@codefly-dev/*` kits are
published to GitHub Packages and the remote's `.npmrc` reads it, so without one
npm answers `401 Unauthorized - unauthenticated` and names no cause. The
playground refuses to start and says which command sets it.

`make run` builds the page's remote, starts the development authority
and this solution, and prints the one address a browser opens:

```
edge listening on :14581, routing 1 module(s)
```

That edge is the browser's single origin: it signs the person in from the
authority's fixture, serves the page, and routes `/v1/<name>` to the backend
with that person's Work Context. Two addresses are *not* it, and neither fails
in a way that says so — the shell's own port (the page reports "This page is
not behind its sign-in edge") and the authority's REST port (every browser
path 404s). In a cell the host's gateway plays the edge's part; the playground
is local only. It lives at the solution's own root — **not** in a
`playground/`, which is a *module's* thing.

The remote is built **before** the run, and that is load-bearing: the solution
runtime serves `/assets/` from `ASSETS_DIR`, which defaults to
`../fe-remote/dist` relative to the backend. With nothing built there the
backend answers 404 for `/assets/mf-manifest.json` — the manifest it
advertises in `/.well-known/solution.json` — and a host can federate nothing.

Sign in as any of the fixture's acme people in a team — `maya`, `remi`,
`alex`, `dev` — and the solution's route answers:

```
GET /v1/notes/overview   200   {"solution":"notes","consumes":[]}
```

`no-roles`, who is in no team, signs in and is refused by name (403, *"holds
no role on notes"*). That is the fixture doing its job, not a fault.

The authority is pinned by commit, resolved from its **default branch** when
the solution is scaffolded: it publishes no module release, and a PR head
reads identically in the manifest and dies on squash-merge.
`--authority-version` overrides it.

**The rule the backend lives under.** A module call the authority holds to a
*person* — one its artifact interface admits only in person, with no
intervening actor — is made by the **page**, with that person's own Work
Context. It is never relayed through the backend: a backend reaches a module on
a context minted for the solution's own audience, so relaying such a call puts
the solution between the person and the module and admission refuses it. Reads
and work that are the solution's own go through the backend as usual. This is
why the entry service declares the authority interface and the authority's hop
and **no module edge at all** — every consumed module is reached through that
hop, which lets through only a call the authority checked.

| Flag | Description |
|------|-------------|
| `--package-id` | The `<owner>/<name>` identity the solution is published under. Required — nothing can derive who publishes it |
| `--agent` | Agent that scaffolds the backend (default `solution-go`). Must be a **solution** agent; naming the service agent of a language (`go`, `python-fastapi`) is refused, naming the solution agent to use instead |
| `--consumes` | A module this solution calls, as `[<id>=]<protocol>:<module>/<service>/<endpoint>`. Repeatable. Route names only — authority is declared once, in the module contract |
| `--executor` | A `codefly:solution` executor to name in the solution manifest. Omitted by default: Core specifies no executor protocol and none is published |
| `--title` / `--order` | The page's title and position in the host's shell |
| `--authority-interface` | The authority interface the backend requires |
| `--minimum-codefly-version` | The Codefly range the package declares. Required when scaffolding with a build from source, which reports no release version |

The **composition** is not scaffolded: which workspace composes the solution,
which modules it pins and at what commits, and the configuration groups those
modules need, are the composition's to say. The command prints each of them,
with the failure each one causes when it is skipped.

### Authorization is the host's, proven by the product

The CLI decides no authorization. Which roles a unit declares and what each
may grant are the authority's policy (`authority-core`'s `decide`): the host
applies it to every delivery and refuses one that breaks it, naming why, and a
product proves its own roles against it in a plain `go test` through the
authority library's `roleplan`. A rule changes there, never in a CLI release.
The render projects the module contract into the authority's document through
the library's `declare` and decides nothing about it.

### `codefly add app <name> --operation <action> [--dir <root>]`

A solution is a module with a solution manifest, a backend and a web shell.
A solution app is a named set of operations and a view under that solution.
`add application` creates an agent-backed workload with its own lifecycle.

Create the first app with the solution, or add an app later from the
solution root. Repeat `--operation` for each action the solution approves.

```bash
codefly add solution catalog --package-id acme/catalog --app reader --operation item.list
codefly add app review --dir modules/catalog --operation item.read --operation item.review
codefly doctor apps --dir modules/catalog --roles
```

Use the actual module directory for your workspace layout. Solution and app
names start with a lowercase letter and contain up to 63 lowercase letters,
digits and single internal hyphens. Operations have at least two such
segments separated by dots. The CLI extends `solution.apps.codefly.yaml`
and writes `apps/<name>/app.codefly.yaml` and `apps/<name>/ui/view.json`.
Review the labels and operations before signing a release. Supply runtime
bindings separately. Scaffolding creates no teams, credentials or permissions.

The two role keys for the first app are `catalog.reader.user` and
`catalog.reader.admin`. In a host with team provisioning enabled, a manager
approving an app generation creates fresh empty teams. Team grants bind to
team IDs within the installation. Existing teams need an explicit grant,
even if their names match. Users still need installation access and each
action must pass its operation and data checks. Admin alone grants no read
access.

### `codefly doctor apps --dir <root> [--roles] [--json]`

Check a solution's local app declarations before sharing them. Point `--dir`
at the solution root. The check reads local files without changing them and
requires no workspace or credentials.

```bash
codefly doctor apps --dir solutions/catalog
codefly doctor apps --dir solutions/catalog --roles --json
```

With `--roles`, the report includes the derived role keys. A source-only
app index can be checked on its own. For a solution with a module contract,
the module name, solution principal and index must agree. `doctor solution`
also checks the optional app index and its declarations.

For example, `solutions/catalog/solution.apps.codefly.yaml` lists the
operations each app may declare.

```yaml
schema: codefly/solution-apps/v1
solution: catalog
apps:
  reader: [item.read, item.update]
```

In `apps/reader/app.codefly.yaml`, declare just the operations the app uses.
Each operation must appear in the solution's list for that app. Wildcards
are invalid.

```yaml
kind: app
name: reader
solution: catalog
operations: [item.read]
ui: ./ui
```

The UI directory belongs under the app. In this example,
`apps/reader/ui/view.json` describes a single action.

```json
{"title":"Items","actions":[{"label":"Read","operation":"item.read"}]}
```

The report lists `item.read` for `reader`. Approval of `item.update` alone
doesn't add it to the app. Missing or invalid declarations cause a nonzero
exit. With `--json`, stdout contains one object with `authoring_only: true`,
`status` (`ok` or `fail`) and either `solution` and `apps` or an `error`.

This is an **authoring-only** check. An app belongs to one installation,
owns no store and receives no general browser credentials. The declarations
grant no runtime permissions. Deployment and runtime readiness are separate.

### `codefly doctor solution [module]`

Judge a solution against the shape `add solution` generates, without changing
anything. With no argument every module in the workspace is judged; a module
that ships no solution manifest is reported as "not a solution" rather than as
broken.

```bash
codefly doctor solution
codefly doctor solution quill --json
```

It exists because the shape was previously checkable only against somebody's
survey of the solutions that happened to exist — which is how one fleet reached
nine solutions in four different states, two of them unable to receive a person
capability at all with nothing failing to say so. A shape nothing can check is a
convention, and a convention drifts.

Every rule is one that silently broke something. The two worth knowing:

| | |
|---|---|
| `backend_contract_missing` | Doctor checks the published backend contract against its digest and reads the method policies. Missing files, ambiguous paths and a mismatch between empty routes and the source fail this check. |
| `owner_aware_missing` | The authority issues a person a capability at a solution **only** when its module contract declares `owner_aware: true`, and refuses by name otherwise. Without it the solution receives no owner-selected scope and can act for nobody — and nothing fails at build time to tell you. |
| `consumed_module_without_binding` | A module named in `api.consumes` that the contract declares no binding for. A **warning**: correct when the module is reached with the viewer's own credential (quill reaches sidekick, tracing and annotations that way), a bug when the solution calls it on a person's behalf — and the two look identical until a call is refused. |
| `module_edge_declared` | A solution reaches every module through the **host's door** — a saas host's gateway and frontend, or the authority's hop beside the authority interface. A runtime dependency (including an omitted kind) naming another module service opens a direct path past the authority check. Core excludes build, schema, completion and external dependencies from runtime reach. |

Exit codes: `0` every judged solution conforms (warnings allowed), `1` at least
one check failed. `--json` prints a versioned report per module
(`{schema_version, module, dir, is_solution, status, checks[]}`), so a
consumer repository can gate on it instead of hand-rolling the equivalent.

**Permissions.** The contract is read through Core's own loader, which refuses
a role granting a scope no binding backs and no ceiling covers — *"role
`admin` grants `documents:read`, which is neither within the module's own
scope ceilings nor a scope one of its bindings spells out"*. That is the
missing-permission class, caught before install rather than at the first
refused call. What a composition's values resolve each binding to is not
judged: that needs the composition, not the directory.

`page_shell_has_no_app` is worth knowing about: conforming the fleet to one
shape added the `web` shell's *manifest* to solutions whose page had never been
written, because writing one would have been inventing product in a conforming
change. Those solutions are correctly shaped and `codefly run service web` has
nothing to start on them. A declared service with no source is otherwise
invisible — every manifest reads fine, and the first sign is a run that does
nothing.

A warning is not a failure: it names something worth seeing that does not make
the solution wrong — publishing the page's shell, a headless solution with no
page declaration, a solution with no shell at all.

| Flag | Description |
|------|-------------|
| `--json` | Print a versioned report per module to stdout |
| `--dir` | Judge this module directory on its own, without resolving a workspace |
| `--require-solution` | With `--dir`, fail when the directory ships no solution manifest |

`--dir` exists because a consumer repository gating a tree of solutions has
module directories, not necessarily a workspace at each one — `excel-extract`
is a real solution with no `workspace.codefly.yaml`, and requiring one made it
the single solution that could not be judged at all.

`--require-solution` closes the gap `--dir` leaves: a directory with no
solution manifest reads as "not a solution" and passes, which is right for a
library sitting in the tree and wrong for a solution whose manifest is
missing. A gate that walks `solutions/*/` means "every one of these is a
solution", and says so with the flag.

```bash
for s in solutions/*/; do codefly doctor solution --dir "$s" --require-solution || exit 1; done
```

### `codefly override service <module>/<service>`

Run one service of a composed module from somewhere else on this machine,
leaving the rest of the module — and every committed file — untouched. It edits
the gitignored `codefly.local.yaml` overlay and nothing else.

```bash
codefly override service saas/accounts --path ~/module-starterkit/module/services/accounts
codefly override service saas/auth-gateway --worktree codefly-dev/module-starterkit@feat/gateway-x
codefly override service saas/telemetry --version 0.0.66
codefly override service saas/accounts --clear
```

| Flag | Description |
|------|-------------|
| `--path` | Directory holding the service |
| `--worktree` | `<owner/repo>@<ref>` of a local checkout to take the service from |
| `--version` | Module package version to take the service from |
| `--clear` | Remove the override and go back to the module's own copy |

Exactly one is required. The command prints what the override resolved to, so a
`--worktree` matching no local checkout fails here rather than at the next run.
See [Overriding one service of a composed module](#overriding-one-service-of-a-composed-module)
for the overlay schema, the contract the override must satisfy, and the
`doctor`/`ci` behaviour.

### `codefly delete`

Remove resources from the workspace.

```bash
codefly delete module backend
codefly delete service api
```

### `codefly update`

Move workspace composition pins, service agents, or repository dependencies.

```bash
codefly update workspace                                              # every service to its latest compatible release
codefly update workspace --agent-override codefly.dev/go-grpc=0.1.47-dev.abc123def456
codefly update service api                                            # one service to its latest compatible release
codefly update service api --agent-version 0.1.47-dev.abc123def456    # pin one service exactly
codefly update deps                                                   # Go dependencies under the current directory
codefly update deps --dependency golang.org/x/net@v0.62.0              # only this existing external requirement, including indirect pins
```

For composition changes, preview the proposed revisions in the workspace that owns the declarations, then apply and check its effective composition:

```bash
codefly update pins --dry-run
codefly update pins
codefly doctor workspace --require-current-pins
```

`update pins` updates the version fields in this workspace's `modules:`, `solutions:` and `workspaces:` entries. A commit pin follows its source's default branch tip. An exact release pin follows the newest stable version and keeps its leading `v` when present. A current range or `latest` keeps its meaning; widening an incompatible range requires an explicit decision. A valid `pin-holds:` entry retains its exact pin through its stated date. The update reports inherited stale pins with the workspace that owns them. Run the update there, publish the upstream change, then update the import in the consumer.

The CLI compares the sources before writing and replaces the manifest atomically. Unreadable sources, malformed holds, and directly owned selectors that need a decision fail the update. Preview and apply leave local checkout selections alone. Use Doctor after an import moves to inspect the newly selected composition and any active overrides.

Without flags, `update workspace` and `update service` move to the agent's
**latest release** — never a prerelease. Pinning an exact version, a
[dev build](#codefly-publish-dev) included, takes one of two flags, one per
place a pin can live:

- `update workspace --agent-override <publisher>/<name>=<version>` (repeatable)
  writes the top-level [`agent-overrides`](#moving-the-agent-version-of-composed-services)
  block of `workspace.codefly.yaml`, and moves nothing else. It is the pin for
  services of **composed** modules: the modules' own files stay untouched.
  Entries not named are kept; the file is written through core's workspace
  saver, which re-emits the file in canonical form (comments are not kept, as
  with `codefly add module`).
- `update service [<service>] --agent-version <version>` rewrites the
  `agent.version` of the service's own `service.codefly.yaml`, and only that
  token — comments, formatting and every other key are kept byte-for-byte. It is
  the pin for a service the workspace **authors**; a service of a module the
  workspace composes by `source` is refused, pointing at `--agent-override`.

Both refuse, before writing anything, a version that is not an exact semantic
version (`0.1.47` or `0.1.47-dev.abc123def456`; not `latest`, `^0.1`, `0.1` or
`v0.1.47`), and a version that is not published: the candidate agent is
downloaded and started to check its protocol, exactly as a latest-release
update admits one. `--agent-override` also refuses a key no composed service's
agent answers to, the same check every run applies to the block.

### `codefly sync`

Synchronize service configurations with dependencies.

```bash
codefly sync service api                # Sync a service with its dependencies
codefly sync library-dependencies       # Sync library dependencies
codefly sync solution-sdk --language python --apply-dependencies  # Aggregate api.consumes into one solution SDK
codefly sync usage api                  # Write the usage rules of what a service consumes into its AGENTS.md
```

#### sync usage

```bash
codefly sync usage backend/api           # write or refresh the block
codefly sync usage backend/api --check   # CI drift gate: write nothing, fail when not current
```

Renders the usage rules of what a service consumes (the same contracts
[`codefly lint usage`](#codefly-lint-usage-name) checks) into the service's
`AGENTS.md`, one line per rule, between two markers:

```markdown
<!-- codefly:usage:begin — generated by `codefly sync usage`; do not edit between these markers -->
## Usage rules of what this service consumes
...
### codefly.dev/postgres:0.0.151 (dependency backend/store)
- **PG-OPEN-001** *(checked)* Open the database through postgres.Open, never a driver. Do: ... Don't: ...
<!-- codefly:usage:end -->
```

A coding agent reads `AGENTS.md` without being asked, so this is how it learns
a rule exists before it writes the code; the reason and the alternative are
printed by `codefly lint usage` where a rule is broken. `*(checked)*` marks a
rule a linter can detect.

Everything outside the markers is the service's own and is kept. The block is
appended when the file has none, replaced in place when it has one, and removed
when nothing the service consumes publishes a contract; no file is created just
to say so.

Run sync in the module's owning workspace to write guidance. A composing
workspace can inspect a pinned module with `--check`.

A marker is a line that is exactly the marker, outside a fenced code block;
marker text quoted in a sentence or shown in an example is the service's own
text. A file holds no marker, or one beginning followed by one end. Anything
else — a beginning with no end, two beginnings, an end first — is refused
before a byte is changed, because replacing between markers that do not pair
would delete what a person wrote between them. Close any unfinished code fence
before adding a generated block. The generator folds contract text onto one
line and keeps summaries from opening a code fence.

Not done yet: `codefly sync service` does not run this, and a stale block does
not fail `codefly lint usage`.

#### sync solution-sdk

```bash
codefly sync solution-sdk --language python                      # Generate/refresh the solution's library
codefly sync solution-sdk --language go,typescript                # Go and TypeScript halves of one library
codefly sync solution-sdk --language python --check               # CI drift gate
```

Run from a solution workspace (`workspace.codefly.yaml` plus a module whose
`service-entry` is the solution backend, as in `solution-kit/solutions/*`).
Reads the single declaration `api.consumes` in `solution.codefly.yaml` (the
solution manifest core's `solution/manifest` package defines) — through core's
`LoadConsumption`, which holds `api.consumes` strictly and leaves the executor
sections (`agent`, `lifecycle`) unread, so a solution that names no
`codefly:solution` executor needs no `agent` block — and aggregates
every module-bound entry — `{module, service, endpoint, version, services, as}`
— into **one** library, `libraries/<solution module>-sdk/`, generated from the
composed module packages' API contract catalogs (the same generator
`generate client` uses, aggregating N contract entries into one library
instead of one). The generated client is the Codefly-generated Connect client
of each consumed contract, which the solution points at the hop.

| Flag | Description |
|------|-------------|
| `--language` | Required, repeatable or comma-separated: `go`, `typescript`, `python` |
| `--check` | Do not write; exit 1 if the library or `service-dependencies` are out of date |
| `--apply-dependencies` | Add any `service-dependencies` entry missing for a consume of the solution's **own** module to the entry service's `service.codefly.yaml`; without it, missing entries are printed as a warning. Existing entries are never removed. |
| `--force` | Overwrite a library generated from a different version of a consumed contract (its recorded `sources[].contract-digest` differs) |

A consume of **another** module needs no `service-dependencies` entry, and
neither `--check` nor `--apply-dependencies` asks for one: the solution calls
that module through the authority hop's Connect face. The hop routes every
module the composition puts behind it (`hop/MODULES`) from that module's
published API catalog (see [Published hop routes](orchestration.md#published-hop-routes))
and checks each call against the method's policy before forwarding it, so a
direct edge to the module's service would be a mesh path past the hop, a call
no policy is checked on. Only a consume of the solution's own module is a
direct call.

Each bound entry is resolved against the workspace's own composition: the
composed module named by `module` (workspace `add module` first), its
`module.package.codefly.yaml` and `contracts/api/catalog.codefly.json` (from
`generate contracts`), `version` checked as a semver constraint against the
composed package version, and `services` validated against the endpoint's
declared protobuf services. A consume is generated from the protobuf contract
the hop routes for the consumed service. A consume of a `connect` or `rest`
endpoint is generated from that service's protobuf contract when the catalog
carries none for the endpoint itself: both transports serve the same proto
services (connect natively, rest transcoded), and a catalog exports the
contract under the service's `grpc` endpoint. Several protobuf entries of one
service under one digest are that one contract, as the hop routes a service's
gRPC and Connect listeners under one contract as one destination; under
different digests the consume has no single answer and is refused. A `rest`
endpoint of a service with no protobuf contract keeps its own OpenAPI entry. Two entries whose contracts
share a proto package at different digests (a diamond), or that would generate
the same facade name (set `as` on one), are rejected.

The library gives each consumed module's facade a package of its own, so any
number of modules aggregate into one library:

```
libraries/<solution module>-sdk/
  go/          go.mod, accounts/accounts_facade.pb.go, gen/accounts/…, records/…, gen/records/…
  typescript/  package.json, src/index.ts, src/accounts_facade.ts, src/gen/accounts/…, src/records_facade.ts, src/gen/records/…
  python/      pyproject.toml, <pkg>/accounts.py, <pkg>/records.py, <pkg>/_gen/…
```

Go imports a facade as `<module path>/<facade>`; its bindings live under
`gen/<facade>/`, since two contracts each rooted at an `api.proto` would
otherwise write one file. TypeScript's bindings live under `src/gen/<facade>/`
for the same reason, and its entry point is the same barrel `generate client`
writes: every facade flat, every proto package as a namespace, so two
contracts' same-named messages stay reachable through their package.

If a `solution-sdk.yaml` (the pre-`api.consumes` declaration this command
replaces) sits next to the manifest, its dependencies must be migrated into
`api.consumes` by hand — `source.repo`/`ref` there has no equivalent, since the
workspace's own composition pin replaces it — and the file deleted; the
vendored `_sdk/` directory it produced is replaced by `libraries/<name>-sdk/`.

Use `codefly sync library-dependencies --service <entry service>` (printed as
the next step) to link the generated library into the entry service locally.

### `codefly environment`

Declare and inspect the deploy environments in `workspace.codefly.yaml`.

```bash
codefly environment import <env> --coordinate-contract <file|-> [--namespace <ns>] [--dry-run]
codefly environment show <env> [--json]
```

#### `codefly environment import`

Import a producer-independent `codefly/coordinate/v1` descriptor whose `environment`
contains Codefly's environment fields. Producers supply resolved endpoints,
ports, secret references, runtime identities and delivery paths. The CLI does
not interpret a provider's infrastructure inventory or infer service aliases.

```bash
codefly environment import production --coordinate-contract coordinate.json --dry-run
codefly environment import production --coordinate-contract coordinate.json
```

The requested environment and namespace must match the descriptor. The namespace
comes from the producer declaration; `--namespace` asserts that declared target.
Re-import refuses to change an existing namespace while retaining its identity,
secrets and delivery declarations. This flag does not rewrite the
contract's delivery paths or secret references. The superseded `codefly/cell/v1`
and `codefly/cell/v2` descriptors are rejected; their producers must emit explicit
`codefly/coordinate/v1` declarations. `--cell-contract` remains accepted as the
former spelling of `--coordinate-contract` for one release.

Declared fields replace their exact named values. Maps merge by explicit key;
omitted fields and unrelated entries remain intact. Explicit empty maps, empty
sequences and nulls clear the corresponding field where its schema permits.
Three keys are the contract's alone and their absence is a statement:
`registry.mirrors`, `registry.artifacts` and `registry.auth`. A contract that declares
`registry` without one of them withdraws the value an earlier import wrote, so the
render stops pulling from, publishing bundles to or logging in to a registry the
environment no longer holds.
There is no special `store` alias, single-database limit, default secret path or
ignored producer extension. Unknown fields and capabilities fail validation.

#### Retiring a key the producer re-keyed

Because maps merge by key, a producer that re-spells a service-scoped entry —
`object-storage` becoming `documents/object-storage` — leaves **both**. The bare
key then resolves against a workspace that may compose two services of that
name and is refused as ambiguous, and no ordinary re-import clears it, because
merging is what preserved it.

`--retire-service-key <block>:<bare-key>=<module>/<service>` (repeatable) is the
operator stating that one bare key is the old spelling of one qualified service:

```
codefly environment import aurora --coordinate-contract contract.json \
  --retire-service-key service-config:object-storage=documents/object-storage \
  --retire-service-key service-identity:object-storage=documents/object-storage
```

The CLI never infers this. Equal values are not evidence and are never
compared: a bare key can name a genuinely different service whose values
happen to match, so only the directive authorizes a removal.

**It deletes the whole named entry.** Not the part that overlaps the
replacement — the entry. `service-config` resolution copies a bare entry's
values and then overlays the qualified entry's, so a bare entry can supply keys
the destination does not declare; those stop being set. The run prints which
keys those are before writing, and `--dry-run` shows the same with the diff.
The replacement is whatever the contract imported, verbatim: nothing is copied,
renamed or merged across from the entry being retired.

Supported blocks are `service-config`, `service-identity` and `service-mesh`.
`service-secrets` is **refused by name**: a bare key there is not merely a
different spelling, because a remote reference changes what is owned and what is
a credential, and rewriting it produces a workspace validation then rejects.
Retiring a secrets key needs its own answer. For `service-mesh`, shape
validation already requires qualified keys, so retirement there repairs an
invalid or stale declaration rather than migrating a once-valid bare form.

A directive is refused, before anything is written, when it is malformed; when
it names the same key twice, or twice with different destinations; when the
block is unsupported; when the bare key is not declared by the selected
environment; when the incoming contract **still** declares that bare key, which
means it is current rather than retired; when the contract declares no such
destination under that block; or when the workspace composes no service for the
destination. Destination existence is proved against the loaded composition.

That inspection acquires nothing and writes nothing. It refuses a pending
legacy-workspace migration rather than performing one, and it refuses a
`workspaces:` reference that is not materialized here rather than fetching it
to answer — a check that acquired a dependency in order to decide it would
refuse is not read-only. So a rejected directive and `--dry-run` leave
`workspace.codefly.yaml`, the module files, the service sources and the module
cache exactly as they were.

Sources already prepared are unaffected: a module with a local path override,
or one already materialized, resolves from disk and never reaches a resolver.
Only an unmaterialized pinned reference is declined, and the refusal says to
materialize it and import again.

It changes only the environment being imported. Another environment carrying the
same bare key keeps it; whether that one is also stale is its owner's call.

**The directive is one-shot.** It requires the bare key to still be there, so
once a run has written the file the same command refuses. Note that readiness
validation runs *after* the write: a non-zero exit can still mean the retirement
committed, and the retry must omit the flag. Provenance records each retirement
as an operator action with its date, on its own line and deliberately not inside
the re-run hint, which stays replayable. That record is a note about one import,
not a durable audit log and not evidence that the key was ever the contract's —
nothing reads it, and a later ordinary import may replace it.

An import re-serializes only the selected environment item. Surrounding workspace
bytes remain unchanged; a provenance comment records the coordinate and
import time. `--dry-run` prints the diff without writing. After a write, workspace
readiness validation runs for the selected environment; when it reports the
workspace is not ready, the command prints the diagnostics and exits non-zero.
The merged file is still written, so the diagnostics can be read against it.

`--product-intent delivery.environments.yaml` also reads what the product decides
for `environments.<selected-name>`: its composition exclusions (`exclude-services`)
and the product-owned part of its secret policy (`service-secrets.generate`, the
keys `codefly deploy secrets` mints and `--rotate` may rotate, and
`service-secrets.may-be-empty`). This narrow authored input cannot override
placement, runtime bindings or the cell's secret store — `secret-store`,
`defaults` and per-service `services` stay the contract's — and does not interpret
the full legacy `delivery.intent.yaml` launch format. Unknown keys, missing
environments, invalid withdrawals, and a generator or may-be-empty key naming a
service, configuration or key the environment's profile does not declare as
secret are refused before writing, by name. A product-owned field the contract
declares too is refused. With the flag, the intent is the only source of those
fields: an entry it no longer carries is withdrawn, and `exclude-services: []`
clears the selection; without the flag, existing merge behavior is unchanged. See
[the configuration contract](configuration-contract.md) for the aurora/green example.

An imported environment may declare `configuration-source: hosted` and select
`configuration-profiles: [aurora, local]`. Import generates a `profile.codefly.yaml`
in `configurations/aurora/` deriving from `hosted`, using Core's profile inheritance.
The profile chain selects the first directory at each location; inheritance adds
shared groups and per-profile values. Import validates every inherited source:
only flat `.env` inputs, the module envelope (`module-envelope.json`, which every
environment deriving from the profile inherits) and profile derivation metadata are accepted; secret
files contain empty placeholders, symlinks are refused, and sources may
not contain environment-specific runnable bindings. Dry-run writes nothing.
Import refuses authored destination files and retires only its own earlier copied
outputs, preserving the environment's separately generated runnable bindings.
Run `codefly generate runnable-bindings --env aurora` after import so addresses are
resolved for aurora rather than copied from a sibling.

The cell inventory also carries `source.path` when publication uses a root other
than `deployments`. Consumers must use that root to discover the published module
trees. The local render directory remains a qualification tree; `publish` writes
the environment's declared publication path.

`service-config.services` accepts `<module>/<service>` keys for compositions
with same-named services. Qualified values override bare values per key. Unknown
qualified entries and ambiguous bare entries fail workspace validation.

#### Extending imported workspace configuration

By default, an own group replaces an imported workspace's group whole.
To add product-owned keys instead, declare the extension in the consuming
`workspace.codefly.yaml`:

```yaml
configuration-extensions:
  edge:
    append:
      MODULES: ","
  fixture-grants: {}
```

Both workspaces keep their contributions in the usual
`configurations/<profile>/edge.env` and `fixture-grants.yaml` files. Codefly
selects each workspace's profile through the existing profile resolver, then
assembles the group before endpoint resolution and run/render injection.
No generated endpoint address needs to be copied into either file.

For `edge`, platform-base declares `MODULES=sidekick,tracing` and the module
upstream keys; platform-northwind declares `MODULES=quill`, `QUILL_REST` and `FRONTEND`.
Codefly produces `MODULES=sidekick,tracing,quill` and retains every upstream key.
Other duplicate env keys are refused by name, even if their values agree;
matching retains Core's case-insensitive, dash/underscore-equivalent rules.
`append` keys use the exact spelling in the consuming file and require a
nonempty delimiter and plaintext values on both sides. Empty or duplicate list
items, secrets, templates and unresolved `${profile}` values cannot be appended.

For `fixture-grants`, platform-base's `roles` list contains the module roles;
platform-northwind's `roles` list contains only quill roles, plus its `installations`.
YAML mappings combine recursively and sequences append in imported-then-own
order. A scalar collision or a type mismatch is refused with its complete key
path, such as `fixture-grants key $.settings.mode`. Lists are ordered additions;
the owner consuming the document validates domain identities such as role names.
Repeated mapping keys, aliases, merge keys, multiple YAML documents, and mixing
an env group with a YAML group are refused. Secret YAML remains secret if either
contribution is secret. Diagnostics never print configuration values.

An extension requires both an own group and an unambiguous imported group.
Differing sibling imports still conflict, and extension works transitively.
Unfulfilled profile requirements remain required. Configuration inspection
reports both contributing files, including both sources of an appended env key
or an assembled YAML document. This applies to workspace imports; it does not
change module-default overlays or profile derivation.

#### `codefly environment show`

Print the resolved `resources.Environment` as YAML (default) or `--json`.

```bash
codefly environment show azure
codefly environment show azure --json
```

### `codefly list`

List workspace resources.

```bash
codefly list project      # List projects in workspace
codefly list module       # List modules (alias: application)
codefly list libraries    # List workspace libraries (--remote for published versions, --json for machine output)
codefly list jobs         # List jobs
codefly list runnables    # List runnables (--module to scope, --json for machine output)
```

See [Runnables](runnable.md) for what a runnable is and which parts of its
lifecycle the CLI implements today.

### `codefly show runnable <name>`

Show one runnable's contract, execution bounds and dependency resolution.

```bash
codefly show runnable word-count
codefly show runnable backend/word-count --json
codefly show runnable word-count --version=0.2.0
```

Takes `module/name`, or a bare name when it is unambiguous across modules and
across versions; when a name stands for several releases the command lists them
and `--version` selects one. It loads through core's strict loader, so an
invalid declaration is reported as a load error rather than rendered partially.
Each declared service dependency is reported as resolved or unresolved against
what the workspace declares, using core's own binding rules for runnables
(endpoints match by name, because that is all a runnable's wire form carries)
— reachability and credential resolution belong to whoever installs and
launches a binding, not to this command. An unresolved
dependency is reported, not fatal: the command exits 0, and unattended callers
gate on `--json` and each dependency's `resolved` field.

### `codefly show network`

Show every service's endpoints with the deterministic native address each binds
to on a local run, and the dependency endpoints each consumes. Nothing is started.

```bash
codefly show network
codefly show network --naming-scope ci-42
codefly show network --json --env staging
codefly show network --json --env staging --rendered
```

`--json` adds each endpoint's `deployed_port`: its in-cluster port in the
environment `--env` names (default `local`, as `deploy gitops render`), the same
allocation the render emits. It depends on the environment: an external endpoint
that resolves to a public host gets no cluster port, and a service the
environment replaces with a managed one (`"managed": true`) has none at all, so
`deployed_port` is absent there. `native` is absent for an external endpoint.
Module generators read ports from here rather than declaring them.

```json
{
  "workspace": "acme",
  "naming_scope": "",
  "environment": "staging",
  "services": [
    {
      "service": "saas/accounts",
      "module": "saas",
      "name": "accounts",
      "endpoints": [
        {"name": "authority", "api": "grpc", "visibility": "private",
         "native": "localhost:28113", "deployed_port": 52893},
        {"name": "grpc", "api": "grpc", "visibility": "private",
         "native": "localhost:18883", "deployed_port": 9090}
      ],
      "dependencies": [{"service": "saas/store", "endpoints": ["tcp"]}]
    }
  ]
}
```

`module` is the name the workspace composes the module under, which the named
ports are hashed on: the same `authority` endpoint composed as `starterkit`
deploys on 6003. The text output, without `--json`, is unchanged and takes no
environment.

`--rendered` (with `--json`) adds each endpoint's `container_port`: the port its
pods listen on. The agent decides it when it renders, so it is not known before
a render and is read from the module's working render for `--env`,
`.codefly/renders/<env>/modules/<module>`
(recorded per service as `render`, relative to the workspace), exactly as
`deploy gitops render` reads it to check `spec.deployment.endpoint-ports`: the
`targetPort` of the rendered Service port that publishes the endpoint's
in-cluster port. A service whose module has no render, or whose render has no
unit for it (a managed service), carries no `render` and no `container_port`; an
endpoint no rendered Service publishes carries none either. A render for an
environment other than `--env` is an error. The render output itself is not
extended with a ports file: the manifests are the record, and this is its one
reader.

```json
{"name": "tcp", "api": "tcp", "visibility": "external",
 "native": "localhost:21422", "deployed_port": 80, "container_port": 5432}
```

### `codefly show fixtures`

List the fixtures the workspace's composed packages declare, with the principals
each one seeds.

```bash
codefly show fixtures
codefly show fixtures --json
```

A fixture names the state a composed host boots with under `CODEFLY__FIXTURE`,
so these are exactly the names [`codefly run solution --fixture`](#codefly-run-solution)
accepts. Each principal is reported by id, email and role — `role` is the lookup
key a solution test resolves an identity by, instead of hardcoding a seeded
login. Seed tokens are declared in the manifest but are not printed.

Fixtures are collected across every composed package and sorted by name. A module
that composes no package declares none and is skipped.

A package that cannot be read, and a name two packages both declare, are reported
as problems *after* the listing, and the command exits non-zero. The listing is
not suppressed: a collision is what you run this command to diagnose, so it names
what each package declares rather than withholding the data needed to act on it.
This command resolves each composed module in order to read its manifest, and
[materializes](#which-commands-materialize) a pinned module exactly as the run
path does when it is not materialized yet — into the module cache, with the
receipt and overlay entry written and gitignored — so this is not a purely
offline command the first time a pinned module is seen, and it writes
`codefly.local.yaml` on that first sight like every other materializing command.
A module that cannot be resolved is reported as a problem, not silently dropped
from the listing.

A name two packages declare *differently* is a collision. Identical declarations
of one name — what a package composed under two module references produces — name
one seed and are listed once.

---

## Setup

### `codefly init workspace [name]`

Create a new workspace in the current directory.

```bash
codefly init workspace my-project
codefly init workspace my-project --with-default  # Use default configuration
```

### `codefly login`

Authenticate with the codefly platform.

```bash
codefly login
```

### `codefly publish [patch|minor|major|beta]`

Release the repository in the current directory: bump its manifest version, land
the bump on `main` through a release pull request, then tag the commit `main`
ends up carrying and push the tag. One flow for every codefly-dev repository; the
mode is detected from the manifest present (`agent.codefly.yaml` → agent,
`version/info.codefly.yaml` → core, `pkg/cli/info.yaml` → cli,
`info.codefly.yaml` → standalone module).

```bash
codefly publish              # patch bump
codefly publish minor
codefly publish --dry-run    # show the plan, change nothing
```

Pre-flight is strict and aborts with no side effects: clean tree, on `main`, in
sync with `origin/main`, target tag free locally and remotely. Nothing is ever
pushed with `--force`. The repository it addresses on GitHub comes from `origin`
as git itself resolves it, so a `url.insteadOf` rewrite or a CI checkout, whose
remote carries a credential, is read as the repository it points at rather than
refused; any remote or git error publish prints has that credential masked
(`https://***@github.com/...`). A service-agent repository additionally runs release-grade
agent CI against the bumped version, then creates the GitHub release, uploads the
loader archives and SBOMs, and verifies each resolves through the install URL.
That final read uses the publisher's authenticated GitHub client through Core's
agent-download path, so private release archives are verified without requiring
public access. Asset-CDN requests do not receive the GitHub API credential.
Installing private agents needs a credential that can read the release:
`GITHUB_TOKEN`, else `GH_TOKEN`, else — when the CLI is the installer — the
developer's `gh` login for github.com. The login is read once per command
from `gh auth token --hostname github.com`'s output and is never logged. It is
not used if GitHub refuses it, so a revoked login still leaves public downloads
anonymous. A refusal names every source it tried.
A CI runner or hosted build has no login, so it still needs one of the two
variables; public agent downloads work without any.
A module-agent repository publishes only the immutable Git tag. If the release
pull request merged but the tag push failed, re-run: the untagged release commit
is recognised and finished rather than bumped again.

A module agent's release carries its version everywhere the module states one.
In a module repository (`agent.codefly.yaml` with `kind: codefly:module`) the
release commit also:

- sets the top-level `version:` of every `service.codefly.yaml` the
  repository's workspace composes — the value Codefly hands each service as
  `CODEFLY__SERVICE_VERSION`, so a released module's services report the
  module's version on `/version`, in a run plan and in producer ids, instead of
  `0.0.0`;
- sets the `version:` of each composed module's `module.package.codefly.yaml`,
  the version core resolves a verified package from (GitHub release
  `v<package version>`);
- regenerates that module's API catalog (`contracts/api/catalog.codefly.json`)
  and its derived runnables (`contracts/runnables/`) at the released version,
  through the generators that wrote them: the catalog is re-emitted by `generate
  contracts`' writer over the endpoints it records, after the committed
  contract files are verified against it, and the runnables are derived again
  in full. A catalog that no longer matches its contract files is refused —
  run `codefly generate contracts` and commit it first.

The services and modules are found through `workspace.codefly.yaml` and each
`module.codefly.yaml` — never by searching the tree, so a fixture workspace
elsewhere in the repository is not touched, and never through the machine-local
`codefly.local.yaml`, so a developer's local `path:` override does not change
what is released. A pinned module reference (one with a `source`, `module` or
`version`) is released from its own repository and is skipped.
`agent.codefly.yaml` stays the one place the version is decided: nobody edits a
service's or a package's `version:` by hand, and the release refuses a merged
`main` where any manifest disagrees with the tag. A manifest already carrying a
version past the release is refused rather than moved backwards (release with
`minor` or `major` to reach it), a composed service or package with no
`version:` is refused at pre-flight, and `--dry-run` lists every manifest it
would set and every path it would regenerate.

Releasing does not update what the repository *pins*. Move a dependency first —
`codefly agent deps --dir <agent> --pin vX.Y.Z` for an agent's Core pin,
`go get github.com/codefly-dev/core@vX.Y.Z && go mod tidy` in the CLI — commit
that on `main`, and then publish. See
[docs/runbooks/release-the-fleet.md](runbooks/release-the-fleet.md) for the order.

#### Releasing from GitHub instead of a laptop

A release does not need a laptop that stays open. An agent repository adds one
caller workflow, `.github/workflows/publish.yml`, that runs the reusable
[`publish-agent.yml`](../.github/workflows/publish-agent.yml) from this
repository:

```yaml
on: {workflow_dispatch: {inputs: {bump: {type: choice, options: [patch, minor, major], default: patch}}}}
jobs:
  publish:
    uses: codefly-dev/cli/.github/workflows/publish-agent.yml@vX.Y.Z
    with: {bump: "${{ inputs.bump }}", codefly-version: vX.Y.Z}
    secrets: {release-token: "${{ secrets.GH_PAT }}"}
```

The job refuses anything but `main`, installs the pinned CLI release on an
`ubuntu-latest` runner after verifying `checksums.txt` against its signature and
the pinned release certificate, and runs `codefly publish <bump> --ci` on the
runner's Docker. Pin `codefly-version` (and the `@vX.Y.Z` ref) to a release
that carries `--ci`.

`release-token` is required: GitHub starts no workflow for a push, pull request
or tag made with a workflow's own `GITHUB_TOKEN`, so the release pull request
would never get the CI `publish` waits on, and the tag would never start the
repository's own release workflow. Pass a GitHub App installation token or a
PAT with contents and pull-requests write on the repository.

Fire it with one click in the Actions tab, with
`gh workflow run publish.yml -R <owner>/<repo> -f bump=patch`, or from the
repository checkout:

```bash
codefly publish --remote              # dispatch on main, print the run URL, return
codefly publish minor --remote --wait # follow the run to its conclusion
codefly publish --remote --workflow release-agent.yml   # a differently named caller
```

`--remote` accepts `patch`, `minor` or `major`; a beta is cut locally.

`--ci` (on by default when `CI=true`) is what makes the flow runner-safe, and
works on any CI system:

- the release commit and tag are made as `github-actions[bot]` when git has no
  identity, with commit and tag signing off. `main` still receives the commit
  GitHub creates and signs when it squash-merges the release pull request; the
  annotated tag naming it is unsigned. A release that must sign its tag refuses
  CI mode rather than drop the signature.
- when no CI at all registers on the release pull request, the merged commit,
  or — for `release.owner: workflow` — the tag, within 10 minutes, the release
  fails and says why, instead of waiting out its whole budget. This check is on
  outside CI mode too.

Independently of `--ci`, a service agent whose `release.owner` is `workflow`
no longer needs a darwin/arm64 host: its own release workflow builds and
uploads every loader platform, and `publish` verifies those archives against
the checksums that workflow published. Release-grade agent CI still runs on the
publishing host, so on a linux/amd64 runner that qualification is the
linux/amd64 build only. An agent with `release.owner: cli` uploads the archives
itself and still requires a host that builds every platform.

Both publication owners verify the published archive bytes before reporting
success. CLI-owned uploads also stage deterministic checksums and refuse changed
existing assets before uploading anything. The final reachability check uses
installer credentials, independently of the publishing login. See
[publication verification](publish-verification.md).

Module releases also carry their tracked generated client versions through the
existing release transaction; stale clients must be regenerated first. See
[generated client versions](publish-client-versions.md) for single-source and
aggregate behavior.

### `codefly publish all [patch|minor|major]`

Discover every git repository under the workspace that carries a codefly
manifest and run the same flow on each, in dependency order: core → cli →
standalone modules → agents.

```bash
codefly publish all              # patch-bump every repository
codefly publish all --dry-run    # print the full plan, change nothing
codefly publish all --root DIR   # workspace root (default: nearest go.work, else cwd)
codefly publish all --remote     # release each repository on GitHub, in order
```

With `--remote`, nothing is built or pushed from this machine. Every
repository must carry the caller workflow above (`--workflow` names it;
default `publish.yml`), which is checked for all of them before the first
dispatch. Each release is then dispatched in dependency order and must conclude
successfully before the next repository's is dispatched, so a consumer is never
released against a dependency that did not ship. The machine running it must
stay up for the whole sequence; a single `codefly publish --remote` does not.

The run is atomic at the pre-flight boundary: every repository is validated
first and any failure aborts before a single tag is pushed. Publication then
proceeds sequentially and stops at the first real failure, reporting what already
shipped. It sweeps *every* manifest-bearing repository under the root — use
per-repository `codefly publish` when only some of the fleet should move.

### `codefly publish re-tag`

Move the current manifest tag to `HEAD` without rewriting `main`. For a release
whose tag landed on the wrong commit; it never force-pushes `main`.

### `codefly publish dev`

Publish an agent build **for iteration**, without a release. Run it in an agent
repository on any branch:

```bash
codefly publish dev                 # build HEAD and publish it as a dev build
codefly publish dev --dry-run       # print the dev version, build and publish nothing
codefly publish dev --allow-dirty   # publish the working tree with uncommitted changes
```

A dev build is built exactly as `codefly publish` builds a release
(release-grade `codefly agent ci`, the same loader archives and SBOMs) but is
published under a **non-semantic dev version** derived from the commit:

```text
<current-version>-dev.<12-char-sha>     e.g. 0.1.47-dev.abc123def456
```

It is a semver prerelease, so every resolver parses it, and semver ranks it
*below* the release it was built from (`0.1.47-dev.… < 0.1.47`): a dev build
can never collide with or outrank a real release. Nothing is bumped —
`agent.codefly.yaml` keeps its version (the build sees the dev version only
while it runs), no release pull request is opened, `main` is never touched.
The only ref created is the tag `v<dev-version>` at `HEAD`, and the assets go
where release assets go, as a GitHub **prerelease that is never marked Latest**
— so `version: latest` never resolves to a dev build.

- A dirty tree is refused unless `--allow-dirty`. Published assets are
  immutable, so publishing different bytes again under the same commit is
  refused; commit to get a new dev version.
- An agent whose releases a workflow publishes (`release.owner: workflow`) is
  built by that workflow from the pushed tag. `--allow-dirty` is refused for
  it, and its `.goreleaser.yaml` must set `release: {prerelease: auto}` so the
  dev tag is published as a prerelease — the command refuses before pushing
  anything otherwise, and checks the published release is a prerelease after.

The command prints the exact spelling to consume the build with. Either override
the agent for the whole workspace (`workspace.codefly.yaml`):

```yaml
agent-overrides:
  codefly.dev/go-grpc: 0.1.47-dev.abc123def456
```

or pin one service's `agent.version` in its `service.codefly.yaml`. Both are
written by a command rather than by hand — `codefly update workspace
--agent-override <publisher>/<name>=<version>` and `codefly update service
<service> --agent-version <version>` (see [`codefly update`](#codefly-update)).

**Which of the two survives a merge.** `codefly ci prerelease` refuses a dev version in a
service's `agent.version` on the default branch, because a tag cut from that branch would ship a
module pinning an unreleased agent — which is exactly what `module-starterkit` v0.0.85 and
`module-runtime` v0.1.5 did. Use a service pin on a branch, for as long as the branch lives. The
committed route is the workspace-wide `agent-overrides` entry **with a label**: a comment naming
the issue it stands in for. Even that is refused by `codefly ci prerelease --release`, so a dev
build cannot survive into a tag. See [prerelease-gate.md](prerelease-gate.md).
`codefly agent list` reports such a pin as `dev build of <release>`, not as
behind that release: it was built on top of it.
`codefly doctor workspace` warns (`agent_dev_build`) about every service running
a dev build. Dev builds are for iteration only: `codefly publish patch` remains
the release path, and a workspace should pin the released version before it
ships.

### `codefly publish library <name>`

Publish a workspace library's language exports (`codefly add library`) to the durable stores configured under the workspace's `libraries.publish` block — a GitHub repository tagged at the version for `go`/`python`, an npm-compatible registry for `typescript`. Published versions are immutable: an identical retry adopts the existing version, while different bytes require a version bump.
A publish never creates a repository on its own. Pass `--create-missing-repository` to let it, and the repository is **private** unless you also pass `--public-repository` (which requires `--create-missing-repository`: an existing repository's visibility is never changed by a publish). Both are deliberate: a generated client's bindings carry every message in its contract, not only the services its facade exposes, so a public repository discloses a module's whole surface. Where a library may be published, and whether that destination is public, is an infrastructure fact — prefer taking it from the platform's coordinate contract over hardcoding it.

`--create-missing-repository` needs a GitHub credential with repository-creation scope (`GITHUB_TOKEN`, or `gh auth login`); without one the publish fails naming what is missing rather than silently skipping the creation. When the repository it publishes into is private, the reported install hint carries `GOPRIVATE` for the owner's namespace, because a bare `go get` resolves through the public module proxy and cannot see a private repository. If the repository already exists and is public while a private one was requested, the publish proceeds and warns: its visibility is not a publish's to rewrite.

```bash
codefly publish library signkit --dry-run           # show what would be published, touch nothing
codefly publish library signkit --version 1.2.0
codefly publish library signkit --language go,python
```

Configure `workspace.codefly.yaml`:

```yaml
libraries:
  publish:
    go: {owner: codefly-dev}                                              # github.com/<owner>/<name>-go
    typescript: {registry: https://npm.pkg.github.com, scope: "@codefly-dev"}
    python: {owner: codefly-dev}                                          # github.com/<owner>/<name>-python
```

Publish credentials (`GITHUB_TOKEN`/`GH_TOKEN` or `gh auth token`; `NPM_TOKEN`/`NODE_AUTH_TOKEN` or, for `npm.pkg.github.com`, `gh auth token`) belong in release CI, never in a runtime.

If a language export publishes and a later one in the same run fails, the command stops and reports which languages already published — those versions are immutable and are never rolled back.

### `codefly publish clients [module]`

Generate and publish a client library for every API contract the module's `interface:` block exports (`codefly generate contracts`), in every language the contract kind supports — `go`, `typescript` and `python` for protobuf, `go` and `typescript` for OpenAPI. Each endpoint becomes one codefly library named `<module>-<service>-<endpoint>-client`, so two contract endpoints on one service never contend for the same immutable package version. Libraries are generated from the committed package contract and proto sources and published at the **module package version** through the workspace's `libraries.publish` stores. This is how a module's consumers — other modules, solutions — get its client: an immutable published handle, never a vendored copy of generated code.

```bash
codefly publish clients starterkit --dry-run          # plan + identities; no toolchain, no network
codefly publish clients starterkit --check            # CI gate: every client of this version is recorded as published
codefly publish clients starterkit                    # generate (Docker) and publish what is still missing
codefly publish clients starterkit --language go      # one language only
codefly publish clients starterkit --output ./libraries   # keep the generated libraries instead of a temp dir
```

Like `publish library`, this creates no repository unless `--create-missing-repository` is passed, and creates a private one unless `--public-repository` is passed as well. Publishing is not required to consume a module's clients: a Codefly workspace carries the proto companion the CLI pin resolves, so `generate client` reproduces them from the module package's contract, and a per-language SDK repository that carries the generated tree distributes them under its own tag.

An endpoint shapes its clients in the optional, publish-owned `clients.codefly.yaml`. Keeping this policy outside `module.codefly.yaml` prevents synchronization of the generated `interface:` block from replacing it. The schema and endpoint identity are required; every policy field is optional, and unknown fields are rejected:

```yaml
schema: codefly/module-clients-config/v1
endpoints:
  - service: accounts
    endpoint: connect
    languages: [go, typescript]                 # default: every language the contract kind supports
    services: [AuditService, WebhookService]    # facade subset (protobuf only); default: the whole contract
    publish: false                              # opt this endpoint out
```

`services:` decides what a consumer can reach through the facade; the bindings still carry the full contract, and a TypeScript `_pb` module is one proto file, so keep a service that must not ship in its own `.proto`.

`contracts/clients.codefly.json` records, for the current package version, every published export (library, language, import path, ref/digest, install hint). It is written immediately after each language publishes — published versions are immutable, so a partial failure is checkpointed before the next language starts — and it must be committed. Concurrent publishing commands for one module are serialized. If a process exits after a GitHub tag lands but before the checkpoint, the retry adopts the tag only when its content digest is identical. Its rules:

- Same package version, same endpoint, contract digest, facade selection, store identity and complete publication evidence → skipped.
- Same package version with a different endpoint, contract digest, or facade selection → refused: generation inputs moved without a release; bump `version:` in `module.package.codefly.yaml` first (a bump starts the manifest over; the stores keep the history).
- `--check` validates the complete recorded identities and evidence offline and is the gate release CI should run after publishing.

The exported package is the published unit: before generating, the command requires `module.package.codefly.yaml`, the catalog, and every committed contract artifact to agree on package identity, version, path, and digest. Run `codefly generate contracts` and commit first when that validation fails. Go and Python publish into `github.com/<owner>/<name>-go|-python`; TypeScript publishes `<scope>/<name>` to the configured npm registry.

### `codefly install library <name>@<constraint>`

Resolve the highest published version of a library export satisfying a semantic version constraint, via the store `codefly publish library` published it to, and print the durable install handle (import path, install command, ref, digest). With `--destination`, also runs the language's native install command there (`go get`, `npm install`, or `pip install`). It never vendors source — the registry decision is that consumers pin an immutable handle, not a local copy.

```bash
codefly install library signkit@^1.0.0 --language go
codefly install library signkit@^1.0.0 --language go --destination ./services/api
```

---

## Development

### `codefly agent`

Manage service agents (the gRPC plugin processes that implement service operations).

```bash
codefly agent info service --agent=<name>:<version>   # Show a service agent's reported capabilities
codefly agent info runnable --agent=<name>:<version>  # Show a runnable agent's reported capabilities
codefly agent install <name>[:<version>]              # Download a released agent (--kind=runnable for a language agent)
codefly agent generate [agent-name]  # Generate agent scaffolding
codefly agent build [agent-name]     # Build an agent binary
codefly agent ci                     # Run source, release, generated-service, and drift gates
codefly agent deps --pin vX.Y.Z      # Pin Core across root, base and generated factory locks
codefly agent deps --pin vX.Y.Z --dependency github.com/codefly-dev/sdk-go@vA.B.C
```

`codefly agent release` gates a service-agent release, opens its version PR,
waits for a human merge, tags the merge commit and verifies published assets.
Before the `source` stage it queries GitHub check runs for the checkout's exact
HEAD SHA and matches them to a completed, successful CI workflow run in the
same repository. CI means a workflow named `ci` (case-insensitive) or stored at
`.github/workflows/ci.yml` or `.github/workflows/ci.yaml`. A passing individual
job alone does not attest a workflow.

With that attestation, local source tests are skipped; source preparation,
build, audit, conformance and drift checks still run. Without it (including an
API lookup failure), source tests run locally as usual. A checkout changed from
HEAD, including changes from `--pin`, also requires local tests.
`--no-attestation` forces the local run without querying CI:

```bash
codefly agent release --no-wait                # gate and open the version PR
codefly agent release --no-attestation        # force local source tests
```

A tag whose own release run failed for a reason no re-run can fix never
publishes, and a tag cannot be moved: the tagged commit itself is wrong (a
stale image lock, a manifest behind the tag). The command would otherwise wait
on that tag at every run. `--abandon <tag>` says it is lost and cuts the next
version instead:

```bash
codefly agent release --abandon v0.0.24        # v0.0.24 can never publish: release v0.0.25
```

It is refused unless the tag is the latest one, this command released it, it
shipped no asset, and every run its push started has ended without a success.
A run still in progress, or one that succeeded, means the asset may only be
late: run again without `--abandon` to wait for it. The abandoned tag stays as
it is; the release log names the failed run. Once the next version's release
PR is merged, the plain re-run that tags it does not wait on the abandoned tag.

The command prints the chosen source path and the location of
`release-report.json` in a temporary directory outside the checkout, retained
with `report.json` and CI artifacts even if CI fails. The release report
records `source.path` (`attested`, `local`, or `not-run` when an earlier stage
fails), the reason, and the attesting workflow name, run ID and full SHA when
present, alongside the full CI report. The version PR also records the source
path and attestation. Standalone `codefly agent ci` always runs source tests
locally.

`agent deps --dependency` is repeatable and requires `--pin`. It updates only
modules that already require the selected library, then verifies their standalone
builds and regenerates factory locks. After pinning, every owned module (root
and base fixtures; factory templates are byte copies of their base lock) must pass
`go mod tidy -diff` with `GOWORK=off` and no `GOFLAGS` — the tidy gate agent CI
runs — or the verb fails. Unknown selections, a failed build or an untidy lock
leave the original locks intact. Re-running `agent deps --pin` after a manual
`go get` is how to bring the locks back to tidy. See [the release runbook](runbooks/release-the-fleet.md).

`--kind` on `codefly agent install` selects the registered agent kind
(`service`, the default, or `runnable`). A runnable language agent is named by
its language and resolves to the `runnable-<language>` repository and executable
through the same machinery service agents use — the CLI has no per-language
branch.

```bash
codefly agent install python:0.0.1 --kind=runnable
codefly agent info runnable --agent=python:0.0.1
```

`codefly agent ci` is the provider-neutral agent-repository gate. It uses an
isolated Codefly home, builds the local agent, records binary and CycloneDX
hashes, runs the complete workspace CI gate against a conformance workspace, and
verifies that validation did not change the agent repository. The default
report/artifact directory is `.codefly/agent-ci`.

A polyglot source-tag repository whose root is not itself a language project
declares the exact in-repository source root and source agent instead of relying
on recursive extension detection:

```yaml
source:
  directory: modules/example/services/api/code
  agent: codefly.dev/go:0.0.49
```

The directory must remain inside the repository after symlink resolution, and
an omitted agent version resolves `latest`. Source tests, packaging, and audit
all use that selection, checking compatibility from the running agent rather
than its release. Self-hosted packagers declare `source.agent: self` and their
own bootstrap command; see [runtime agent compatibility](agent-compatibility.md).

Conformance defaults to scaffolding a fresh service through `Builder.Create`.
Attach-only generic agents whose `Builder.Create` intentionally declines to
generate a project template (for example `codefly.dev/python`), or agents whose
conformance needs a complete dependency graph, declare an
attach-existing-source conformance mode in `agent.codefly.yaml` and ship a
fixture workspace instead:

```yaml
conformance:
  mode: attach-existing-source
  fixture: ./conformance/fixture   # a Codefly workspace whose service pins the agent at version: latest
```

CI copies that fixture out of the repository and runs the Code/Runtime/Tooling
gate against it. A malformed declaration or a fixture missing
`workspace.codefly.yaml` fails the conformance stage rather than skipping it.
The candidate uses `latest` or its exact version in that fixture. Other service
agents require exact canonical release versions and are installed through
`codefly agent install` into the isolated conformance home before the gate.
An operator's installed agents cannot satisfy or override those fixture pins.

Runnable agents must declare `conformance.mode: runnable-create` or
`runnable-package`, plus `conformance.handler` (a relative handler filename).
Both modes create a fresh Runnable through the exact built candidate in the
isolated home. Package mode additionally runs `build runnable`, including its
archive and descriptor verification. No language name selects a mode. Publishing
a Runnable never passes `--skip-conformance`; source-only generation is not
evidence of native packaging or invocation support.

Toolbox agents declare `conformance.mode: toolbox-session` and a fixture naming
the operations the host must serve and the one it must refuse:

```yaml
conformance:
  mode: toolbox-session
  fixture: ./conformance/operations.yaml
```

```yaml
# conformance/operations.yaml
operations:
  - name: describe-identity
    tool: git.status            # a tool toolbox.codefly.yaml declares
    arguments:
      path: .
  - name: refused-write
    tool: git.commit
    denied: true                # the host policy must refuse this one
```

CI launches the installed artifact through Core's toolbox session under the
sandbox and permission ceiling its own `toolbox.codefly.yaml` declares. The host
owns the principal, the policy decision point and the session scope; the owner
owns the operations. Because production admission requires a non-empty sandbox
declaration, and Core refuses to launch a sandbox-declaring plugin with no
enforcing backend, a toolbox release must be qualified on a host that has one —
`bwrap` on Linux, `sandbox-exec` (built in) on macOS. On a host without it the
stage fails rather than qualifying the artifact unconfined. A declared permission the running binary does not serve, an
operation naming a tool it does not advertise, a refusal the host served, a
refusal that reached the plugin, or a session that does not release its process
fails the stage. A declared permission is read with Core's own matcher, so a
wildcard ceiling such as `git.*` is qualified the way catalog admission reads
it.

Every fixture must declare at least one operation the host serves **and** at
least one it refuses: a release qualified only on its success path has not
shown that its permission boundary does anything. One tool cannot be both, since
the policy decision point is keyed by tool rather than by operation name.

Provider agents declare `conformance.mode: provider-requests` and a fixture
naming the requests their `provider.codefly.yaml` packages:

```yaml
conformance:
  mode: provider-requests
  fixture: ./conformance/operations.yaml
```

```yaml
# conformance/operations.yaml
operations:
  - name: create-account
    request: account.create     # a request descriptor the manifest packages
    body:
      name: conformance
  - name: observe-account
    request: account.observe
    path_parameters:
      account_id: acct_0001
```

CI first starts the built provider through the agent loader and holds the
runtime catalog it advertises to the reviewed manifest: a release that does not
start, does not serve the provider protocol, or implements requests and resource
actions its manifest does not package fails before any operation runs.

CI then composes each declared operation into the request the host would plan for it
and runs it through the real provider broker, delivering from a sealed cassette
rather than the network. Every admission check a live call makes therefore runs:
descriptor packaging and digest, the read-only rule, the budget, origin
admission, request binding (method, remote-id path parameters, query and body
allowlists, ownership binding), checkpoint ordering, credential injection and
the byte budget — with no request to the provider's upstream API. A declared
operation carrying a field its descriptor does not allow fails here, as it would
at runtime. Each operation is additionally probed with a tampered descriptor
digest, and a mutating one in a read-only context; both must be refused. The
idempotency key and response-policy digest are host-owned constants: the
protocol requires them to be present and stable, not to match a value only a
live coordinator can compute.

Both declarations are required even when a run passes `--skip-conformance`: a
release with no suite to run has nothing to waive.

```bash
codefly agent ci
codefly agent ci --format json --output .artifacts/codefly-agent
codefly agent ci --native-only --skip-audit       # Explicit local audit waiver
codefly agent ci --skip-conformance               # Source/build/drift debugging only
```

### `codefly generate`

Generate client code from service APIs. When generating a Go client, Codefly reads the library’s existing `go/go.mod`. If an imported proto declares a `go_package` provided by a required module, Codefly uses that module’s bindings. Declare the dependency there when another SDK in the same process already provides the messages.

For a Python client of an endpoint that serves multiple protobuf packages, the generator reads the published proto source set alongside the catalog. The generated facade includes the selected services' request and response types across those packages. Files used only for custom options are omitted from the Python bindings.

```bash
codefly generate client --from billing/api/grpc --language go --output libraries/billing-api-client  # A codefly library from a live local service
codefly generate client --from package:codefly/starterkit@0.1.0 --language go,typescript --services AuditService  # From a composed module package's contract
codefly generate client --from contracts:module-starterkit/contracts/api --language python --no-facade  # From a `generate contracts` export, bindings only
codefly generate proto --proto ../proto --output ./generated                             # Generate code from local proto files, in the proto companion
codefly generate contracts starterkit                                                  # Export a module's interface endpoints as API contracts
codefly generate contracts starterkit --check                                          # CI drift gate: fail if the on-disk catalog is stale
codefly generate runnables documents                                                     # Derive a Runnable package, and so a tool, per method served behind the hop
codefly generate runnables documents --check                                             # CI drift gate: fail if the derived packages are stale
codefly generate runnable-bindings --env staging                                         # Bind every derived operation to its owner endpoint as the environment resolves it
```

**`generate proto` flags:**

| Flag | Description |
|------|-------------|
| `--proto` | Path to proto directory |
| `--output` | Output directory for generated code |
| `--path` | Limit generation to a proto-relative path (repeatable) |
| `--template` | Generation template, relative to `--output` or absolute (default: `--proto`/`buf.gen.yaml`) |
| `--local` | Select `--output`/`buf.gen.local.yaml`; plugins still run inside the pinned companion |

When a v2 template declares `inputs`, Buf uses those inputs and their `paths`
and `exclude_paths`; Codefly does not replace them with `--proto`. Without
template inputs, `--proto` supplies the input. Relative template inputs resolve
against the template's directory and must be visible within the companion's
mount. Explicit `--path` follows Buf's behavior: it overrides each input's
`paths`, rather than intersecting with that list. Omit it to retain the
template's selection.

buf resolves each `out` in the template against the template's directory, inside
the companion. The companion therefore mounts the nearest common ancestor of
`--proto`, `--output`, the template's directory and **every** `out` the template
declares, so a template whose outputs sit beside the proto directory
(`out: ../code/pkg/gen`, `out: ../openapi` — the go-grpc service layout)
regenerates on the host. An `out` that escapes the workspace owning `--proto`
(outside a workspace: the directory `--proto`, `--output` and the template share)
is refused, as is an absolute `out`, which names a path the companion cannot see.
That escape test resolves symlinks on both sides: a lexical one is bypassed by a
symlinked component in the output's own path — `out: ../link/gen` where `link`
points outside the workspace reads as inside it — and everything anchored on
that conclusion, publication and `clean: true` included, would then act outside
the boundary the caller was promised. Only existing components can be symlinks,
so an output buf has yet to create is resolved as far as it exists.

**The output validation contract: generation is staged.** buf *syncs* an output
tree rather than rewriting it — it compares the bytes it generated against what
is already under each `out` and writes only the files that are new or
different, and with `clean: true` it additionally prunes what it no longer
generates while still leaving byte-identical files untouched. So nothing
observable about the output tree after a run separates "the generator emitted
exactly what was already there" from "the generator emitted nothing" or "the
generation never reached the host", and a file that was already on disk is not
evidence that the run produced it.

So buf generates into a staging tree, through a derived template that redirects
every `out` into it, and **the CLI publishes to the declared outputs**. The
caller's template is otherwise unchanged — same plugins, options, managed-mode
block and version — and buf's own `--output` cannot be used for this: it is
prepended to each `out`, so `out: ../code/pkg/gen` under `-o /stage` resolves
straight back out of the staging directory.

**The companion runs as the invoking host UID/GID**, the way contract
generation already does, so everything it writes under a bind mount — the
staging tree it generates into, and the formatted Go it hands back — belongs to
the caller. This is load-bearing rather than cosmetic: buf creates its output
directories `0700`, and on Linux a bind mount preserves the identity that
created a file, so a companion running as root emits a tree the invoking user
can neither inspect nor remove. Publication then fails on the generator's own
output (`cannot inspect what was generated ... permission denied`), and the
staging cleanup fails after it. Desktop Docker maps container ownership onto
the host user, which is why this surfaces only on Linux, typically in CI.
Consumers need no `sudo`, `chmod` or other permission-repair step; the proto
companion sets `HOME=/tmp` precisely so it runs as an arbitrary UID.

The staging tree is created fresh for each run under the codefly home
(`~/.codefly/generate-proto/`, or `$CODEFLY_HOME`) and bind-mounted separately
from the generation mount, for two reasons. It must be **empty**, or a leftover
could supply files the run never generated — the whole point of staging — so it
is created exclusively rather than reused. And it must sit where no `out` can
name it: an `out` can resolve to the generation mount's own root (`out: .` in a
template that is its own output directory), and `clean: true` over that would
delete the staging tree along with the output, destroying the evidence
publication reads. (A `clean` that is nonetheless handed a staging tree inside
an output leaves it alone rather than deleting its own evidence, and an output
that *is* the staging tree is refused.)

The staged tree is what the run emitted, which makes each question separately
answerable:

- **A generation that emitted no file fails**, and the refusal is decided from
  staging before anything is published, so the declared outputs are left
  exactly as they were found — including under `clean: true`, which never gets
  to empty a tree on behalf of a generator that produced nothing.
- **An unchanged replay publishes byte-identical content** and succeeds. A file
  whose bytes are already on disk is left untouched, so content *and*
  modification times are unchanged, which is what a CI drift gate
  (`git diff --exit-code` over the generated tree) reads.
- **Generation into a tree the host cannot see is no longer possible**, because
  buf no longer writes the output. A staging directory the companion does not
  share with the host is caught before generation by a probe the host writes
  and the companion deletes — which also catches a mount that reads but
  discards writes, where the command exits 0 and the probe survives.
- **Publication adds and overwrites; it does not prune.** An `out` may be a
  broad source root holding handwritten files beside generated ones, and a
  generator that stops emitting a file leaves the old one in place, exactly as
  buf does. `clean: true` is the caller asking for the opposite and replaces
  the output with what the run emitted. One plugin with nothing to emit for a
  given input — openapiv2 over a contract carrying no REST annotations — is not
  a failed generation and does not disturb that output.
- **Under `clean: true`, every destination is cleaned before anything is
  published.** Outputs nest: a plugin writing `nested/x.ts` into the tree for
  `out: gen` publishes it to the path `out: gen/nested` owns, so cleaning each
  output just before copying it would delete what a sibling had already
  published.
- **Publication cannot be redirected out of the boundary.** Every host
  mutation — the clean, the output directories, the files — goes through one
  `os.Root` anchored at the boundary above, so a directory in the published
  tree that is a symlink leaving it, or a symlinked component in an output's
  own path, is an error rather than a write to a path no `out` names.
  Resolving the outputs up front establishes that they are inside the
  boundary; anchoring the writes there keeps it true, which a check alone
  cannot — a symlink swapped in between the check and the write would escape
  it, and `clean: true` deletes before it writes. A symlink that stays inside
  the boundary is still followed: that is the tree's own business.

The Go lane was never an exception to buf's sync; it only looked like one
because `goimports` runs after generation and leaves a shape buf never emits,
so the next run finds every Go file different. Publication is content-based, so
that churn no longer decides anything.

**Teardown is housekeeping, not generation.** The container `generate proto`
builds is created, driven once and thrown away: it is marked ephemeral and the
command projects the container-recovery ownership a later run's sweep matches,
so a container it cannot remove is left in exactly the state an interrupted
`generate` leaves, eligible for scoped recovery. A removal that fails is therefore
a **warning naming the container's immutable ID**, not a failed command: folding it in would
report a correct generation as a failed one, and a drift gate
(`codefly generate proto && git diff --exit-code`) cannot tell those apart. The
warning supplies a removal command using that ID. Recovery across naming scopes
requires a durable host identity; without one, only a matching scope can collect
the leftover. If the command could *not* project ownership — outside a workspace, an
unwritable home, which it already warns about — nothing will collect the
leftover, and the failure is then reported as the command's. A generation that
actually failed still fails, either way.

The removal deadlines themselves are Core's, fixed per Docker call in its own
fresh contexts, so nothing the CLI passes down shortens them. Measured idle on
the companion image with both of this command's mounts, stopping one of these
containers takes about the full SIGTERM grace — its paused PID 1 does not
handle the signal — and force-removing it is near-instant. Removal timeouts were
intermittent in local qualification; those idle timings do not establish why the
daemon sometimes exceeds its deadline. Raising that deadline is Core's call.

#### generate client

`codefly generate client` produces a **codefly library** — generated bindings plus
a generated facade — under `libraries/<name>/<language>/`, with a
`library.codefly.yaml` recording the contract it was generated from. It replaces
`generate grpc`/`generate openapi` (kept as hidden, deprecated aliases that print a
warning and delegate to `generate client --no-facade`), which produced loose files
with no caller and no way to detect drift.

| Flag | Description |
|------|-------------|
| `--from` | Required. Contract source: `module/service[/endpoint]` (a local workspace service), `package:<id>@<version>` (a composed module package), or `contracts:<dir>` (a `generate contracts` export) |
| `--language` | Required, repeatable or comma-separated: `go`, `typescript`, `python` |
| `--services` | Restrict the library to these protobuf services and the declarations they need (protobuf contracts only; see below) |
| `--endpoint` | Select an endpoint when `--from package:`/`contracts:` resolves to more than one: `service/endpoint` |
| `--name` | Library name (default `<module>-<service>-client`) |
| `--module-name` | Facade entry-point name (default: derived from the contract's proto package) |
| `--no-facade` | Bindings only |
| `--output` | Output directory (default `<workspace>/libraries/<name>`) |
| `--force` | Overwrite an existing library whose recorded contract digest differs |
| `--go-module` | Go module path for `go/` (default `github.com/codefly-dev/<name>-go`) |
| `--npm-scope` | npm package name for `typescript/` (default `@codefly-dev/<name>`) |

Re-running `generate client` for the same library regenerates in place when the
contract is unchanged (idempotent); it refuses to overwrite a library whose
recorded `sources[].contract-digest` differs, unless `--force` is given — the
digest is the drift signal between a library and the contract it was generated
from. `library.codefly.yaml` always carries a `sources:` list (one element for
`generate client`, one per aggregated contract for `sync solution-sdk` below) so
both commands share one schema.

The library's version — `library.codefly.yaml`'s `version:` and every package
manifest's (`package.json`, `pyproject.toml`) — is the producer's version, and a
regeneration never moves it backwards: a library already declaring a later
version (one a release stamped, or a local service still at `0.0.0`
regenerating a client published as `0.0.1`) keeps it, while `sources[].version`
records the producer's exactly; a producer behind the library's version (a
rolled-back pin) is warned about. A version that is not a semantic version — a
PEP 440 `0.3.0.post1` in `pyproject.toml` — is never rewritten, with a warning,
and a loose one (`1.2`, `v1.2.0`) is written in its normal form (`1.2.0`).
`generated-by.companion` names the proto companion that ran by tag and digest
(`ghcr.io/codefly-dev/proto:<tag>@sha256:…`): the digest the registry serves
for the tag, recorded only when the image Docker ran is that one. With no
Docker engine (the host's tools ran), or a companion built or retagged locally
(which the registry does not serve as it is), it is the tag alone and the
command says why — so a library regenerated on a machine without Docker
records the tag where one with Docker records the digest.

Every requested language is generated into scratch directories before anything
under the library is written. A run that fails in the proto companion (a
contract that does not compile, a buf dependency that does not resolve) leaves
the library exactly as it was: its contract, its generated tree and the files
written by hand beside them. Once every language has generated, the command
replaces only what it owns: `gen/`, `src/` and `_gen/`, and each facade (a Python
facade is recognised by its generated-code notice). Scaffold files are written
only when missing, except that a Python `pyproject.toml` gains any dependency its
bindings now need. A Go library is compiled after it is written, so a library
that generates but does not build is left in place with the build error reported.

`--from module/service[/endpoint]` loads the service's Builder to build a
one-entry contract in memory (the same way `generate contracts` does) and
generates from the service's own proto sources. `--from package:`/`contracts:`
read an already-persisted contract (a `contract.binpb`/`openapi.json` plus
catalog entry) and generate from its descriptor bytes.

`--services` narrows the whole library, from any source, before anything is
generated. The contract it persists under `contract/` keeps the named services
and the declarations they reach: their methods' messages and, transitively,
every message and enum those name (a nested type keeps the top-level message
holding it), and every extension of a kept message. A file defining a custom
option those declarations set — on any element, extension ranges included, or
nested inside another option's value — is kept whole, as is a shared upstream
file (`google/protobuf`, `google/api`, `google/rpc`, `google/type`,
`buf/validate`). No other service is declared anywhere, so the catalog, the
manifest's `sources[].services`, the bindings and the facade of every language
carry the named services alone. The catalog's digest is the persisted
(narrowed) contract's; `sources[].contract-digest` stays the producer's, the
same digest `publish clients` records, so it keeps identifying the contract the
library was generated from: changing `--services` regenerates in place, and only
a new producer contract needs `--force`. A name the contract does not declare is
refused, naming the services it does declare. Narrowing is deterministic, so
regenerating a library reproduces it byte for byte. A library generated from a
local source with `--services` is generated from the narrowed descriptor set
rather than the proto sources. When `sync solution-sdk` aggregates several
contracts into one library, each entry persists its own narrowed contract, while
the bindings are generated from the closure of every entry at once, so a file
two entries carry is generated the same for both; an entry naming no services
keeps its whole contract, and two entries carrying different versions of one
file are refused, naming the file and both entries.

TypeScript's generated entry point (`src/index.ts`) has three parts. Each facade
is re-exported flat under the name its plugin gives it (`accounts`,
`AccountsClient`). Each proto package is one namespace named from the package —
its components joined by `_`, an underscore inside a component doubled, and
`_pb` appended — so `saas.accounts.v1` is `saas_accounts_v1_pb` and `a_b.v1`
(`a__b_v1_pb`) stays distinct from `a.b_v1` (`a_b__v1_pb`); moving a message
between files of one package renames nothing. Every name only one package
declares is also re-exported flat, so `import { Installation, AuditService }`
keeps working. A name two packages declare (protobuf keeps names unique within a
package, not across the dependency graph) is not exported flat: a comment at the
top of the entry point lists it with each namespace that reaches it, for example
`codefly_base_v1_pb.WorkContextV1` and `host_authority_v1_pb.WorkContextV1`.
Generation refuses, naming both, when two facades or package-less files would
claim one name, since nothing else would reach either. The package barrels live
in `src/packages/<package>.ts`. The scaffolded `package.json` exports only `.`,
so the entry point is a package consumer's only way in; paths under `src/gen/`
are reachable only from inside the library.

##### Library layout

```
libraries/starterkit-accounts-client/
  library.codefly.yaml
  contract/
    catalog.codefly.json         # the endpoint's catalog entry (narrowed with --services)
    contract.binpb | openapi.json
  go/        go.mod, gen/…, accounts_facade.pb.go
  typescript/ package.json, tsconfig.json, src/index.ts, src/packages/…, src/gen/…, src/accounts_facade.ts
  python/    pyproject.toml, <pkg>/_gen/…, <pkg>/accounts.py
```

The TypeScript library is an ESM package whose root resolves to `dist/index.js`
(types `dist/index.d.ts`). `src/index.ts` is generated output, rewritten on
every run: a barrel re-exporting every facade and every generated binding
(shaped as above), so the package name alone reaches every client and message
schema. The scaffold (`package.json`, `tsconfig.json`) is written once and
declares a `typescript` dev dependency and a `build` script (`tsc -p
tsconfig.json`) that produces `dist/` — the only directory, with the README,
that the package ships.

The Python package root is not a purely generated directory either. A run
replaces `<pkg>/_gen/` whole and, at the root, only the files a protoc plugin's
generated-code notice says it wrote — the facade (whose docstring reads
`generated by protoc-gen-codefly-facade-python from <package>; do not edit`),
including a stale one an earlier `--module-name` left, or a file opening with
`# Code generated by protoc-gen-<name>. DO NOT EDIT.`. Every other root file —
a hand-written reader beside the facade, a helper the package exports,
`__init__.py` — is the developer's and survives regeneration byte for byte. The
notice is read from the file's leading comments and docstring only.

Use `codefly sync library-dependencies` to link a generated library into a
service locally, and `codefly publish library <name>` to distribute it.

Generation runs buf inside the `proto` companion image; Docker must be running.

#### generate contracts

`codefly generate contracts [module]` exports the API contract of every endpoint a
module's `interface` declares (`module.codefly.yaml`'s `interface:` block) into
`contracts/api` and writes `contracts/api/catalog.codefly.json`. gRPC and connect
endpoints get a serialized `FileDescriptorSet` (`contract.binpb`) plus a copy of
the service's proto sources; REST endpoints get their OpenAPI document
(`openapi.json`). An HTTP endpoint gets the OpenAPI document its service carries
at `openapi/api.swagger.json`, when it carries one, exported exactly as a REST
endpoint's is (no agent is loaded for it: an `http` endpoint reports no API
details). TCP and MCP endpoints have no machine-readable contract and are
skipped. When the module has a `module.package.codefly.yaml`, its
`services[*].api-contracts` are updated to match.

For a backend that serves no application routes, publish a Swagger 2.0 or
OpenAPI 3.0/3.1 document with `info.title`, `info.version` and explicit
`"paths": {}`. Generation records `"routes": []` and the document digest.
Upgrade catalog readers first. Older Core versions reject empty route lists.
Omitting the document still leaves the backend without a published contract.

An HTTP endpoint's document is how a solution backend, which serves plain HTTP,
publishes its routes and what a call to each must hold: every operation's
`x-codefly-authority-policy` (an `authority.hop.v1.Policy` as JSON). The route
policy rows the authority applies, `"<VERB> <basePath><path>"`, are derived from
it exactly as from a REST module's contract, so the document describes the
routes as the backend serves them: no `basePath` when its paths already carry
the prefix the authority's edge forwards them on (`/v1/<id>/…`). A solution
built on solution-runtime-go renders it with `Server.InterfaceArtifact`, which
also emits the operation markers consumed by `generate runnables`.

An exported endpoint that carries no machine-readable contract is skipped with a
notice, never a failure: `tcp` and `mcp` endpoints, an `http` endpoint whose
service carries no OpenAPI document, a `connect` endpoint on a service with no
proto, and a `rest` endpoint with no OpenAPI document. An interface may export
such an endpoint so composed modules can reach it (a gateway's REST surface,
say); that export is reachability, not a contract.

For a restricted protobuf listener, publish a procedure inventory projected from
its runtime registration/routing tables. Configure it in the module's
CLI-owned `contracts.codefly.yaml`, alongside `module.codefly.yaml`:

```yaml
schema: codefly/module-contracts-config/v1
surfaces:
  accounts: generated/api-contract-surfaces.json
```

`surfaces` maps declared service names to JSON files relative to that service's
directory. This is publication configuration; the CLI does not read it from the
agent's `service.codefly.yaml` `spec:` map. Codefly consumes this inventory; it
does not generate it. The owner's routing generator must emit and check it.

The document maps endpoint names to Core's existing API catalog service records:

```json
{
  "connect": [{
    "name": "Worker", "fullName": "example.v1.Worker",
    "procedures": ["/example.v1.Worker/Apply", "/example.v1.Worker/Lookup"]
  }],
  "receipts": [{
    "name": "Worker", "fullName": "example.v1.Worker",
    "procedures": ["/example.v1.Worker/Lookup"]
  }]
}
```

This inventory describes all served methods, not just Runnable operations.
Produce it with the owner's routing artifacts; do not hand-maintain a second
list. Every exported protobuf endpoint needs an entry when the setting is used.
Unknown endpoints, fields, services, methods and duplicate procedures are
refused. The file must stay within the service directory. Descriptor bytes remain
complete and unchanged; the inventory supplies each catalog row's served
`services[].procedures`. A service exporting multiple protobuf endpoints must
supply the inventory, since copying a full descriptor to each cannot prove which
listener serves a method. A single endpoint keeps the full-descriptor default;
restricted single listeners must also supply their inventory.

A row may instead declare its service the protocol of an interface the module
publishes for OTHER modules to implement: `"interface":
"<publisher>/<name>@<version>"` with no procedures. Core then does not require a
listener of the module to serve it. The row must name a definition the module
publishes, `<module>/interfaces/<name>/interface.codefly.yaml`, at exactly that
version, and that definition must list the row's service
(`protobuf.package` + `.` + a `services[].name`); a row naming an unpublished
definition, another version, or a definition of another service is refused by
name. Such a row is not a service the endpoint serves: `--services`,
`clients.codefly.yaml` `services` and a solution's `consumes[].services` cannot
name it.

A declared inventory may serve several protobuf packages on one listener,
including implemented interfaces such as `host.authority.v1` alongside the
service's own API. Every service and procedure is validated against the complete
descriptor set, including imports. Unlisted imported/client services stay out
of the catalog. Single-package endpoints retain `package`; a multi-package
endpoint writes `package: ""`, with each `services[].fullName` carrying its own
package. Package manifests carry the same empty value. Contract evidence and
client selection use the explicit inventory. Policy delivery refuses a missing
catalog for a multi-package contract instead of silently selecting no methods.
Without an inventory, inference still requires one service-owned package; a
descriptor alone cannot prove which of several packages a listener serves.

Between them, the listeners of a service that share one descriptor serve every
method of every service they list, and of every service of the package they
name: the rule a verified module update holds the catalog to (Core's
`composition.ProtobufCoverage`). Generation and `--check` refuse an inventory
that leaves a method its descriptor serves to no listener, naming the method, so
a method added to a service without its inventory row fails where the inventory
is written, not when a composition that calls it is rendered.
`codefly doctor workspace` reads every composed module's committed catalog the
same way and warns (`contract_catalog_unserved_method`).

This input is a stopgap for the released Core/agent endpoint report. In Core
v0.18.0, `GrpcAPI.rpcs` is loaded from the service's shared proto, without
listener filtering, while Connect is reported as `HttpAPI` with no RPC list.
Neither can establish distinct restricted served sets today. An agent/Core
contract that reports each listener's complete set, including Connect and
explicit empty-versus-absent semantics, can replace this input.

After adopting this setting, regenerate contracts and runnables together. Older
catalogs may list the full surface on every endpoint; derivation cannot infer
runtime restrictions missing from the published catalog. For starterkit,
authority's source is `ModuleAuthorityProcedures`; Connect's source is its full
service registration catalog. The gateway route catalog alone omits internal
procedures and is not a complete listener inventory.

Generation builds and validates the endpoints, catalog, and package manifest in
a private staging directory. A reader can open the existing descriptor while
generation runs. Each replacement endpoint directory becomes visible in a single
filesystem operation. Concurrent generators for a module publish in order, and
a rejected generation leaves the previous export available. Files beside the
generated endpoints stay in place.

Run it before `module-package build`; the package carries the result. `--check`
is the CI drift gate.

| Flag | Description |
|------|-------------|
| `--output` | Output directory (default: `<module dir>/contracts/api`) |
| `--check` | Do not write; exit 1 if the on-disk catalog differs from what would be generated |
| `--format` | `text` (default) or `json`; `json` prints the catalog to stdout |

#### generate runnables

`codefly generate runnables [module]` derives a **SERVICE-facility Runnable
package** for every unary gRPC method a module's published contracts serve
behind the authority hop. Owners [publish tools separately](runnable.md#publish-agent-tools). A method that declares
its authority policy (`authority.hop.v1.policy`) needs nothing else: a policy
requiring only `read` and carrying no other actions derives a read-only operation that is safe to re-run and
carries no receipt (`recovery: RECOVERY_RECOMPUTE`); anything else derives a
mutation with `RECOVERY_RECEIPT`, attempted once — at-most-once until the SDK's
receipt guard follows the derivation, an uncertain outcome surfaced as
unknown. A receipt lookup (another operation's `lookup_method`, or
`Lookup<Op>` beside `<Op>`) is never derived. The tool's name and description are the method's name and
leading doc comment. The `codefly.runnable.v1.operation` option overrides
those defaults, and `codefly.runnable.v1.exclude` prevents derivation even for
workflows. The message descriptors say what the contract is,
spelled as the Connect wire carries it — JSON member names, 64-bit integers as
strings (core docs/runnable.md).

**A solution's routes derive the same way.** A solution is a module whose
backend serves its routes on an `http` endpoint and publishes them as one
OpenAPI document (Swagger 2.0, as solution-runtime-go writes it, or OpenAPI 3).
`generate runnables <solution>` walks that document and derives every route
marked `x-codefly-operation`, through the same writers, into the same tree and
index: one directory per route, named by its operationId (the route's words
when the document gives none). solution-runtime-go marks each read a backend
serves — a route whose `x-codefly-authority-policy` requires only `read` — with
the marker core derives from that policy (`runnable.RouteMarker`), so a `GET`
read becomes a read-only Runnable whose query parameters are its input, and a
mutation, which the runtime does not mark, becomes nothing. A marked route core
refuses (a `GET` that would mutate, a payload outside the profile) is named and
fails the command, as a method carrying the option does. No flag names a route.
A document that marks **no** route although some declare a policy requiring only
`read` is the signature of an artifact rendered by solution-runtime-go's
`InterfaceDocument` instead of `Server.InterfaceArtifact`, or by a runtime from
before the marker; each such read is listed as "not an operation", naming the
fix, rather than leaving an empty index in silence.

The run reports each operation with its origin (`option`, `default`, or
`marker` for a route) and effect, lists the methods left plain calls and why, and — when any operation
was derived by default — counts them, names the mutations, and points at
`codefly.runnable.v1.exclude`. A release name longer than 50 characters is
shortened deterministically to a stable prefix and an eight-digit digest, so
a long method name never fails generation.

The input is what `generate contracts` already wrote — each gRPC/connect
endpoint's served `services[].procedures` in the API catalog and its
`contract.binpb` — so run that first. A method is derived only when that endpoint
serves it and its descriptor declares an authority policy or carries the option.
A declared Lookup must also be served there; descriptor availability alone is
insufficient. Catalog procedures
absent from the endpoint's descriptor package are refused. No flag names a method.

```
contracts/runnables/
  index.json                                           one row per operation
  <service>/<endpoint>/<Method>/runnable-package.json  the canonical package
  <service>/<endpoint>/<Method>/operation.json         its policy and authority
  <service>/<endpoint>/<operationId>/...               the same, for a route
```

`runnable-package.json` is the canonical proto3 JSON core takes the package
digest over, so what a composition reads and what was hashed are the same
bytes. `operation.json` is kept beside it rather than inside it: policy and
authority are installed with a binding, and two installations of one contract
may differ in both. Required scope slots, the tool presentation and the recovery
are preserved in `operation.json`; generation does not select resource IDs. `index.json` is
what a composition reads to prepare bindings — identity, digest, full method,
input and output message names and
endpoint coordinates per row.

The tree is fully owned: a method that is no longer an operation or is no
longer served on an endpoint loses that endpoint's directory. Only the three
file names a generation produces are removed, and
only the directories that empties, so pointing `--output` at a directory this
command shares — `--output=contracts`, one word short of `contracts/runnables`
— never destroys what is beside it. A module with no marked method, and a
module that declares no `interface:` and so exports no endpoint at all, both
write an empty index rather than an error; a module that *does* declare an
interface but has no catalog is told to run `generate contracts` first.

A method derived by default that cannot be one — a stream, a policy requiring
nothing (`any_checked_caller`), a payload proto3 JSON cannot carry (`Any`, a
recursive message) — is listed as "not an operation" and stays a plain call; it
never fails the command. A method carrying the option that is a stream, has a
payload outside the profile, or that core refuses is named with its field path; the walk continues so an owner
fixing a contract sees the whole list, and the command then exits non-zero
**having written nothing**. A failing run leaves the tree exactly as it found
it: writing the methods that did derive would delete the refused one's
committed package, asserting the module no longer publishes an operation whose
payload the owner merely broke, and that deletion outlives the non-zero exit.

`--check` reports a refusal and any drift from the same run, rather than
returning the refusal and discarding the diff it already computed.

**Versioning is derived, never authored.** A module that declares a
`module.package.codefly.yaml` carries its release version; one that does not is
not packageable, so the contract's own digest stands in as
`0.0.0-contract-<digest12>`. The `contract-` prefix is load-bearing: a
prerelease identifier made only of digits may not carry a leading zero, so a
bare digest would spell an invalid semantic version for roughly one contract in
1400.
Either way the version's only job is to be a valid identity — a binding pins
the package **digest**, which is what a consumer actually agreed to.

Derived operations appear in `codefly list runnables`, `codefly show runnable`
and the MCP `list_runnables` tool, with facility `service` and a `source` of
`<service>/<endpoint>/<Method>`.

| Flag | Description |
|------|-------------|
| `--output` | Output directory (default: `<module dir>/contracts/runnables`) |
| `--check` | Do not write; exit 1 with a unified diff if the on-disk tree differs from what would be generated |

---

#### generate runnable-bindings

`codefly generate runnable-bindings [--env <env>] [--naming-scope <scope>]
[--call-endpoint <module>/<service>/<endpoint>] [--check]` prepares every
operation the workspace's modules derived (`contracts/runnables/index.json`).
Addresses resolve in the run's naming scope (`--naming-scope` as `codefly run`
reads it: omitted keeps the environment's, empty clears it). The environment's
`runnable-call-endpoint` sends every prepared call to a declared HTTP-based
endpoint — a composition's hop — while the operation, route, contract, digest
and policy stay the owner's; `--call-endpoint` overrides it for one invocation.
See [naming scope and a declared call
endpoint](runnable.md#naming-scope-and-a-declared-call-endpoint).
The existing environment declaration in `workspace.codefly.yaml` supplies both
endpoint facts and `runnable-scope-selections`: a map from output binding key to
a list of Core `ScopeSelection` messages. See [the selection YAML and refusal
rules](runnable.md#required-scope-slots-and-tool-exposure).

Core's `OperationSpec.ResolveScopeSlots` resolves each selection once, preserving
fixed scopes and adding the selected exact scopes. Missing selections name the
slot and configuration key; wildcards, overlapping kinds, undeclared slots and
unknown binding keys fail before output is written. An operation with fixed
scopes and no slots needs no selection. Only index entries with a
`published_tool` produce bindings with `tool_published: true`.

An environment that installs an operation for no resource answers its key with
an explicitly empty list, and that operation is **declined**: no binding is
prepared for it, its key is absent from the output, it receives no authority,
and every other operation still prepares. A base composition uses it for a slot
whose resources are created at runtime:

```yaml
environments:
  - name: local
    runnable-scope-selections:
      SAAS__ACCOUNTS_CONNECT_INVOKE_SOURCE_OPERATION: []
```

The output records each decline as a comment line naming the key and no
environment (the file is the configuration profile's, which several
environments may share), the command names it, and `codefly doctor workspace`
reports it as `runnable_binding_declined`. An absent key is still refused, a
null value is refused, and `[]` on an operation with no required scope slot or
on a key naming no derived operation is refused — by generation, and by the
doctor as `runnable_binding_decline_invalid`. See
[declining a binding](runnable.md#declining-a-binding-in-an-environment).

Each binding becomes one key in the workspace configuration group
`runnable-bindings`, at `configurations/<profile>/runnable-bindings.env`. The
key is `<MODULE>__<OPERATION>`, upper-cased with non-alphanumeric characters
replaced by underscores. Its value is Core's `codefly.runnable-prepared/v1`
JSON: owner operation coordinates, resolved call address and Connect/REST
route, bounded contract with its digest, and the concrete policy. No descriptor
set is delivered. A gRPC owner is called only over a Connect endpoint whose
published catalog row serves both the operation and its paired Lookup. Missing
membership and multiple matching Connect listeners are refused by name. A
directly published Connect operation uses its own endpoint with the same checks.
A legacy catalog exporting only gRPC must first export the called Connect
listener and regenerate contracts; a declared HTTP address alone is insufficient. Addresses are resolved as for a run or
render: native locally, in-cluster in a Kubernetes environment.

The derived name includes the service and endpoint. Moving an operation to a
different endpoint changes its binding/selection key: update the environment's
`runnable-scope-selections` and consumers, then regenerate. Old keys fail as
unused selections; authority is never transferred by guessing. An operation
published on two endpoints has two derived identities and separate selections.

A service that installs derived operations declares `runnable-bindings` as a
workspace configuration dependency and receives it like any other group. Run
the command after `generate runnables` in every module it binds, and after an
owner endpoint or scope selection changes. The output uses the environment's
first configuration profile; selections are specific to the named environment.

When no module derives an operation, no file is written (and an existing one
is removed). An **absent** `runnable-bindings` group is how an environment
prepares no runnable binding: a service that declares the group receives
nothing for it, on a run, a build and a render alike, and reads every key as
not configured. It is the one group whose absence is an answer
(`environments.OptionalWorkspaceConfiguration`); a group two composed modules
define differently is still refused. `codefly doctor workspace` accepts it
absent or empty exactly when the environment selects no binding.

| Flag | Description |
|------|-------------|
| `--env` | Environment supplying resolved addresses and `runnable-scope-selections` (default: `local`) |
| `--check` | Regenerate in memory; exit non-zero if the output is stale, including after a selection or a decline changes. Leaves binding output unchanged; first materializes selected pins through the common loader, which may update the cache, local overlay and resolution receipts. |

## Infrastructure

### `codefly daemon`

Manage the background daemon process.

```bash
codefly daemon start                          # Start services as background daemon
codefly daemon start -- --runtime-context nix # Forward flags to run service
codefly daemon stop                           # Stop the daemon
codefly daemon restart                        # Stop and restart
codefly daemon status                         # Check if daemon is running
codefly daemon logs                           # Show daemon output
codefly daemon logs -f                        # Follow log output
codefly daemon logs -n 50                     # Show last 50 lines
codefly daemon monitor                        # One-shot process check
codefly daemon monitor -w                     # Continuous monitoring (every 30s)
codefly daemon monitor --kill-orphans         # Kill orphaned agent processes
```

### `codefly service`

Install and operate a long-running foreground process through the current
user's native supervisor. macOS uses a LaunchAgent in
`~/Library/LaunchAgents` and modern `launchctl bootstrap`, `bootout`,
`kickstart`, and `print` operations. Linux uses a user unit in
`$XDG_CONFIG_HOME/systemd/user` (or `~/.config/systemd/user`) and
`systemctl --user`.

```bash
codefly service install dev.codefly.mind \
  --version 2026.07.28 \
  --executable /absolute/path/to/mind-server \
  --public-arg serve \
  --public-arg=--foreground \
  --health-http http://127.0.0.1:17400/healthz
codefly service start dev.codefly.mind
codefly service status dev.codefly.mind
codefly service restart dev.codefly.mind
codefly service stop dev.codefly.mind
codefly service uninstall dev.codefly.mind --version 2026.07.28
```

The installation version is the identity of the complete materialized
contract. Changing the executable, arguments, environment, working directory,
probe, restart policy, login policy, or logs requires a new version; Codefly
then atomically replaces the single definition. Reusing a version for different
content is rejected so a stable label cannot be silently rebound.

`--public-arg VALUE` and `--public-env NAME=VALUE` explicitly classify literals
as safe to materialize. The typed control plane rejects sensitive or
unclassified values; credentials and provider secrets must be resolved by the
service at runtime. The default restart policy
is `on-failure`, so a crash is restarted while an explicit stop remains
stopped. `--start-at-login=true` enables future login startup. macOS defaults
to owner-only files under `~/.codefly/services/logs`; Linux defaults to the user
journal. Uninstall removes only supervisor configuration and preserves product
data, credentials, and logs.

Status combines native state, PID, exit information, restart count, recent log
diagnostics, and the configured readiness probe. Its stable states are
`not-installed`, `installed-stopped`, `starting`, `running-healthy`,
`running-unhealthy`, `crash-looping`, `failed`, and `stale-corrupt`.
Use `--json` on any lifecycle command for the typed result.

### `codefly server`

Serve the local dashboard for the current workspace. Has two modes:

- **Attach**: if `codefly run service <name> --cli-server` is already serving
  this workspace's dashboard, `codefly server` prints its URL and exits
  instead of starting a second server (which would fail with "address
  already in use").
- **Inventory-only**: otherwise, it starts a dashboard showing declared
  workspace inventory; the Services, Logs and Config tabs have no live
  runtime state until a `--cli-server` run is attached.

```bash
codefly server              # Attach to a running dashboard, or serve inventory only
codefly server --open       # Same, and open the dashboard in the browser
```

### `codefly expose service [name]`

Expose a service for local Kubernetes development (port-forwarding).

```bash
codefly expose service api
```

---

## Integration

### `codefly mcp`

Model Context Protocol server for AI integration (Claude Desktop, Claude Code, etc.).

```bash
codefly mcp serve   # Start MCP server in stdio mode
codefly mcp tools   # List available MCP tools
```

---

## CI/CD

`codefly ci push` and `codefly ci deploy` read the direct platform
REST service's base URL from the `platform/workspace-url` workspace
configuration through the Codefly Go SDK. When running through a gateway
(`GATEWAY` is set), deliver
its base URL as the `platform/gateway-url` workspace configuration. The
gateway path includes the module and service names.

### `codefly ci`

CI pipeline commands for automated environments.

```bash
codefly ci plan --base <revision> --format json  # Inspect changed/affected services
codefly ci run --base <revision>                 # Run the complete Codefly-owned gate
codefly ci run --base <revision> --phase sync-drift,audit,sbom
codefly ci run --base <revision> --suite unit --suite integration
codefly ci run --all --jobs 4 --fail-fast=false  # Bounded graph-aware scheduling
codefly ci run --all --format json --output .artifacts/codefly
codefly ci lint --changed-file <path>             # Run agent-owned lint for affected services
codefly ci compile --changed-file <path>          # Run native compile/typecheck for affected services
codefly ci test --base <revision>                 # Run tests for affected services
codefly ci test --all --suite integration         # Use an advertised named suite
codefly ci run --base <revision> --phase test --test-timeout 45m  # Widen the agents' test budget
codefly ci build --base <revision>                # Build deployable artifacts for affected services
codefly ci prerelease                            # Refuse a prerelease version pin (see below)
```

All selection flags are provider-neutral. Use `--all` for an explicit full
workspace run. CI providers should invoke `codefly ci run`; language commands
and service matrices belong to Codefly agents, not provider configuration.

Tools, JSON, contracts, and configuration retain normal dependency-aware
selection.

`--test-timeout` (on `ci run` and `ci test`) forwards a Go duration to every
selected agent's Test request; without it each agent keeps its own budget. The
agent decides what the value bounds: the Go agents pass it to `go test
-timeout`, which bounds each test binary and otherwise defaults to 30 minutes.
A suite whose own deadline is longer than the agent's budget is cut at the
agent's, so raise both together.

Affected-service phase commands accept `--jobs` (`0` selects an automatic value
capped at four) and `--fail-fast`. Outside the test phase, selected dependency
prerequisites remain ordered, including image builds: standalone agent execution
does not establish that another service's image is absent from build inputs.
With `--fail-fast=false`, independent tasks continue after failures while tasks
whose prerequisites failed are skipped. Test tasks never wait for another
service's test result: each flow handles its own build/start readiness. Before
scheduling tests, CI inspects the selected agents over gRPC and uses the same
suite resolution as the live flow (including named/default, legacy and skipped
suites). Dependency-free suites exclusively lock only their target. Suites that
start dependencies retain exclusive locks on their target and conservative
runtime closure through teardown and agent eviction; two flows cannot mutate or
stop the same runtime concurrently. A test failure still fails the run, and
`--fail-fast` stops unscheduled tasks. Replayed plans retain their recorded
conservative resource sets through teardown. Only fresh plans can narrow
ownership during agent inspection. The live flow refuses any manager outside
its owned set before creating it, including when an
agent's advertisement changes after inspection. Executable CI commands atomically
write a schema-versioned `report.json` to `.codefly/ci` by default. `--output` selects a
different workspace-relative report/artifact directory; `--format json`
suppresses normal narration and emits the same report payload on stdout. Every
task includes Codefly's content-addressed cache key and input digests. The
default gate is `verify`, `sync-drift`, `lint`, `compile`, `test`, `audit`,
`sbom`, and `build`; reports retain typed integrity, drift, audit, and artifact
evidence.

#### Test shards on isolated runners

Use `ci run --test-shard I/N` when a few slow tests hold overlapping runtime
resources. A shard executes whole service suites with their original resources
and selection reasons. Each runner and the verifier revalidate the **same**
test-only replay plan against the checked-out commit, its contents and the
independently supplied change bounds. Keep the plan and downloaded reports
outside the checkout.

For example, generate one plan and pass it to two separate runners. Use the
same workflow run ID for all shards and the verifier. On GitHub Actions,
use `GITHUB_RUN_ID` alone. Appending `GITHUB_RUN_ATTEMPT` would invalidate
successful shards when you choose **Re-run failed jobs**.

```bash
codefly ci plan --base "$BASE" --head "$HEAD" --phase test --replay --format json > "$PLAN"

# Run once on each isolated runner with INDEX set to 1 or 2.
codefly ci run --plan "$PLAN" --base "$BASE" --head "$HEAD" --phase test \
  --test-shard "$INDEX/2" --shard-run "$GITHUB_RUN_ID" --temporary-ports --test-timeout 45m \
  --shard-weight example/api=120 --shard-weight example/web=60
```

Each successful runner writes a **partial** `.codefly/ci/report.json`.
Require every producer job to succeed and pass the SHA-256 of its report
through a trusted job output, independently of the report artifact. Supply
the reports and digests in shard order to the final coverage check.

```bash
codefly ci verify-shards --plan "$PLAN" --base "$BASE" --head "$HEAD" \
  --shard-run "$GITHUB_RUN_ID" --test-timeout 45m --shard-weight example/api=120 --shard-weight example/web=60 \
  --report-sha256 "$FIRST" --report-sha256 "$SECOND" "$REPORT_ONE" "$REPORT_TWO"
```

On GitHub Actions, include the shard index and attempt in the **artifact
name**. Pass each upload's artifact ID alongside the SHA-256 of the report
file through trusted job outputs. Download by that ID. A name shared by
multiple attempts can resolve to a failed attempt's upload even after a
successful retry.

On a partial retry, retain each successful shard's original artifact ID
and digest. Replace both values for each retried shard using the successful
job's outputs. Keep the same `--shard-run` for the whole set. If the plan,
inputs or toolchain changed, or trusted evidence is missing, rerun the full set.

A digest protects transport only when obtained independently from a trusted
producer. Never use reports from another run or accept a digest supplied by
the downloaded artifact. The verifier checks task coverage and produces no
reusable result records. Keep the same pinned CLI, execution environment,
suite selection, runtime context and weights across jobs. When setting
`--test-timeout`, supply the same duration to each runner and the verifier.
Omitting it selects the agent default, distinct from an explicit budget.

Choose 2 to 1024 runners. Each selected service-suite pair has weight 1
unless given a positive integer weight, such as a recent duration in seconds.
The CLI places heavier tasks first on the least-loaded runner, breaking ties
by plan order and then runner index. Both commands reject unknown service
names. Known but unselected services may have weights and contribute no tasks.
Even a runner assigned zero tasks must return a report. Missing, duplicate,
altered, skipped, cancelled, reused or failed tasks fail verification. Shards
require temporary ports, fresh execution and no local service or port overrides.
They reject `--disposable` because that mode changes image and cleanup policy.

`ci run --disposable` additionally scopes host-built image outputs in artifact
builds and lint/compile/test runtime initialization, including runtime
dependencies. It currently requires independent single-recipe services:
selected build-stage prerequisites (including schema and legacy edges),
multi-recipe plans and unknown image input identity fail explicitly. The
selected runtime closure is checked too, so a build prerequisite of a runtime
dependency cannot bypass admission. This limitation does not change ordinary
unscoped prerequisite ordering described above. `ci test --disposable` uses the
same runtime image policy. Push and registry cache exports (`--cache-to`) are
refused; read-only cache imports are allowed. Scoped images remain retained;
runtime teardown does not grant image-cleanup authority. Hidden/undeclared
image inputs and legacy agent-owned effects are not qualified by this policy.
See [disposable invocation limits](agent-ci-port-isolation.md#disposable-invocations).

`codefly ci build` and the build phase of `codefly ci run` accept
`--image-sbom`, which requires a digest-bound CycloneDX inventory for every
image the build produces. Each document is written under `sbom/image/` and named
by the digest and platform actually scanned, so multi-image and multi-platform
outputs never collide while one digest shared by several services is stored
once; the report entry carries that digest, the platform, and every service
association. Incomplete coverage — a failed scan, a missing image, a stale
digest, or an omitted platform — fails the build instead of being reported as
covered. What is owed follows what the build actually made: a build that pushes
writes every platform it builds (the target environment's, see above) into one manifest list and owes evidence for all
of them, while a build that does not push loads a single platform per recipe and
owes evidence for that one alone. The report names the platform each document
covers, so a local build is never a claim about the platforms it did not build.
It is opt-in because collecting evidence runs a container scanner and
needs an agent that serves image-scope SBOMs. The `sbom` phase is unchanged and
remains source-scoped evidence, which never counts as image coverage.

### `codefly ci prerelease`

Refuse a prerelease version pin, so one never reaches the default branch and therefore never
reaches a released tag. Full reference: [prerelease-gate.md](prerelease-gate.md).

```bash
codefly ci prerelease                      # on every pull request
codefly ci prerelease --release            # before cutting a tag: no exception at all
codefly ci prerelease --go-modules         # also refuse first-party Go pseudo-versions
codefly ci prerelease --dir ../module-runtime --format json
```

Detection is the *shape* of the version, never the literal `dev`: a semver prerelease component
(`0.1.48-dev.e87db5e08865`, `-rc.1`, `-alpha`) and a Go pseudo-version
(`v0.0.0-20260930123456-abcdef123456`) are the same defect spelled differently. A range
constraint (`^0.0.1`) and the `latest` sentinel name no build and are left alone.

It reads every `version:` key in every tracked `*.codefly.yaml` at any depth — a service's
`agent.version`, a workspace's `modules[].version` and `solutions[].version`, a module's or
library's own version — plus `workspace.codefly.yaml`'s `agent-overrides` block and first-party
requires in `go.mod`. Only files git tracks, which is also why `codefly.local.yaml` is outside
the gate by construction; `testdata/` trees are skipped unless `--include-testdata`.

`agent-overrides` is the one sanctioned carrier, because `codefly publish dev` and `codefly
update workspace --agent-override` are a documented loop that has to reach a shared environment.
A prerelease is permitted there on the default branch when the entry carries a label — a comment
naming the issue it stands in for — and refused under `--release`, which is the scope a tag is
cut in. First-party `go.mod` pseudo-versions are reported rather than refused unless
`--go-modules`: they are routine in trees whose agent pins are clean, and an `// indirect` one
moves only when its dependency releases.

Needs no workspace, no agent and no network. Failure names the file, the line, the key and the
version, and says what to do instead; `--format json` emits the same report as a
schema-versioned payload. Agents reach it over MCP as `check_prerelease_versions`.

### Verified result reuse

`codefly ci run --reuse-results` stands a task on a previously verified
successful execution of the same inputs instead of running it again. It is
opt-in and needs an explicit scope: `--reuse-store` (or
`$CODEFLY_CI_RESULT_STORE`) for the record and artifact directory,
`--reuse-environment` (or `$CODEFLY_CI_REUSE_ENVIRONMENT`) to name the execution
environment — typically the runner image digest — and at least one
`--reuse-trusted-reference`. `--reuse-reference` names the reference this run
publishes under, `--reuse-run` its provenance, and `--reuse-max-age` /
`--reuse-audit-max-age` bound how old a reusable result may be. Dependency
audits default to never being reused, because advisory data changes
independently of source.

```sh
codefly ci run --base <revision> --reuse-results \
  --reuse-store /cache/codefly-results \
  --reuse-environment ghcr.io/example/runner@sha256:... \
  --reuse-reference "$GITHUB_REF" --reuse-trusted-reference refs/heads/main \
  --reuse-run "$GITHUB_RUN_ID/$GITHUB_RUN_ATTEMPT"
```

A run publishing under a trusted reference needs `--reuse-run` (or
`CODEFLY_CI_RUN`) so every success has traceable run provenance. The value must
identify a run: one made only of separators — what
`"$GITHUB_RUN_ID/$GITHUB_RUN_ATTEMPT"` collapses to wherever those variables are
unset — does not count. Without it a run may still reuse verified results,
but cannot publish its own. For a task that ran successfully,
`cache.publication_reason` explains why publication was refused. A cached
record must identify the requested service, phase and suite, and its success
time must not be older than the configured maximum age, nor lead this run's
clock by more than five minutes — enough for ordinary skew between a publisher
and a consumer, not enough for a badly wrong clock to extend the window.
Incomplete, mismatched or implausibly dated evidence causes execution.

Records are authenticated with an HMAC keyed by `CODEFLY_CI_RESULT_KEY`, so
authenticity does not depend on the storage backend. **Expose that key only to
runs on a protected reference**: a run that can write to the store but does not
hold the key cannot publish a record any verifier accepts, and Codefly also
refuses to publish from a run whose own reference is not declared trusted.
Missing, failed, malformed, expired, untrusted or unrestorable records all fall
back to executing the task; a storage failure is never a success. The `build`
phase is never reused — its container images are not recorded in the report, so
Codefly cannot restore or verify them — and the workspace `verify` phase and the
release commands likewise keep full execution.

Each task's `cache.status` reports `identity_only` when reuse is off, or
`ineligible`, `miss` or `hit` when enabled. The optional `cache.lookup_reason`
explains why a task could not reuse an earlier result. `cache.stored` records
whether this run published a result. If publication was refused or failed,
`cache.publication_reason` preserves that separate explanation. Older consumers
can keep reading `cache.status_reason`, which carries the last reason recorded.
A reused task reports status `reused` and carries `cache.reuse`
identifying the producing reference, run and revision, the matched identity,
the original success time, and every restored artifact digest. Providers must not invent keys or infer a hit.

---

## Utilities

### `codefly doctor`

Run host-level health checks (Docker, codefly home, installed agents, disk,
process limits, daemon state, stray agents, stale sockets) and print actionable
fixes. Exits non-zero if any hard check fails.

### `codefly doctor workspace`

Read-only workspace readiness check, designed to run right after creating a
fresh git worktree — before `codefly run`/`codefly test`. It validates that the
selected environment and its required configuration can be discovered and
resolved, without starting agents, containers, or services, and without ever
printing or writing secret values.

```bash
codefly doctor workspace                       # validate the local environment
codefly doctor workspace --env staging         # validate a declared environment
codefly doctor workspace --module payments     # restrict to one module's services
codefly doctor workspace --service api         # restrict to one service's declared dependencies
codefly doctor workspace --json                # machine-readable report (for worktree managers)
codefly doctor workspace --naming-scope gate   # check runnable bindings generated for a run in scope `gate`
codefly doctor workspace --timeout 10s         # bound secret-provider resolution
```

What it checks, in order:

1. Workspace discovery and manifest validity (never migrates or rewrites files).
2. Every composed pinned module is materialized on this machine. The doctor
   never writes, so it cannot pull one; a module no materializing command has
   pulled yet fails with `module_not_materialized` naming the module and the
   commands that materialize it (see [which commands
   materialize](#which-commands-materialize)), and the service-scoped checks
   below are skipped rather than reported as core's refusal to load it.
3. The requested environment resolves through the workspace declaration
   (`local` is implicit when undeclared).
4. Declared secret backends are supported and their executables are on PATH
   (`op` for 1Password).
5. Each runnable binding the environment declines with
   `runnable-scope-selections: { KEY: [] }` is judged against the operations
   the workspace's modules derive, with the rule `generate runnable-bindings`
   applies. A decline generation honours is named as a
   `runnable_binding_declined` warning: no binding is prepared for it, so a
   service that installs it is refused where it reads `runnable-bindings/KEY`.
   A decline generation refuses — the key names no derived operation, or one
   with no required scope slot — fails as `runnable_binding_decline_invalid`
   (see [generate runnable-bindings](#generate-runnable-bindings)). Derived
   operations that cannot be read at all fail as
   `runnable_operations_unreadable`. Like the checks below, it needs every
   composed module materialized.
6. Services withdrawn by the selected environment's `exclude-services` impose
   no configuration requirements, including in a module-scoped check. The same
   exclusion validation used by run still refuses undeclared consumer withdrawals;
   explicitly selecting an excluded service fails.
   Every workspace configuration group remaining services declare under
   `workspace-configuration-dependencies` is provided and defines values.
   The doctor reads exactly what a run provisions: the workspace's own
   `configurations/<profile>/*` composed with the groups each composed module
   ships in its own tree, so a module-shipped group counts as satisfied and the
   check names the module providing it. The workspace's own file wins over a
   module's; a group two modules define differently is reported as ambiguous
   (`configuration_duplicate`, naming both providers) until the workspace
   declares it. A missing `configurations/<profile>` directory fails only for
   the groups no composed module provides. The directory is never created.
   `runnable-bindings` is judged against the bindings the environment selects,
   with the rule `generate runnable-bindings` applies: when it selects none
   (nothing derived, or every binding declined) the group absent or holding no
   value is ok; a selected binding the group does not hold fails as
   `configuration_missing` with `codefly generate runnable-bindings --env
   <env>` as its remedy. Existing binding values are also compared with the
   generator's current preparation, in the naming scope `--naming-scope`
   names, read as `codefly run --naming-scope` and `generate runnable-bindings
   --naming-scope` read it (omitted keeps the environment's declared scope,
   empty clears it), so bindings generated for a run in a scope are checked in
   that scope and the remedy names it: changed addresses, contracts or policies,
   obsolete extra bindings and output left after the last operation disappears
   fail as `configuration_invalid`. This comparison checks effective values;
   the generator's `--check` additionally checks exact file bytes. The delivery
   readiness gate uses this check before build or push for modules consuming
   the group; the explicit `--skip-workspace-readiness` override still applies.
7. Per-service `configurations/<env>` files parse; duplicates are flagged.
8. Every `${endpoint:<module>/<service>/<endpoint>}` reference in a workspace
   configuration a service in scope declares names a service of the workspace
   and an endpoint that service declares and the consumer's module may receive
   (`configuration_reference_unresolved`, one per reference, naming the
   consumer, the group, the key, the reference's position in the value and
   core's reason — never the reference's text, since the value may be a secret;
   the remediation names the producer, read back from the value the doctor
   holds). This is the same check, over the whole workspace's services, that
   `codefly run`, `codefly ci run` (for its test, lint and compile phases),
   `codefly deploy gitops render` and `codefly deploy dev` run before they
   build or start anything; an unresolved reference is never silently omitted.
   A run that excludes the producer — `--exclude-dependency`, or a run
   profile's `exclude-dependencies` — is not refused here: the producer is
   still a service of the workspace, and core's resolution drops that value
   for the consumer, saying so, when the producer is not part of the run.
9. Secret provider references (`op://…`) resolve in memory through the
   configured backend; resolved values are discarded immediately. Plaintext
   values shaped like unsupported reference schemes are flagged.

With `--service`, only that service's declared workspace/service configuration
requirements are validated and resolved; unrelated configurations are not
touched. `--module` narrows the same way to one module's services, so a sibling
module's missing configuration does not fail the check — this is the scope the
GitOps delivery verbs evaluate for the module they act on. `--service` is the
narrower of the two and wins when both are given.

**Exit codes:** `0` — ready (warnings allowed); `1` — at least one check
failed (or the command itself failed).

**JSON contract** (`--json`, stdout — and stdout carries nothing else: every
log line, including core's warnings, goes to stderr): `{schema_version: 1, workspace,
workspace_dir, environment, environment_declared, module?, service?, status:
"ready"|"not_ready", checks: [{code, name, status: "ok"|"warn"|"fail",
message, remediation?}]}`. Output never contains configuration values, raw
`op://` references, provider output, or environment dumps.

**Stable diagnostic codes:** `workspace_not_found`, `workspace_invalid`,
`environment_not_found`, `module_not_found`, `service_not_found`,
`configuration_directory_missing`, `configuration_missing`,
`configuration_invalid`, `configuration_duplicate`,
`configuration_reference_unresolved`, `provider_not_configured`,
`provider_executable_missing`, `provider_authentication_required`,
`provider_resolution_failed`, `plaintext_not_allowed`,
`reference_scheme_unknown`, `module_not_materialized`,
`agent_override_active`, `agent_override_invalid`,
`runnable_binding_declined`, `runnable_binding_decline_invalid`,
`runnable_operations_unreadable`, `timeout`.
Automation
should match on codes, never
on message prose; renaming or removing a code bumps `schema_version`.

### `codefly version`

Print the CLI version. `--json` also reports the release commit and build date.

### `codefly self check-update`

Check immutable Codefly GitHub releases without changing the installation.

```bash
codefly self check-update
codefly self check-update --channel beta
codefly self check-update --json
```

The stable channel ignores prereleases. JSON output is schema-versioned and
includes the detected install kind, selected asset, cache state, and the
installation-owner action.

### `codefly self update`

Install the selected authenticated release over a directly installed Codefly
binary.

```bash
codefly self update
codefly self update --yes
codefly self update --channel beta --yes
codefly self update --allow-downgrade --yes
```

Prereleases require `--channel beta`; an older selected release requires
`--allow-downgrade`. Homebrew, development, symlinked, and managed
installations are reported with their owner-specific upgrade command and are
never overwritten.

### `codefly open`

Open resources in your editor.

```bash
codefly open project [name]
codefly open application [name]
codefly open service [name]
```

### `codefly import application`

Import an existing application into the workspace.

### `codefly replay`

Replay recorded operations.

### `codefly clear`

Clear cached state and temporary files. Frontend/native signature scans identify
additional cleanup candidates. Recovery requires Core's authenticated process-group
registration and owner-death evidence; a name or environment marker alone never
permits signaling. Missing or ambiguous proof leaves the process running and
returns an error. Registry failures prevent fallback cleanup from bypassing refusal.

Container removal has the same scope as the process reap. Run in a workspace,
`clear` removes the codefly-owned containers a run of THAT workspace created
(those labelled with its recovery namespace) and leaves, and names, the rest:
another workspace's containers and any it cannot attribute to a workspace.
`--all`, or a clear run outside any workspace, removes every codefly container
on the machine. A name filter narrows the removal within the scope.

Native run state (a database run as a host process keeps its data under the
user cache directory) has two rules. A disposable run's is removed once the run
is no longer alive. A persistent run's is a developer's data and no run, agent
or plain `clear` removes it, so every naming scope ever run keeps a directory:
`clear --dry-run` lists the scope's, each with its workspace, naming scope, how
long ago a run last claimed it, its size and whether it is in use. A person
removes them deliberately, and clear then does only that — no process is
stopped and no container removed:

```bash
codefly clear --dry-run                       # what is kept, with age and size
codefly clear --dry-run --older-than 30d      # what --older-than 30d would remove
codefly clear --older-than 30d                # persistent state no run claimed for 30 days
codefly clear --state <directory>             # one directory, as the listing names it (repeatable)
```

A directory in use, one of another workspace (without `--all`) and one no run
is recorded on are refused: an agent released before run records leaves
directories nothing can attribute, and `clear` neither lists nor removes them.

### `codefly recover process`

Preview or force one independently selected process to exit. This operation
establishes no Codefly, service or workspace ownership and does not select a
process group, descendants, containers or registrations.

```bash
codefly recover process 12345 --preview > process-exit.json
# Review the complete identity and independently establish the target.
codefly recover process 12345 --expect process-exit.json --force
```

Execution requires the same PID and full current identity as the preview,
including process group and executable at admission. PID1 and this CLI's PID
refuse. The only signal is explicit, irreversible SIGKILL through Core's
`SignalProcess`: there is no graceful default, escalation or automatic retry.
Core binds delivery to process birth and group, not an immutable executable;
a same-birth exec after admission can still receive the signal. One CLI owner
call may involve Core's internal kernel-token retries.

The result reports `signal_attempted`, `signal_accepted`, `observation` and
`expected_birth_gone`. Success requires observed absence and no delivery,
inspection, cancellation or output error. Already-absent is successful without
a signal attempt. A replacement is reported as `changed_birth` with a nonzero
exit and is never selected; its presence proves neither PID availability nor
that this command caused the original exit. Same-birth exec/group changes do
not prove exit. Ordinary owner inspection errors remain `unknown`, not absence.
Delivery errors remain errors even if subsequent observation finds absence.
The five-second polling budget does not interrupt synchronous inspection or
output. Cancellation prevents a new owner call once observed; it cannot revoke
in-flight delivery or its indirect effects. A nonzero exit can follow an effect.

SIGKILL prevents the selected process's own handlers/deferred cleanup. Surviving
agents can still react to lost pipes/RPCs or parent death. This command does not
prove that older agent cleanup, stored data or descendants are untouched; assess
the actual selected binaries and ordering separately before an operation.
Orphan recovery and registry removal remain separate explicit operations.

**Fixed local receipt exception:** Core's owner explicitly approved this
separate native-identity exception under its architecture contract policy.
Version1 embeds `base.ProcessIdentity` unchanged in a `schema_version`/`process`
envelope and uses a fixed local result shape. Both ends must use the same
reviewed implementation on the same host/boot; any change requires fresh preview.
The command does not detect the binary that produced a receipt. It is untrusted
comparison evidence, not a credential, ownership grant, registry or remote API.
The complete default JSON encoding plus its single newline must be saved
verbatim and fit within16KiB, inclusive. Reformatted, unknown-version, incomplete,
duplicate, alias, null, trailing or noncanonical input refuses, as do non-regular
files. The native field shape is frozen by a maintained test. Future shape or
meaning changes require a separately versioned contract under the protobuf
default unless another explicit exception is reviewed. This exception does not
extend the registry or Docker receipt contracts. There is no MCP effect tool.

### `codefly clear run-docker`

After ending a run, use `codefly clear run-docker --naming-scope SCOPE` in its workspace to remove its scoped containers and unused Codefly bridges while retaining store data. An interrupted teardown can be retried. Agents label bridges with the workspace recovery namespace and exact naming scope. For older bridges, cleanup uses IDs still recorded on the run’s containers. A detached legacy bridge requires explicit recovery by ID.

### `codefly recover network`

A failed or interrupted run can leave an unused Docker bridge after its containers
have gone. Select its full Docker network ID and confirm which run owned it.

```bash
codefly recover network <full-network-id> --preview
codefly recover network <full-network-id> --remove
```

Both commands check the Codefly owner and name labels, running endpoints, and
references from stopped containers. Removal targets the selected immutable ID.

### `codefly recover container`

Stop one independently selected container by its full lowercase 64-hex Docker ID,
preserving the container, writable layer and mounts. This explicit operator
operation establishes no parent-service ownership and does not relax normal
runtime adoption or workspace-scoped stop.

```bash
codefly recover container <full-container-id> --preview > container-stop.json
# Review the complete Core receipt and exact target before executing it.
codefly recover container <full-container-id> --expect container-stop.json
```

Preview is read-only. Core records the ID, creation time, exact name, labels and
mounts; execution uses Core's strict parser and compares the receipt against
that same immutable ID before stopping it. The CLI rejects a positional ID that
differs from the receipt. Core owns the 64 KiB inclusive receipt limit, including
the preview's newline; an empty mount list is explicit `[]`. AutoRemove
containers refuse before effects because stopping them could delete the object.

Success requires no owner error and all three reported postconditions:
`stopped`, `retained`, and `mounts_unchanged`. Core also checks unchanged labels
and identity. An error may follow an actual stop; partial results are printed,
and uncertain or missing readback never counts as success. No name/prefix
selection, ledger claim, relabeling, removal, restart or automatic retry occurs.
This operation verifies retention and mount identity, not stored object contents
or producer migration. Corrected-producer reuse and data checks remain separate.
It is an explicit operator command; no separate MCP effect tool is added.

### `codefly recover process-group`

Recover one explicitly selected orphan generation when ordinary workspace-scoped
stop cannot admit it, including a retained legacy Darwin boot representation.
This is an operator operation, separate from `stop`, `clear` and startup reaping;
it does not establish missing workspace attribution or widen their selection.

```bash
codefly recover process-group 12345 --preview > recovery.json
# Review the complete Core receipt before executing it.
codefly recover process-group 12345 --expect recovery.json
```

Use the same user home for both commands: Core owns the process registry under
the user's home independently of the CLI plugin directory. `--preview`
authenticates without signaling and prints the owner's JSON receipt:
namespace, registration SHA256, PGID, recorded leader/owner identities and observed
member identities. Save it unchanged. The CLI requires one PGID and exactly one
mode; execution uses Core's strict receipt parser and rejects a different PGID.
There is no name/port selection, `--all`, inferred workspace or automatic retry.
Core bounds the complete receipt to 1 MiB, including the preview's trailing
newline. Preview refuses a generation whose receipt cannot fit; the CLI uses
the same owner-defined bound when reading it. This is independent of the
smaller registry-record storage limit.

Core owns format compatibility and revalidates unchanged registration evidence,
original-owner absence, supported boot identity and initial member births before
effects. Ambiguous namespaces or changed/missing evidence refuse. Later escalation
can reach authenticated descendants of that registered generation; the receipt
does not authorize a replacement generation. Core uses its current identity-bound
delivery and removes only the unchanged registration after proven group death.
It never rewrites the retained boot identity.

Execution prints Core's `group_dead` and `record_removed` observations, including
partial results on error. Exit status is successful only when Core returns no
error **and both are true**. Failure can follow partial termination; preserve the
receipt and output and inspect the cause before a new preview or retry. Neither a
nil removal error nor an absent PID alone is reported as complete recovery.
Containers, caches and other registrations are not selected. This explicit
operator workflow is not exposed as an MCP tool.

### `codefly ps`

List signature-matched frontend dev servers (`next dev` / `npm run dev` / `vite`)
and native service binaries or PostgreSQL. Add `--json` for machine-readable
output. STATUS is diagnostic: `orphaned` means a marked process lost its
supervisor, `tracked` means it remains supervised, and `external` means no marker
was observed. These labels do not establish permission to signal a process.

The view uses launch environment and working directory for workspace attribution.
It can omit registered children that rewrite their command/environment, including
Redis. `codefly stop` independently enumerates Core registrations and selects
persisted authenticated launch provenance; its coverage is broader than this view.

Scoped to the current workspace; `--all` widens the diagnostic listing. Outside a
workspace the listing is machine-wide.

---

## Available Agents

Agents are gRPC plugin processes that implement service operations (run, build, test, deploy).
The set of agents evolves, so it isn't reproduced here: run `codefly agent list` to see every
agent known to your machine, `codefly agent versions <publisher/name>` (e.g. `go-grpc`, `nextjs`,
`postgres`) for its available versions, or call the MCP `list_agents` tool for the same
information from an AI assistant.

`codefly agent list` (and `agent versions`) report how far each pin trails its
repository as **releases** behind: prereleases never count, since no update
moves a pin to one. A dev build `<X>-dev.<sha>` is shown as `dev build of <X>`
and counted only against the releases after `X` — semver ranks it below `X`,
but it was built on top of `X`, so it is not behind it. Any other prerelease
(`1.0.0-rc.1`) keeps semver's meaning and is behind `1.0.0`.

### Keeping an image whose inputs did not change

**A released version is built once.** A service's image is named
`<registry>/<module>/<service>` and tagged with the service's version, which
`codefly publish` stamps on every service of a release. The name carries no
workspace: the same module release composed by two workspaces, or delivered to
two environments, is one image. Before a pushed build of a released version
(an exact `x.y.z`, never the unversioned `0.0.0`), the render asks the registry
for `<image>:<version>`. Every build records its input digest on the image as
the label `org.codefly.build.inputs`, and the published image is adopted —
nothing is built — when that label equals this build's inputs. Beside it, every
build records each class of its inputs: `org.codefly.build.inputs.code` (the
build context and the Go module manifests: the service's code),
`org.codefly.build.inputs.recipe` (the recipe tree its agent emitted, the
Dockerfile and the build invocation) and `org.codefly.build.inputs.bases` (the
resolved base images), plus the agent that emitted the recipe as
`org.codefly.build.agent`. A published image recording **other** inputs is
judged by its code, because the refusal exists to catch a version that did not
move with its code:

| The published image | The render |
|---|---|
| records this build's code; its recipe or bases differ (another checkout, another builder, a re-pushed base) | adopts it — it is the release's build — and warns naming the class that differs |
| records other code | builds **apart**: the code changed without its version moving, so this build is pushed under `<version>-build.<identity>` (below) with a warning naming the release tag; the release tag is never written, and moving the service's version is how the build becomes the release |
| records another agent than the release pins | builds apart the same way: the tag holds a build the release does not name (made under an [agent override](#moving-the-agent-version-of-composed-services) by a CLI that pushed it under the release tag) |
| records only the aggregate (labelled before the classes existed) | adopts it, with a warning, only when the service builds from a pinned release the CLI materialized (its code is the release's by construction); from a checkout or an override it builds apart, since nothing can compare the code |

A build pushed apart is judged at its own tag exactly as an override's is: the
tag names one input identity, so a registry holding it from this build's inputs
is adopted, and one holding it from other inputs is refused, never overwritten.
A build whose inputs cannot all be bound has no identity to name it by and is
refused as before. Until 2026-11-13 the first three rows refused, and each
such refusal cost a hand version bump, a re-pin and a re-render.

Adopting is the default for an image that cannot be compared because the two
alternatives are worse: refusing blocks every render of every module on a cell
that holds one such image (a render needs every workload's digest), and
rebuilding overwrites a release wherever tags are mutable. One recording no
inputs at all (pushed before builds recorded them), or whose labels cannot be
read, proves nothing either way and is never written over: the build goes apart
(below), and a labels read that fails stops the render. `--rebuild` builds
again under the same rule — over an unpublished release tag as before, apart
from a published one. With a registry
Only the registry answering that the tag does not exist lets a released version
be built: any other failed read (an authorization refusal, a timeout, an
unreachable registry) stops the render, because building over it would
overwrite a released tag on any registry whose tags are mutable. With a
registry whose tags are immutable, each version then holds exactly one build
for good.

**A released version names the build its release pins.** A workspace's
[`agent-overrides`](#moving-the-agent-version-of-composed-services) moves the
agent a composed service builds with, and the agent emits the build recipe, so
the same release built under an override is another build. It is never pushed
under the release's tag: it is tagged `<version>-build.<identity>` — the first
16 hex characters of its input digest, e.g. `excel:0.3.2-build.3f9c0a1b2d4e5f60`
— and the release check does not apply to it. That tag holds one build; another
checkout composing the same override adopts it from the registry the same way.
Where the environment pulls through a remote repository, the qualified tag is
pushed and probed at the push registry like any other (`ghcr.io/…:0.3.2-build.…`).
The deployment still names the release's tag in the repository the cell pulls
from, pinned to the qualified build's digest (the digest is always captured for such a build), and the cell file
records only the repository and that digest, so nothing admits the wrong image.
An override to the version the module already pins moves nothing and builds
the release as usual.

A build also reuses the image this workspace already built from the same inputs
instead of building it again. A configuration-only change — an edit to a value
under `configurations/`, a workspace or module manifest, anything a service reads
at runtime rather than at build time — re-renders the configuration and leaves
every image digest where it was, so it costs the render and not a rebuild of
every image in the module.

Reuse is keyed on a digest over the bytes that go into the image: every file of
the build context Docker would send, the verified recipe tree the agent emitted,
the exact `docker buildx` invocation (platforms, target, every build argument and
its value, push versus load, the registry cache policy), the `go.mod`/`go.sum` of
every Go module root the recipe declares a download for, and the resolved
manifest digest of every base image the Dockerfile builds from. It is never
keyed on a dependency manifest, a lock file or any other declaration *about*
those bytes — that is how a cache serves a stale binary for a source edit in a
language whose manifest did not move. A source file that changes by one byte
changes the key whether or not any manifest changed.

The last two are bound separately because a build reads them without reading the
context. The Go module prefetch reads a declared module root's manifests off the
filesystem, where no ignore policy applies, so they are hashed by path — hashing
them only through the context would let an ignore rule drop a live input. And a
base image is resolved rather than read as text: `FROM golang:1.25` is built from
whatever manifest that tag points at, and the tag is re-pushed whenever the base
is patched, so a reference is resolved to its manifest digest and the digest goes
in the key. A base reference the build cannot resolve — an unreachable registry,
no container engine, a value the recipe parameterizes — makes the recipe decline
reuse and build.

A reference **already pinned by digest** (`FROM debian@sha256:…`) is bound
without any registry read: the digest is the resolution, so asking can only
return the same answer or fail. That matters beyond the saved round trip, since
an unresolvable reference declines its whole recipe — a throttled registry would
otherwise rebuild every image whose inputs provably did not move. Where a
reference that is *not* pinned is read from follows the environment's
[`registry.mirrors`](#codefly-deploy-service-name); what goes in the key is the
reference the recipe names with the digest that was resolved, so an image is not
a changed input because a mirror served it.

**What no digest over inputs can bind:** whatever a build step fetches from the
network itself. A `RUN` that installs from a mutable package index reads bytes no
input names, so reuse means "the image built from these inputs", not "the image a
build today would produce". Docker's own layer cache has the same property.

Two exclusions, both because the CLI writes the file from inputs the key already
binds: anything under a `.codefly/` directory (CLI-owned scratch, which is where
the reuse records themselves live), and the `build-recipes/` archive, whose
contents are a copy of the recipe tree keyed by agent version. Everything the
recipe's ignore policy excludes is excluded too, matched with the same matcher
Docker uses — a file Docker does not send is not an input. A recipe-declared
ignore file takes precedence over the context root's, exactly as for Docker.

The key covers every file Docker is sent, including one the context's own
repository ignores: a generated client or configuration the recipe's ignore
policy lets through reaches the image, so changing it rebuilds. Scratch that
should never reach an image (`.cache/`, a virtual environment, `__pycache__/`)
is the recipe's ignore policy's to drop, which leaves it out of the build and
the key alike. A pinned release the CLI materialized is keyed and built from
its commit instead (below), so scratch in the module cache never moves it.

A **pinned release** the CLI materialized into its module cache is read from its
commit, not from its files. The cache checkout is also where a local run works,
and a run rewrites files a module commits (an agent's `.cache/local/*.hash`),
leaves untracked files and writes ignored scratch; so for a service whose code
is a pinned release, the context is a private copy of the committed tree at the
checkout's `HEAD` (checked out through a private index, attributes and modes as
a clone has them), plus the ignored entries the recipe's policy sends, which the
code digest leaves out and the identity binds as the agent's outputs (Recipe
class), so a changed one rebuilds. Identity and image are built from that one copy: a tracked
edit, an untracked file or ignored scratch in the cache moves neither, and the
checkout itself is never touched. A checkout the developer owns — a workspace
service, a checkout of their own, or a cache root set through `CODEFLY_MODULE_CACHE` — is
built from its files, local edits included.

Reuse never stands in for a build on the strength of the record alone. A pushed
image is reused only if the registry still serves the recorded manifest digest,
and a locally loaded image only if the daemon still holds the recorded image ID;
anything else — including an unreachable registry — builds. A plan with no
verified recipe digest, a context that cannot be walked and an ignore file that
cannot be parsed all build as well.

A build whose context changes while it runs records nothing: the identity was
taken before the build and the image was produced after, so an entry would claim
inputs the image does not match. The build itself is unaffected; only the record
is skipped, and the next build runs.

`--rebuild` builds every image even when no input changed. It is on
`codefly build service`, `codefly build module`, `codefly ci build`,
`codefly ci run`, `codefly deploy service`, `codefly deploy module`,
`codefly deploy dev`, `codefly deploy gitops render`, and
`codefly deploy gitops snapshot`. Reach for it when you suspect the reuse rather
than the code; a rebuild also replaces the record.

`--rebuild` bypasses **this** cache — the workspace's record of images it already
built — and nothing else. A registry layer cache (`--cache-from`/`--cache-to`), a
BuildKit layer cache, and any cache inside a build agent's own recipe emission or
inside the image build itself are untouched by it and still have to be cleared
their own way. Records live one small JSON file per input set under
`<workspace>/.codefly/build-cache/`, are never pruned, and can be removed
wholesale with `rm -rf <workspace>/.codefly/build-cache`.

```sh
codefly deploy gitops render saas --env staging            # keeps unchanged images
codefly deploy gitops render saas --env staging --rebuild  # builds every image
```

### Registry build cache

`codefly build service`, `codefly build module`, `codefly ci build`, and the build
phase of `codefly ci run` accept `--cache-from`, `--cache-to`, `--cache-scope`,
`--cache-mode`, and `--cache-backend`. Repositories are fully qualified and omit
tags. The backend currently supports `registry`; mode defaults to `max` so
intermediate dependency installs survive ordinary source edits.

```sh
codefly build service frontend --cache-from ghcr.io/example/build-cache --cache-to ghcr.io/example/build-cache --cache-scope workspace/protected
codefly ci run --phase build --cache-from ghcr.io/example/build-cache --cache-scope workspace/protected
```

Omitting `--cache-to` makes the request read-only. Authenticate Docker separately
with repository-scoped credentials. Untrusted PRs must never receive credentials
that can write a cache consumed by protected builds. Use a separate repository
for untrusted writes; scope names are not registry ACLs. `max` exports intermediate
artifacts, so cache readers must be trusted to read those artifacts too.

The CLI adds workspace, service and recipe identity to the stable caller scope. Core adds
the actual target platform. Cached builds provision a container-driver BuildKit instance before the agent
Build RPC, unless `build service --builder` selects a caller-owned builder.
Legacy in-agent builds receive and must acknowledge that selection. Recipe builds
retain agent Dockerfile/build-argument semantics, and leave
context traversal and ignore matching to Docker. A recipe-declared ignore file
takes precedence over the context root ignore file, just like a Dockerfile-specific
ignore file; declared build definitions are staged separately without changing
source files. Publication policy stays with the caller. Agents returning verified recipes leave cache execution to the CLI. Legacy
in-agent image builds must acknowledge cache execution or fail explicitly. Pushed image digests still come from Buildx metadata, never cache tags.
BuildKit progress reports cache hits, transfer sizes and import/export durations
when available; image-build wall time is logged and CI reporting retains the
operation's total duration. Provider workflows continue invoking Codefly.

### Private Go modules in image builds

A Go service that imports a module the public proxy does not serve — a private
repository — needs that module at `go mod download`. The CLI fetches it **on the
host, before any image build**, and hands the build a module proxy. No
credential is mounted into BuildKit, so none has to stay valid until a late
build runs: a render that takes hours builds its last Go service from modules
fetched at its start.

- A recipe declares the module graphs it downloads
  (`DockerBuildRecipe.go_module_downloads`: the directory of each `go.mod`,
  relative to the build context, and the named build context it reads them
  from). Such a recipe carries the v5 recipe contract, which older CLIs refuse
  rather than build without the modules.
- Every image build the CLI runs (`codefly build service`, `codefly build
  module`, `codefly ci build`, the build phase of `codefly ci run`, and a module
  render such as `codefly deploy gitops render`) runs `go mod download` and `go
  list -m all` for each declared module with the **host's** go toolchain, into a
  module cache of its own. A render does this for every service in its plan
  phase, before it builds the first image; a single-service build does it at
  its start.
- The fetch reaches a module exactly when the host's `go` does: `GOPRIVATE`,
  `GOPROXY`, `GONOSUMDB`, `NETRC` and git's configuration (credential helpers,
  `insteadOf` rewrites) are the host's. `go` must be on `PATH` when a recipe
  declares downloads.
- One git setting is the CLI's, not the host's: automatic repository maintenance
  is off in that cache (`maintenance.auto=false`, `gc.auto=0`, passed to git in
  the environment after whatever the host already configures there). A `git
  fetch` otherwise detaches `git maintenance run --auto`, which repacks the
  clone it just fetched into — and the go tool deepens that clone in the next
  fetch when it validates a pseudo-version (`--depth=1`, then every ref, then
  `--unshallow`). The maintenance rewrites `.git/shallow` while the unshallow is
  working from it, git refuses with `fatal: shallow file has changed since we
  read it`, and the go tool reports `invalid pseudo-version` — failing a render
  that was only downloading modules. The cache is deleted with the flow and each
  clone is pruned as soon as its modules are in the proxy tree, so maintaining
  it buys nothing and costs the fetch.
- A failed fetch is logged where it happens, with the go tool's own output (the
  git error, the missing credential, the incomplete `go.sum`), so the plain log
  names the cause without a `--debug` re-run.
- The build receives each fetched graph as the named build context the recipe
  declares (`--build-context gomodproxy=<cache>/cache/download`), which its
  Dockerfile reads as `GOPROXY=file://`. `GOPRIVATE`, which names module paths
  and is not a credential, is still passed as the `GOPRIVATE` build argument to
  a recipe that declares `ARG GOPRIVATE`, unless the recipe declares its own.

```sh
# A developer whose `go build` already reaches the private module.
GOPRIVATE=github.com/example-org/* codefly build service api

# A CI job: let the host's git reach the private repositories with the job's
# token; the prefetch uses it at the start of the render, and no build sees it.
git config --global url."https://x-access-token:${TOKEN}@github.com/example-org/".insteadOf "https://github.com/example-org/"
export GOPRIVATE=github.com/example-org/*
codefly deploy gitops render api --env staging
```

A recipe that declares no downloads (a `go-grpc` agent that predates the
declaration) fetches inside the build as it always did, now with no credential:
a private module there needs an authenticated `GOPROXY` or a newer agent.

### Startup container cleanup ownership

`run service` resolves its workspace and final naming scope before sweeping
containers. The regular cleanup pass is restricted to the exact canonical
`CODEFLY_HOME`, workspace path and resolved scope, including an explicitly empty scope. Agent processes
inherit this identity before they create containers. Containers from a different
home or workspace are never swept, even when their creator PID is absent.

Containers also carry a durable `codefly.recovery-namespace` label for their
stable caller host identity and canonical home/workspace. A later run can recover
explicitly ephemeral containers from a previous invocation even when its own generated scope differs,
as happens with SDK/test invocations. Live owners, stateful containers and
ledger-owned containers are preserved. This does not change which containers
agents mark ephemeral or make stateful containers disposable. Failed removals
leave the ownership labels available for retry.

Agents using the scoped-recovery Core API add `codefly.recovery-scope` at creation.
The agent acknowledges its inherited identity over gRPC. Docker initialization
fails before provisioning if that acknowledgement is absent or mismatched: rebuild
the agent against this CLI's pinned Core. Updating only the CLI does not update
installed agent binaries. Containers from older agents without both labels remain
untouched and require explicit recovery by container ID; startup never relabels them.
In the same scope, stopped orphans and running ephemeral orphans remain eligible,
while live owners, running stateful containers and session-ledger-owned containers are preserved. Startup
removal does not request deletion of volumes.

### Generate permissions

`codefly generate permissions [module]` reads the same digest-checked published
protobuf/OpenAPI method policies as authority delivery and emits
`permissions_gen.py` into each Python service's source tree (below), and
`permissions_gen.go` and `permissions_gen.ts` into each Go service's own Go
module: `<service>/<source-dir>/pkg/gen/permissions`, where `source-dir` is the
Go agent's setting (`code` unless the service declares another; its first
segment is where `go.mod` lives) and `pkg/gen` is the tree the go-grpc layout
generates its bindings into. Each service's table holds the methods its own
published contracts serve, plus the module contract's `foreign_methods` selected
for that `service`. Foreign methods without a service selector retain the legacy
behavior of appearing in every Go service's table. Their authority requirements
remain in the module-wide policy union. What an endpoint
serves is what the contract catalog (`contracts/api/catalog.codefly.json`)
records for it: the module's declared surface (`contracts.codefly.yaml`, see
[Generate contracts](#generate-contracts)), or every service of the endpoint's
package when it declares none. A method a published descriptor carries that no
endpoint serves (a protocol the module publishes for other modules to serve,
say, which those modules declare through their own `foreign_methods`) is in no
table and needs no policy; it is named in a note. Authority delivery reads the
same served set, so such a method is never delivered as the module's. A served
method with no policy fails by name. The TypeScript file
sits beside the Go file: no generator places TypeScript per service (`generate
client` writes a library). A Python service (a `python-*` agent) gets its own
table, of the same methods, as one Python file in its own source tree:
`<service>/<source-dir>/src/gen/permissions_gen.py`, where `source-dir` is
`code` unless the service declares another and is where `pyproject.toml` lives
(import it as `src.gen.permissions_gen`). It is what the service hands the
verifier as its declarations instead of typing them or re-reading its
descriptor. A Go service that publishes a contract but has no `go.mod` at its
Go source root, and a Python one with no `pyproject.toml` at its source root,
fail by name. `--output` writes the whole module's table, in Go and
TypeScript, to one directory instead. Go constants have type
`Permission`, with `Kind()` and `Action()` accessors; TypeScript constants carry
literal types; Python constants are `Permission(kind, action)` named tuples.
All include the method requirement table and any-checked-caller
marker (`Methods()` in Go, `Methods` in TypeScript, `METHODS` in Python, whose
rows are `MethodPolicy(any_checked_caller, requires, carries)`). A permission a
call may carry beyond what it requires (the hop policy's
`carries`) is a constant like any other, and its method's row names it apart
from what the call requires (`Carries` in Go, `carries` in TypeScript and
Python), so the service performing that effect checks it by name. A
`foreign_methods` entry says what its call carries with `carries:`, and its row
holds it like any other.

A Go service whose `go.mod` requires the authority's hop library
(`github.com/codefly-dev/authority/libraries/hop/go`) also gets
`declarations_gen.go` beside its table: `Declarations()`, the same rows as the
module-side verifier reads them. Pass it to the verifier
(`hop.NewVerifier(..., hop.Declarations(permissions.Declarations()))`). The
verifier otherwise learns what a method declares from the policy option on the
descriptors the binary registers, and a method of a protocol the module does
not own has none: without this its declaration never reaches the verifier, and
a call to it selects nothing. A Python service passes its `METHODS` rows to its
verifier's `declarations` the same way. A table generated before
this holds no `Carries`: regenerate it. Identifier collisions and invalid
policies fail by name.

After editing an RPC, run `codefly generate contracts --permissions` to update
both contracts and permissions. CI runs the same command with `--check`; it
regenerates contracts for comparison and checks permission files without changing
them. `generate permissions --check` checks only against the published contracts,
so it cannot by itself detect an unpublished proto edit. With no flags it checks
every default destination; with `--output` it checks that one directory. Missing
files count as drift. Standalone generation is also available for published dependency packages.

Run/refresh permission preflight also detects changed source trees against each
existing published protobuf endpoint's recorded snapshot. It warns during local
adoption and refuses strict source-backed delivery, naming the command to
re-export. This comparison does not compile source, inspect external imports,
or prove generated output freshness; keep the CI regeneration check above.
Published package dependencies do not require local source trees.

Permission generation is available through the CLI; no separate MCP generator
was added. MCP run/test use the same composition preflight as their CLI paths.

A module with multiple published protobuf services selects the serving service
on each `foreign_methods` entry with `service:`. The hop routes it only to that
service's published gRPC/Connect listeners. An absent selector requires exactly
one such service; unknown or non-protobuf selections are refused. This does not
change a method's authority policy or authorize shadowing a published method.

### Environment build images

`codefly environment images <env> --file images.yaml` replaces the environment's
image-selection policy; `--dry-run` shows the workspace diff and `{}` clears it.
The same `build-images` object can arrive through `environment import` from
infra-kit's coordinate contract, with `requires_capabilities: [build-image-bindings]`.
An imported policy replaces the whole object so removed overrides cannot linger.
An omitted object preserves an operator-owned policy; an explicit `{}` clears it.

```yaml
registries:
  docker.io: registry.example/approved-public
# Keys name an agent type, not its release version.
types:
  codefly.dev/go-grpc:
    runtime:
      reference: registry.example/approved/alpine@sha256:<approved-index-digest>
      variant: alpine3.23-musl
services:
  payments/api:
    runtime:
      reference: registry.example/payments/alpine@sha256:<qualified-index-digest>
      variant: alpine3.23-musl
```

Replace the example digests with actual 64-character SHA256 index digests.
A service's role wins over the type's role; otherwise registry relocation applies
to the agent's default, preserving its digest and repository path. Explicit
replacement references are already destinations and are not relocated again.
This differs from `registry.mirrors`: relocation renders the destination into
the recipe and makes no upstream fallback claim. Output images still use
`registry.url`. Host Docker credentials authenticate selected registries; policy
contains no credentials.

The running agent must advertise `base-image-bindings/v1` and its loaded service's
roles and recipe variants. Go services expose a stable `runtime` input, so one
type-wide binding covers native and static services. Native services use it as
the final-stage base; static services use it only to assemble files for scratch. Selecting the wrong role or an unsupported variant refuses. The CLI
checks FROM, external COPY, RUN mount sources and the Dockerfile frontend against
the selected references before prefetch/build. Agents render recipes; the CLI
does not rewrite them. Existing agents without this contract continue to work
when no policy applies, and refuse when one does.

Effective bindings enter the image input digest, base-input label and
`org.codefly.build.image-bindings` label. Policy builds use input-qualified tags,
so they neither overwrite an owner release nor reuse its image merely because
its application source is unchanged. This is image selection, not package-source
restriction, network isolation, automatic Wolfi adaptation or CVE clearance.
Qualify replacement contents and every target architecture before adoption;
a variant declaration alone does not prove an image's ABI or tools.

## Automatic agent update checks

Workspace service operations check agent release freshness before execution:
`run service/workspace/job/command`, `build service/module`, and
`deploy service/module/gitops render`. The check covers the enclosing workspace's
service agents, including composed modules. It does not update the CLI executable,
solution executors, Runnable executors, or already-running processes.

Set `--agent-updates=check|auto|require-current|off`. Precedence is the explicit
flag, `CODEFLY_AGENT_UPDATES`, workspace `agent-update-policy`, then `check`.

- `check` reports newer stable releases without changing manifests. Discovery
  failure prints “freshness unknown” and allows the operation to continue.
- `auto` validates candidates through the existing live agent protocol check,
  then saves exact selections before run/build. It preserves service YAML and
  uses workspace agent overrides for composed modules. Review and commit changes.
  Files are saved atomically individually; an I/O failure can leave earlier files
  updated. Deployment rejects this mode: update, rebuild, and validate first.
- `require-current` refuses outdated selections or failed discovery, without
  modifying selections. Use it in CI and deployments requiring freshness.
- `off` skips discovery. Local-agent mode skips default advisory checks and
  refuses explicit `auto` or `require-current`.

For persistent opt-in, add `agent-update-policy: auto` to
`workspace.codefly.yaml`; use `--agent-updates=require-current` when deploying.
Explicit prerelease/development pins are preserved, and selections never downgrade.
Checks reuse the release resolver, deduplicate identical selections per invocation,
and have a 30-second discovery/admission deadline after workspace loading. A local
fallback cannot establish freshness. Available releases are advisory candidates;
auto additionally checks their downloadable binaries and live protocol before writing.

### Editable development folders

From a composition directory, run `codefly dev gather ../development` with a
new destination outside the source repository. Use `--workspace DIR` to select
a nested composition, such as `solutions/notes/playground`. Gather starts from
the committed revision of the source checkout and prints the gathered workspace
directory. Repeating the command for that revision reuses the folder. If the
source has advanced, gather reports both commits before cloning. Review local
work with `codefly dev status` in the original folder and choose a new
destination to gather the new revision. Each distinct repository and revision has its own editable checkout.
Imported workspaces resolve inside the folder and a machine-local overlay
selects module subdirectories. Use the composition's normal run or Make target
from its usual location in the gathered tree.

Run `codefly dev status` anywhere inside the folder to see each checkout's
origin, base revision, current commit, and working changes. Commit edits in the
repositories that own them, then use `codefly dev push --branch feature/my-work`
to push the committed changes. Git enforces fast-forward pushes. The output
reports each successful repository separately if another push fails. Release
and consumer pin updates follow the repositories' usual workflows.

### Run a solution playground

From the solution directory, use `codefly run playground`. The
`playground.codefly.yaml` beside the solution selects its workspace,
environment, service roots, dependency exclusions, and frontend preparation.
Codefly generates runnable bindings inside that workspace, installs each
declared frontend's locked dependencies, runs its named npm scripts in order,
checks its declared artifact, and starts the selected services.
Use `--naming-scope NAME` for concurrent runs, `--headless` for unattended
runs, and `--` before additional run-service flags. Use `--bindings-only`
to refresh bindings without launching the playground.
