package run

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	agentservices "github.com/codefly-dev/core/agents/services"
	runtimev1 "github.com/codefly-dev/core/generated/go/codefly/services/runtime/v1"
	coreservices "github.com/codefly-dev/core/services"
	"google.golang.org/grpc/credentials/insecure"

	compositionv1 "github.com/codefly-dev/authority/libraries/authority-client/go/gen/host/composition/v1"
	solutionhost "github.com/codefly-dev/authority/libraries/solutionhost/go"
	"github.com/codefly-dev/cli/pkg/composition"
	"github.com/codefly-dev/cli/pkg/gitops"
	"github.com/codefly-dev/cli/pkg/orchestration"
	"github.com/codefly-dev/cli/pkg/run/identity"
	"github.com/codefly-dev/cli/pkg/solutionrun"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/wool"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type admissionFlow struct {
	pairedLauncherFlow
	selected []string
}

func (f *admissionFlow) LocalAuthorityServices() []string { return f.selected }
func (f *admissionFlow) ReadyEndpointCarriers(_ context.Context, module string, _ *basev1.NetworkAccess, ready []string) (map[string]string, error) {
	carriers := map[string]string{}
	for _, unique := range ready {
		ref, _ := resources.ParseServiceWithOptionalModule(unique)
		key := resources.EndpointAsEnvironmentVariableKey(&resources.EndpointInformation{Module: module, Service: ref.Name, Name: "http", API: "http"})
		carriers[key] = "http://" + f.address
	}
	return carriers, nil
}

type admissionPeer struct {
	compositionv1.UnimplementedCompositionServiceServer
	mu        sync.Mutex
	manifests []*solutionhost.ModuleManifest
}

func (p *admissionPeer) ApplyManifest(_ context.Context, req *compositionv1.ApplyManifestRequest) (*compositionv1.ApplyManifestResponse, error) {
	m, err := solutionhost.ManifestFromVerified(req.GetCarrier().GetDocument())
	if err != nil {
		return nil, err
	}
	p.mu.Lock()
	p.manifests = append(p.manifests, m)
	p.mu.Unlock()
	return &compositionv1.ApplyManifestResponse{Generation: m.Generation}, nil
}

func (p *admissionPeer) snapshots() []*solutionhost.ModuleManifest {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*solutionhost.ModuleManifest(nil), p.manifests...)
}

func admissionLauncher(t *testing.T) (*launcher, *admissionPeer) {
	t.Helper()
	workspace, env := writeHostedNativeWorkspace(t)
	moduleFile := filepath.Join(workspace.Dir(), "modules", "model", resources.ModuleConfigurationName)
	require.NoError(t, os.WriteFile(moduleFile, []byte("kind: module\nname: model\nservices:\n  - name: model\ninterface:\n  endpoints:\n    - service: model\n      endpoint: rest\n      implements: [codefly.dev/composition@1.0.0]\n"), 0600))
	workspace = composeModule(t, workspace, "alpha")
	workspace = composeModule(t, workspace, "beta")
	for _, name := range []string{"alpha", "beta"} {
		dir := filepath.Join(workspace.Dir(), "modules", name)
		require.NoError(t, os.WriteFile(filepath.Join(dir, "module.package.codefly.yaml"), []byte("kind: module-package\nschema: codefly/module-package/v1\nid: example/"+name+"\nversion: 1.0.0\nminimum-codefly-version: '>=0.0.0'\nartifact-roots: [services]\ncontracts:\n  composition: '>=1.0'\n"), 0600))
		path := filepath.Join(dir, "services", "api", resources.ServiceConfigurationName)
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(path, append(body, []byte("endpoints:\n  - name: http\n    api: http\n    visibility: internal\n")...), 0600))
	}
	var err error
	workspace, err = resources.LoadWorkspaceFromDir(t.Context(), workspace.Dir())
	require.NoError(t, err)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	peer := &admissionPeer{}
	server := grpc.NewServer()
	compositionv1.RegisterCompositionServiceServer(server, peer)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	signer, err := solutionhost.NewInMemorySigner("test", key)
	require.NoError(t, err)
	vouch, err := identity.Start(env.Host.TrustDomain, env.Host.Audience, t.TempDir())
	require.NoError(t, err)
	identities, err := gitops.ResolveNativeIdentities(t.Context(), workspace, env)
	require.NoError(t, err)
	flow := &admissionFlow{pairedLauncherFlow: pairedLauncherFlow{fakeLauncherFlow: fakeLauncherFlow{ready: func(string) bool { return true }}, address: listener.Addr().String()}, selected: []string{"model/model", "alpha/api", "beta/api"}}
	cluster := &launcher{workspace: workspace, env: env, signer: signer, vouch: vouch, identities: identities, stateDir: t.TempDir(), hostModule: "model", hostService: "model", hostEndpoint: "rest", flow: flow, running: map[string]bool{}, delivered: map[string]*solutionhost.ModuleManifest{}, schedule: testDeliverySchedule, stop: make(chan struct{})}
	cluster.declare(identities)
	t.Cleanup(cluster.close)
	return cluster, peer
}

// Exercise the same begin/admit/complete contract that Runner.Start owns.
func admitRuntimeAttempt(t *testing.T, cluster *launcher, service *resources.Service) (func(bool), error) {
	t.Helper()
	attempt, err := cluster.beginRuntimeStart(t.Context(), service)
	if err != nil {
		return attempt.Complete, err
	}
	if attempt.Admit != nil {
		err = attempt.Admit(t.Context())
	}
	return attempt.Complete, err
}

func TestAdmissionPrecedesStartAndFailureDoesNotWithdraw(t *testing.T) {
	cluster, peer := admissionLauncher(t)
	service, err := cluster.composed().LoadService(t.Context(), &resources.ServiceWithModule{Module: "alpha", Name: "api"})
	require.NoError(t, err)
	finish, err := admitRuntimeAttempt(t, cluster, service)
	require.NoError(t, err)
	snapshots := peer.snapshots()
	require.Len(t, snapshots, 2, "both selected audiences must be applied before Start")
	for _, m := range snapshots {
		require.NotEmpty(t, m.Workloads)
		require.Empty(t, m.Endpoints)
		require.False(t, m.Removed)
	}
	finish(false)
	_, projected := cluster.vouch.Projected("alpha/api")
	require.False(t, projected)
	require.Len(t, cluster.declaredIdentities("alpha"), 1, "failed Start retains selected membership")
	finish, err = admitRuntimeAttempt(t, cluster, service)
	require.NoError(t, err)
	_, projected = cluster.vouch.Projected("alpha/api")
	require.True(t, projected)
	for _, m := range peer.snapshots() {
		require.False(t, m.Removed)
		require.EqualValues(t, 1, m.Generation)
	}
	finish(true)
	require.Eventually(t, func() bool {
		for _, m := range peer.snapshots() {
			if m.Alias == "alpha" && len(m.Endpoints) > 0 {
				return true
			}
		}
		return false
	}, time.Second, time.Millisecond)
}

func TestStaleStartCompletionCannotChangeNewAttempt(t *testing.T) {
	cluster, peer := admissionLauncher(t)
	service, err := cluster.composed().LoadService(t.Context(), &resources.ServiceWithModule{Module: "alpha", Name: "api"})
	require.NoError(t, err)
	old, err := admitRuntimeAttempt(t, cluster, service)
	require.NoError(t, err)
	current, err := admitRuntimeAttempt(t, cluster, service)
	require.NoError(t, err)
	old(false)
	_, projected := cluster.vouch.Projected("alpha/api")
	require.True(t, projected)
	old(true)
	cluster.mu.Lock()
	ready := cluster.running["alpha/api"]
	cluster.mu.Unlock()
	require.False(t, ready)
	for _, m := range peer.snapshots() {
		require.Empty(t, m.Endpoints)
	}
	current(false)
}

func TestNativeAuthorityOrdersHostWithoutAuthoredDependency(t *testing.T) {
	cluster, _ := admissionLauncher(t)
	workspace := cluster.composed()
	module, err := workspace.LoadModuleFromName(t.Context(), "alpha")
	require.NoError(t, err)
	service, err := module.LoadServiceFromName(t.Context(), "api")
	require.NoError(t, err)
	flow, err := orchestration.NewFlow(t.Context(), workspace, module, service, cluster.env, orchestration.RunMode,
		orchestration.WithRunModuleClosure("alpha"), NativeAuthorityPrerequisites(cluster.env))
	require.NoError(t, err)
	run, err := flow.World().Dependencies.ForStage(resources.StageRun)
	require.NoError(t, err)
	order, err := run.OrderTo(t.Context(), "alpha/api")
	require.NoError(t, err)
	require.Len(t, order, 1)
	require.Equal(t, "model/model", order[0].Unique)
	build, err := flow.World().Dependencies.ForStage(resources.StageBuild)
	require.NoError(t, err)
	order, err = build.OrderTo(t.Context(), "alpha/api")
	require.NoError(t, err)
	require.Empty(t, order)
}

// writeTargetBinding gives alpha one binding, read-target, addressed to the
// audience the composition names.
func writeTargetBinding(t *testing.T, cluster *launcher, audience string) {
	t.Helper()
	contract := "schema: codefly/module-contract/v1\nprincipal: alpha\nnamespaces: []\nqueues: []\ndestinations: []\nscope_ceilings: []\nbindings:\n  - id: read-target\n    operations: [invoke]\n    audience: {from: target/read-audience}\n    scope_ceiling:\n      invoke:\n        - resource_kind: target.item\n          actions: [read]\n"
	configDir := filepath.Join(cluster.composed().Dir(), "configurations", "local")
	require.NoError(t, os.MkdirAll(configDir, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(configDir, "target.env"), []byte("READ_AUDIENCE="+audience+"\n"), 0600))
	path := filepath.Join(cluster.composed().Dir(), "modules", "alpha", "module.contract.codefly.yaml")
	require.NoError(t, os.WriteFile(path, []byte(contract), 0600))
}

// A binding to the host's own module could never be served: the run declares
// that module to no authority, so admission refuses the whole selection
// before sending any manifest.
func TestAdmissionRefusesBindingToHostBeforeSending(t *testing.T) {
	cluster, peer := admissionLauncher(t)
	writeTargetBinding(t, cluster, "model")
	err := cluster.admitSelected(t.Context())
	require.ErrorContains(t, err, "binding read-target targets model, the host's own module")
	require.Empty(t, peer.snapshots(), "validate the entire selection before applying any manifest")
}

// A run composes a unit and only the modules it consumes: a binding to a
// module outside the run, or to one selected only through services with no
// identity workload, does not stop startup. It is delivered as declared, for
// the authority to decide at call time; every selected module is admitted
// with its own workloads only; a binding outside the run is said once.
func TestAdmissionDeliversBindingsOutsideTheRunAsDeclared(t *testing.T) {
	for _, audience := range []string{"missing", "store", "beta"} {
		t.Run(audience, func(t *testing.T) {
			cluster, peer := admissionLauncher(t)
			flow, ok := cluster.flow.(*admissionFlow)
			require.True(t, ok)
			flow.selected = append(flow.selected, "store/db") // a datastore: selected, no identity workload
			writeTargetBinding(t, cluster, audience)
			capture := &refreshLogCapture{}
			provider := wool.New(context.Background(), &wool.Resource{}).WithLogger(capture)
			defer provider.Done()
			ctx := provider.Inject(t.Context())
			for range 2 { // admission repeats on every start
				require.NoError(t, cluster.admitSelected(ctx))
			}
			admitted := map[string]bool{}
			for _, m := range peer.snapshots() {
				admitted[m.Alias] = true
				require.NotNil(t, m.Authority)
				require.Len(t, m.Workloads, 1)
				require.Equal(t, "api", m.Workloads[0].Service, "an identity is declared for a selected workload only")
				if m.Alias != "alpha" {
					continue
				}
				require.Len(t, m.Authority.Bindings, 1)
				require.Equal(t, "read-target", m.Authority.Bindings[0].ID)
				require.Equal(t, audience, m.Authority.Bindings[0].Audience, "the binding is delivered as declared")
			}
			require.Equal(t, map[string]bool{"alpha": true, "beta": true}, admitted, "only selected modules with an identity workload are admitted")
			said := strings.Count(strings.Join(capture.messages, "\n"), "binding read-target targets "+audience+", which is not part of this run")
			if audience == "missing" {
				require.Equal(t, 1, said, "a binding outside the run is said, once")
			} else {
				require.Zero(t, said, "a binding to a selected module is part of the run")
			}
		})
	}
}

func TestFailedPreparationRemovesPublishedRoutesAndKeepsSibling(t *testing.T) {
	for _, overlap := range []bool{false, true} {
		t.Run(fmt.Sprint(overlap), func(t *testing.T) {
			cluster, peer := admissionLauncher(t)
			load := func(name string) *resources.Service {
				service, err := cluster.composed().LoadService(t.Context(), &resources.ServiceWithModule{Module: name, Name: "api"})
				require.NoError(t, err)
				return service
			}
			for _, name := range []string{"alpha", "beta"} {
				finish, err := admitRuntimeAttempt(t, cluster, load(name))
				require.NoError(t, err)
				finish(true)
			}
			latest := func() map[string]*solutionhost.ModuleManifest {
				out := map[string]*solutionhost.ModuleManifest{}
				for _, m := range peer.snapshots() {
					out[m.Alias] = m
				}
				return out
			}
			require.Eventually(t, func() bool {
				m := latest()
				return m["alpha"] != nil && m["beta"] != nil && len(m["alpha"].Endpoints) > 0 && len(m["beta"].Endpoints) > 0
			}, time.Second, time.Millisecond)
			ctx, cancel := context.WithCancel(t.Context())
			attempt, err := cluster.beginRuntimeStart(ctx, load("alpha"))
			require.NoError(t, err)
			if overlap {
				old := attempt
				attempt, err = cluster.beginRuntimeStart(ctx, load("alpha"))
				require.NoError(t, err)
				old.Complete(false)
			}
			cancel() // Preparation failed before Admit. Cleanup still has to replace routes.
			attempt.Complete(false)
			require.Eventually(t, func() bool {
				m := latest()
				return len(m["alpha"].Endpoints) == 0 && len(m["beta"].Endpoints) > 0
			}, time.Second, time.Millisecond)
			_, projected := cluster.vouch.Projected("alpha/api")
			require.False(t, projected)
			_, projected = cluster.vouch.Projected("beta/api")
			require.True(t, projected)
			for _, m := range latest() {
				require.False(t, m.Removed)
				require.Len(t, m.Workloads, 1)
			}

		})
	}
}

func TestRuntimeOverridesDoNotIssueOrRestoreCredentials(t *testing.T) {
	cluster, _ := admissionLauncher(t)
	service, err := cluster.composed().LoadService(t.Context(), &resources.ServiceWithModule{Module: "alpha", Name: "api"})
	require.NoError(t, err)
	path := cluster.runtimeOverrides(service)[gitops.WorkloadTokenFileVariable]
	require.NotEmpty(t, path)
	require.NoFileExists(t, path)
	_, projected := cluster.vouch.Projected("alpha/api")
	require.False(t, projected)
	attempt, err := cluster.beginRuntimeStart(t.Context(), service)
	require.NoError(t, err)
	require.FileExists(t, path)
	attempt.Complete(false)
	require.Equal(t, path, cluster.runtimeOverrides(service)[gitops.WorkloadTokenFileVariable])
	_, projected = cluster.vouch.Projected("alpha/api")
	require.False(t, projected, "late environment preparation cannot restore refresh membership")
}

// A real Runner and the real launcher share a World here. The controlled peer
// observes signed delivery before the actual Runtime.Start RPC.
type admittedRuntimePeer struct {
	runtimev1.UnimplementedRuntimeServer
	composition   *admissionPeer
	starts, stops atomic.Int32
}

func (p *admittedRuntimePeer) Load(context.Context, *runtimev1.LoadRequest) (*runtimev1.LoadResponse, error) {
	return &runtimev1.LoadResponse{Status: &runtimev1.LoadStatus{State: runtimev1.LoadStatus_READY}}, nil
}
func (p *admittedRuntimePeer) Init(context.Context, *runtimev1.InitRequest) (*runtimev1.InitResponse, error) {
	return &runtimev1.InitResponse{Status: &runtimev1.InitStatus{State: runtimev1.InitStatus_READY}}, nil
}
func (p *admittedRuntimePeer) Start(_ context.Context, req *runtimev1.StartRequest) (*runtimev1.StartResponse, error) {
	if len(p.composition.snapshots()) < 2 {
		return nil, fmt.Errorf("Start preceded selected declarations")
	}
	if _, err := os.Stat(req.GetOverrides()[gitops.WorkloadTokenFileVariable]); err != nil {
		return nil, err
	}
	p.starts.Add(1)
	return &runtimev1.StartResponse{Status: &runtimev1.StartStatus{State: runtimev1.StartStatus_STARTED}}, nil
}
func (p *admittedRuntimePeer) Stop(context.Context, *runtimev1.StopRequest) (*runtimev1.StopResponse, error) {
	p.stops.Add(1)
	return &runtimev1.StopResponse{Status: &runtimev1.StopStatus{State: runtimev1.StopStatus_SUCCESS}}, nil
}

func TestRunnerFailureReplacesLauncherRoutes(t *testing.T) {
	cluster, composition := admissionLauncher(t)
	workspace := cluster.composed()
	module, err := workspace.LoadModuleFromName(t.Context(), "alpha")
	require.NoError(t, err)
	service, err := module.LoadServiceFromName(t.Context(), "api")
	require.NoError(t, err)
	flow, err := orchestration.NewFlow(t.Context(), workspace, module, service, cluster.env, orchestration.RunMode)
	require.NoError(t, err)
	flow.WithTemporaryPorts(true)
	world := flow.World()
	world.BeginRuntimeStart, world.RuntimeOverrides = cluster.beginRuntimeStart, cluster.runtimeOverrides
	world.BeforeRuntimeStop = cluster.close
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	peer := &admittedRuntimePeer{composition: composition}
	server := grpc.NewServer()
	runtimev1.RegisterRuntimeServer(server, peer)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient(listener.Addr().String(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	id, err := service.Identity()
	require.NoError(t, err)
	id.Workspace = workspace.Name
	instance := &coreservices.Instance{Workspace: workspace, Module: module, Service: service, Identity: id}
	instance.Runtime = &coreservices.RuntimeInstance{Instance: instance, Runtime: agentservices.NewRuntimeAgentClient(conn)}
	runner, err := orchestration.NewRunner(t.Context(), instance, world)
	require.NoError(t, err)
	runner.WithRuntimeContext(resources.RuntimeContextNative)
	_, err = runner.Load(t.Context())
	require.NoError(t, err)
	_, err = runner.Init(t.Context())
	require.NoError(t, err)
	_, projected := cluster.vouch.Projected("alpha/api")
	require.False(t, projected, "Init carries only a path")
	_, err = runner.Start(t.Context())
	require.NoError(t, err)
	latestReady := func() bool {
		ready := false
		for _, m := range composition.snapshots() {
			if m.Alias == "alpha" {
				ready = len(m.Endpoints) > 0
			}
		}
		return ready
	}
	require.Eventually(t, latestReady, time.Second, time.Millisecond)
	// A file-triggered restart stops the already-serving process and inits
	// the same native runner before asking the host to admit its new start.
	_, err = runner.Stop(t.Context())
	require.NoError(t, err)
	_, err = runner.Init(t.Context())
	require.NoError(t, err)
	_, err = runner.Start(t.Context())
	require.NoError(t, err)
	require.EqualValues(t, 2, peer.starts.Load())
	require.Eventually(t, latestReady, time.Second, time.Millisecond)
	runner.WithOutputEnv(t.TempDir())
	_, err = runner.Start(t.Context())
	require.Error(t, err, "request preparation fails after stopping the previous process")
	require.EqualValues(t, 2, peer.starts.Load())
	require.EqualValues(t, 2, peer.stops.Load())
	require.Eventually(t, func() bool { return !latestReady() }, time.Second, time.Millisecond)
	_, projected = cluster.vouch.Projected("alpha/api")
	require.False(t, projected)
	for _, m := range composition.snapshots() {
		require.False(t, m.Removed)
	}
	require.NoError(t, flow.Stop())
	select {
	case <-cluster.stop:
	default:
		t.Fatal("Flow.Stop did not stop launcher")
	}
}

// A contract published after the hop's routes were frozen is never delivered
// behind them: startup admission and readiness delivery re-check the routing
// snapshot under the delivery lock and send nothing when it moved.
func TestAdmissionAndDeliveryRefuseAMovedRoutingSnapshot(t *testing.T) {
	cluster, peer := admissionLauncher(t)
	flow, ok := cluster.flow.(*admissionFlow)
	require.True(t, ok)
	flow.routing = fmt.Errorf("published hop routes changed: stop and restart this Codefly run to adopt them")
	service, err := cluster.composed().LoadService(t.Context(), &resources.ServiceWithModule{Module: "alpha", Name: "api"})
	require.NoError(t, err)
	_, err = admitRuntimeAttempt(t, cluster, service)
	require.ErrorContains(t, err, "deliver no policy table behind the hop's routes")
	require.ErrorContains(t, err, "stop and restart")
	cluster.delivered["alpha"] = &solutionhost.ModuleManifest{}
	cluster.running["alpha/api"] = true
	require.ErrorContains(t, cluster.deliverReadiness(t.Context(), "alpha", true), "stop and restart")
	require.Empty(t, peer.snapshots(), "nothing is sent behind moved routes")
}

func TestExternalWorkloadIsAdmittedWithoutPublishingReadiness(t *testing.T) {
	cluster, peer := admissionLauncher(t)
	service, err := cluster.workspace.LoadService(t.Context(), &resources.ServiceWithModule{Module: "alpha", Name: "api"})
	require.NoError(t, err)
	abandon, err := cluster.prepareExternalWorkload(t.Context(), service)
	require.NoError(t, err)
	t.Cleanup(abandon)
	require.Empty(t, cluster.startedIdentities("alpha"))
	require.NotEmpty(t, cluster.runtimeOverrides(service)[gitops.WorkloadTokenFileVariable])
	found := false
	for _, manifest := range peer.snapshots() {
		if manifest.Alias != "alpha" {
			continue
		}
		found = true
		require.NotEmpty(t, manifest.Workloads)
		require.Empty(t, manifest.Endpoints, "externally driven root has no observed listener")
	}
	require.True(t, found)
}

func TestFailedExternalPreparationReleasesRefresh(t *testing.T) {
	cluster, _ := admissionLauncher(t)
	service, err := cluster.workspace.LoadService(t.Context(), &resources.ServiceWithModule{Module: "alpha", Name: "api"})
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = cluster.prepareExternalWorkload(ctx, service)
	require.Error(t, err)
	_, projected := cluster.vouch.Projected("alpha/api")
	require.False(t, projected, "failed preparation removes refresh membership")
}

// A declared page is part of what a module is: the authority admits a module's
// roles only beside its page, so admission names the page's bundle, built
// before the first consumer starts, rather than deferring it to the ready
// delivery. The ready delivery reuses the bundle retained for those inputs.
func TestAdmissionCarriesADeclaredPage(t *testing.T) {
	cluster, peer := admissionLauncher(t)
	dir := filepath.Join(cluster.composed().Dir(), "modules", "alpha")
	moduleFile := filepath.Join(dir, resources.ModuleConfigurationName)
	body, err := os.ReadFile(moduleFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(moduleFile, append([]byte("service-entry: api\n"), body...), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "services", "api", solutionrun.FrontendFileName), []byte("title: Alpha\norder: 1\nexposed_module: ./Page\nhost_contract: 1\n"), 0o600))
	remote := filepath.Join(dir, "services", "fe-remote")
	require.NoError(t, os.MkdirAll(remote, 0o755))
	for name, content := range map[string]string{"package.json": `{"scripts":{"build":"owner-build"}}`, "package-lock.json": `{"lockfileVersion":3}`, "Page.tsx": "page"} {
		require.NoError(t, os.WriteFile(filepath.Join(remote, name), []byte(content), 0o600))
	}
	bin := t.TempDir()
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	builds := filepath.Join(t.TempDir(), "builds")
	fakeTool(t, bin, "npm", `case "$*" in
ci) mkdir -p node_modules ;;
"run build") echo build >> `+builds+` && mkdir -p dist && printf '{}' > dist/mf-manifest.json ;;
esac
`)
	workspace, err := resources.LoadWorkspaceFromDir(t.Context(), cluster.composed().Dir())
	require.NoError(t, err)
	cluster.workspace = workspace

	require.NoError(t, cluster.admitSelected(t.Context()))
	pages := map[string]*solutionhost.FrontendPayload{}
	for _, m := range peer.snapshots() {
		if m.Frontend != nil {
			pages[m.Alias] = m.Frontend.Payload
		}
	}
	require.Len(t, pages, 1, "only the module that declares a page is admitted with one")
	require.NotNil(t, pages["alpha"], "admission names the page's bundle")
	require.NotEmpty(t, pages["alpha"].Digest)

	require.NoError(t, cluster.admitSelected(t.Context()))
	ran, err := os.ReadFile(builds)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(ran), "build"), "unchanged inputs reuse the retained bundle")

	// Both modules have been admitted. A backend restart must keep serving
	// alpha's already-delivered page until its next ready frontend delivery.
	api, err := workspace.LoadService(t.Context(), &resources.ServiceWithModule{Module: "beta", Name: "api"})
	require.NoError(t, err)
	finish, err := admitRuntimeAttempt(t, cluster, api)
	require.NoError(t, err)
	finish(true)
	require.Eventually(t, func() bool {
		for _, snapshot := range peer.snapshots() {
			if snapshot.Alias == "beta" && len(snapshot.Endpoints) > 0 {
				return true
			}
		}
		return false
	}, time.Second, time.Millisecond)
	require.NoError(t, os.WriteFile(filepath.Join(remote, "Page.tsx"), []byte("edited"), 0o600))
	finish, err = admitRuntimeAttempt(t, cluster, api)
	require.NoError(t, err)
	finish(true)
	ran, err = os.ReadFile(builds)
	require.NoError(t, err)
	require.Equal(t, 1, strings.Count(string(ran), "build"), "restarting beta should not build alpha's edited frontend")
	require.NoError(t, cluster.deliver(t.Context(), "alpha"))
	ran, err = os.ReadFile(builds)
	require.NoError(t, err)
	require.Equal(t, 2, strings.Count(string(ran), "build"), "alpha still publishes its own changes")
	cache := composition.ArtifactCacheDir(cluster.composed().Dir())
	require.NoError(t, os.Remove(filepath.Join(cache, strings.TrimPrefix(string(pages["alpha"].Digest), "sha256:"))))
	finish, err = admitRuntimeAttempt(t, cluster, api)
	require.NoError(t, err)
	finish(true)
	ran, err = os.ReadFile(builds)
	require.NoError(t, err)
	require.Equal(t, 3, strings.Count(string(ran), "build"), "a missing archive must be rebuilt before admission")
	require.True(t, cluster.frontendRetained(string(pages["alpha"].Digest)))
}

// A page the host bundles is admitted with the module, as a remote page is:
// the authority admits a module's roles only beside its page, and such a page
// has no bundle for admission to wait on. Before, admission (and a failed
// start's delivery) read "no bundle yet" as "defer the page" and delivered the
// module's roles with no frontend, which the host refuses: "module declares
// roles and no page". The declaration is module-model-gateway's at d7ecda3a
// (modules/model/services/model/solution.frontend.codefly.yaml) byte for byte,
// and its module names the entry service the way that module does.
func TestAdmissionCarriesAPageTheHostBundles(t *testing.T) {
	cluster, peer := admissionLauncher(t)
	dir := filepath.Join(cluster.composed().Dir(), "modules", "alpha")
	moduleFile := filepath.Join(dir, resources.ModuleConfigurationName)
	body, err := os.ReadFile(moduleFile)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(moduleFile, append([]byte("service-entry: api\n"), body...), 0o600))
	declaration := `# The module's page, as the manifest delivers it: the installed-models page the
# host BUNDLES from this module's package (frontend/packages/model-ui, the
# package and export ../../frontend.codefly.yaml names for the host's build),
# not a Module Federation remote the host loads — so ` + "`bundled`" + `, and no
# exposed_module, host_contract or payload (core solutionhost.Frontend). With
# the page declared here the authority admits the three standard roles
# ../../module.contract.codefly.yaml declares, and the host offers the page to
# their holders. Core's reader (ParseFrontend) holds this file to the block's
# rules; the CLI delivers it unchanged in the signed manifest.
title: Installed models
order: 60
bundled:
  package: "@northwind/model-ui"
  export: modelFrontendPlugin
`
	require.NoError(t, os.WriteFile(filepath.Join(dir, "services", "api", solutionrun.FrontendFileName), []byte(declaration), 0o600))
	workspace, err := resources.LoadWorkspaceFromDir(t.Context(), cluster.composed().Dir())
	require.NoError(t, err)
	cluster.workspace = workspace
	bundled := &solutionhost.FrontendBundled{Package: "@northwind/model-ui", Export: "modelFrontendPlugin"}
	pageOf := func(m *solutionhost.ModuleManifest) *solutionhost.Frontend {
		require.NotNil(t, m.Frontend, "module %s generation %d is delivered without its page", m.Alias, m.Generation)
		return m.Frontend
	}

	require.NoError(t, cluster.admitSelected(t.Context()))
	var admitted *solutionhost.ModuleManifest
	for _, m := range peer.snapshots() {
		if m.Alias == "alpha" {
			admitted = m
		}
	}
	require.NotNil(t, admitted, "alpha is admitted")
	page := pageOf(admitted)
	require.Equal(t, bundled, page.Bundled, "admission carries the page the host bundles")
	require.Nil(t, page.Payload, "the host builds it, so it names no payload")

	// A failed start delivers the module again before it is ready; the page
	// is still part of what the module is.
	require.NoError(t, cluster.deliverReadiness(t.Context(), "alpha", true))
	snapshots := peer.snapshots()
	require.Equal(t, bundled, pageOf(snapshots[len(snapshots)-1]).Bundled, "a failed start keeps the page the host bundles")
}
