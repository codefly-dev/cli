package run

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	compositionv1 "github.com/codefly-dev/authority/libraries/authority-client/go/gen/host/composition/v1"
	solutionhost "github.com/codefly-dev/authority/libraries/solutionhost/go"
	"github.com/codefly-dev/cli/pkg/environments"
	"github.com/codefly-dev/cli/pkg/gitops"
	"github.com/codefly-dev/cli/pkg/orchestration"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/wool"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

var testDeliverySchedule = deliverySchedule{Deadline: 2 * time.Second, FirstBackoff: time.Millisecond, MaxBackoff: 5 * time.Millisecond}

func testDelivery(ready, deliver func(context.Context) error) hostDelivery {
	return hostDelivery{schedule: testDeliverySchedule, ready: ready, deliver: deliver, log: wool.Get(context.Background())}
}

func hostAlwaysReady(context.Context) error { return nil }

// answering is a host answering status on every request.
func answering(t *testing.T, status int, body string) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/auth/authenticate" && status != http.StatusNotFound {
			_, _ = response.Write([]byte(`{"accessToken":"admin"}`))
			return
		}
		response.WriteHeader(status)
		_, _ = response.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func envelopeWriter(gatewayURL string) *gitops.EnvelopeWriter {
	return &gitops.EnvelopeWriter{GatewayURL: gatewayURL, FixtureProvider: "fixture", FixtureToken: "admin"}
}

// readEnvelope is the first host call a delivery makes, wrapped as deliver
// wraps it.
func readEnvelope(gatewayURL string) func(context.Context) error {
	return readEnvelopeWith(envelopeWriter(gatewayURL))
}

func readEnvelopeWith(writer *gitops.EnvelopeWriter) func(context.Context) error {
	return func(ctx context.Context) error {
		if _, _, err := writer.Current(ctx); err != nil {
			return fmt.Errorf("plan the module envelope: %w", err)
		}
		return nil
	}
}

// postManifestHTTP posts a module manifest straight to the host's delivery
// endpoint, as a delivery does after the envelope.
func postManifestHTTP(t *testing.T, deliveryURL string) func(context.Context) error {
	return func(ctx context.Context) error {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		signer, err := solutionhost.NewInMemorySigner("dev-test", private)
		require.NoError(t, err)
		deliverer := &gitops.NativeDeliverer{Signer: signer, DeliveryURL: deliveryURL, StateDir: t.TempDir(), Token: func(string) (string, error) { return "token", nil }}
		_, err = deliverer.Deliver(ctx, &solutionhost.ModuleManifest{
			Schema: solutionhost.SchemaModuleManifestV1, Binding: "acme.local.model", Alias: "model", Kind: solutionhost.KindModule,
			Host:      solutionhost.HostTarget{Coordinate: "example/local/dev", Domain: "acme"},
			Release:   solutionhost.Release{Publisher: "acme", Name: "model", Version: "0.1.0"},
			Workloads: []solutionhost.Workload{{Service: "model", Container: "model"}},
			Authority: &solutionhost.Authority{Principal: "model"},
		})
		return err
	}
}

// refusingComposition is a composition host that refuses the first refusals
// ApplyManifest calls with their codes, then accepts.
type refusingComposition struct {
	compositionv1.UnimplementedCompositionServiceServer
	mu       sync.Mutex
	refusals []codes.Code
	calls    int
}

func (h *refusingComposition) ApplyManifest(_ context.Context, req *compositionv1.ApplyManifestRequest) (*compositionv1.ApplyManifestResponse, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	if len(h.refusals) > 0 {
		code := h.refusals[0]
		h.refusals = h.refusals[1:]
		return nil, status.Errorf(code, "refused with %s", code)
	}
	manifest, err := solutionhost.ManifestFromVerified(req.GetCarrier().GetDocument())
	if err != nil {
		return nil, err
	}
	return &compositionv1.ApplyManifestResponse{Principal: manifest.Alias, Generation: manifest.Generation}, nil
}

// serveComposition serves host — nil serves no composition interface at all —
// on a loopback port, and answers how the run reaches it.
func serveComposition(t *testing.T, host compositionv1.CompositionServiceServer) orchestration.GRPCTarget {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	if host != nil {
		compositionv1.RegisterCompositionServiceServer(server, host)
	}
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return orchestration.GRPCTarget{Address: listener.Addr().String()}
}

// deliverTo delivers a module manifest through the composition interface at
// target, as a delivery attempt does.
func deliverTo(t *testing.T, target orchestration.GRPCTarget) func(context.Context) error {
	return deliverWith(t, target.Dial)
}

func deliverWith(t *testing.T, dial func() (*grpc.ClientConn, error)) func(context.Context) error {
	return func(ctx context.Context) error {
		_, private, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		signer, err := solutionhost.NewInMemorySigner("dev-test", private)
		require.NoError(t, err)
		conn, err := dial()
		require.NoError(t, err)
		defer func() { _ = conn.Close() }()
		composition := gitops.NewCompositionDelivery(conn, signer, nil, nil, nil, nil, nil)
		deliverer := &gitops.NativeDeliverer{Signer: signer, StateDir: t.TempDir(), Prepare: composition.Prepare, Token: func(string) (string, error) { return "token", nil }}
		_, err = deliverer.Deliver(ctx, &solutionhost.ModuleManifest{
			Schema: solutionhost.SchemaModuleManifestV1, Binding: "acme.local.model", Alias: "model", Kind: solutionhost.KindModule,
			Host:      solutionhost.HostTarget{Coordinate: "example/local/dev", Domain: "acme"},
			Release:   solutionhost.Release{Publisher: "acme", Name: "model", Version: "0.1.0"},
			Workloads: []solutionhost.Workload{{Service: "model", Container: "model"}},
			Authority: &solutionhost.Authority{Principal: "model"},
		})
		return err
	}
}

// Each class of refusal, produced by the real client against a host that
// answers it once: the ones that say "not serving yet" are asked again, the
// ones that say no are not.
func TestANativeDeliveryRetriesExactlyTheRefusalsThatMeanNotServingYet(t *testing.T) {
	// Inject a transport refusal for both clients. A released loopback
	// port can be reused by another fixture before a subtest runs.
	refusedDial := func(context.Context, string) (net.Conn, error) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED}
	}
	refusedGRPC := deliverWith(t, func() (*grpc.ClientConn, error) {
		return grpc.NewClient("passthrough:///gateway.test",
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithContextDialer(refusedDial))
	})
	refusedWriter := envelopeWriter("http://gateway.test")
	refusedWriter.Client = &http.Client{Transport: &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return refusedDial(ctx, address)
		},
	}}
	refusing := func(code codes.Code) func(context.Context) error {
		return deliverTo(t, serveComposition(t, &refusingComposition{refusals: []codes.Code{code}}))
	}

	for _, class := range []struct {
		name    string
		fail    func(context.Context) error
		says    string // the refusal really is the class it names
		retried bool
	}{
		{"the host is unavailable", refusing(codes.Unavailable), "code = Unavailable", true},
		{"the host is out of time", refusing(codes.DeadlineExceeded), "code = DeadlineExceeded", true},
		{"the host is out of capacity", refusing(codes.ResourceExhausted), "code = ResourceExhausted", true},
		{"no answer: connection refused", refusedGRPC, "code = Unavailable", true},
		{"the endpoint serves no composition interface", deliverTo(t, serveComposition(t, nil)), "code = Unimplemented", false},
		{"an internal failure", refusing(codes.Internal), "code = Internal", false},
		{"a manifest the host cannot read", refusing(codes.InvalidArgument), "code = InvalidArgument", false},
		{"a carrier the host denies", refusing(codes.PermissionDenied), "code = PermissionDenied", false},
		{"a stale generation", refusing(codes.FailedPrecondition), "code = FailedPrecondition", false},
		{"legacy HTTP: a 503 from the gateway's envelope read", readEnvelope(answering(t, http.StatusServiceUnavailable, "JWT validation not configured")), "HTTP 503", true},
		{"legacy HTTP: a 404 from the gateway before it exposes the route", readEnvelope(answering(t, http.StatusNotFound, "endpoint not exposed")), "404 Not Found", true},
		{"legacy HTTP: a 409 on the envelope write", func(ctx context.Context) error {
			_, err := envelopeWriter(answering(t, http.StatusConflict, "revision moved")).Ensure(ctx, func(uint64) ([]byte, error) { return []byte(`{}`), nil })
			return err
		}, "HTTP 409", true},
		{"legacy HTTP: no answer: connection refused", readEnvelopeWith(refusedWriter), "connection refused", true},
		{"legacy HTTP: a 500 from the host's delivery endpoint", postManifestHTTP(t, answering(t, http.StatusInternalServerError, `{"error":"boom"}`)), "(500 Internal Server Error): boom", true},
		{"legacy HTTP: a 404 from the host's delivery endpoint: a wrong endpoint", postManifestHTTP(t, answering(t, http.StatusNotFound, `{"error":"no such inbox"}`)), "(404 Not Found): no such inbox", false},
		{"legacy HTTP: a 409 from the host's delivery endpoint: a different document", postManifestHTTP(t, answering(t, http.StatusConflict, `{"error":"different document"}`)), "(409 Conflict): different document", false},
		{"legacy HTTP: a 403 from the gateway", readEnvelope(answering(t, http.StatusForbidden, "not a platform administrator")), "HTTP 403", false},
		{"legacy HTTP: a gateway address that is not a URL", readEnvelope("http://[::1"), "missing ']'", false},
		{"a manifest the host has not applied for a reason it names", func(context.Context) error {
			return errors.New("module model is delivered and not served: the host rejected generation 1: binding withdrawn")
		}, "not served", false},
	} {
		t.Run(class.name, func(t *testing.T) {
			attempts := 0
			delivery := testDelivery(hostAlwaysReady, func(ctx context.Context) error {
				attempts++
				if attempts == 1 {
					failure := class.fail(ctx)
					require.ErrorContains(t, failure, class.says)
					return failure
				}
				return nil
			})
			// What is held here is which refusal is asked again, never how fast
			// the host answers. The first attempt is a real client against a
			// real listener (key generation, dial, RPC), and under the shared
			// two-second bound a loaded runner turned the refusal it was
			// waiting for into "context deadline exceeded". Every case ends on
			// its first or second attempt, so the bound is never what ends one.
			delivery.schedule.Deadline = time.Minute
			err := delivery.run(context.Background())
			if class.retried {
				require.NoError(t, err)
				require.Equal(t, 2, attempts)
				return
			}
			require.Error(t, err)
			require.Equal(t, 1, attempts, "a refusal that says no is not asked again")
		})
	}
}

// A host that is unavailable twice, then accepts, through the real client.
func TestANativeDeliveryRefusedAsUnavailableIsRetriedUntilAccepted(t *testing.T) {
	host := &refusingComposition{refusals: []codes.Code{codes.Unavailable, codes.Unavailable}}
	require.NoError(t, testDelivery(hostAlwaysReady, deliverTo(t, serveComposition(t, host))).run(context.Background()))
	require.Equal(t, 3, host.calls)
}

// The shape of the platform-base run end to end through the real envelope
// client: two 503s, then the answer that lets the delivery proceed.
func TestALegacyHTTPDeliveryRefusedWith503IsRetriedUntilAccepted(t *testing.T) {
	var reads atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(response http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/v1/auth/authenticate" {
			_, _ = response.Write([]byte(`{"accessToken":"admin"}`))
			return
		}
		if reads.Add(1) <= 2 {
			response.WriteHeader(http.StatusServiceUnavailable)
			_, _ = response.Write([]byte("JWT validation not configured"))
			return
		}
		response.WriteHeader(http.StatusNotFound) // no envelope written yet
	}))
	t.Cleanup(server.Close)
	require.NoError(t, testDelivery(hostAlwaysReady, readEnvelope(server.URL)).run(context.Background()))
	require.Equal(t, int64(3), reads.Load())
}

// At the deadline the error carries why the host is still not serving and the
// last refusal it answered.
func TestANativeDeliveryAtTheDeadlineNamesTheReasonAndTheLastRefusal(t *testing.T) {
	refusing := deliverTo(t, serveComposition(t, &refusingComposition{refusals: []codes.Code{codes.Unavailable}}))
	// Obtain the real client's refusal before entering virtual time. Socket
	// scheduling must not consume the short deadline used to test retry state.
	ctx, cancel := context.WithTimeout(context.Background(), testDeliverySchedule.Deadline)
	defer cancel()
	refusal := refusing(ctx)
	require.ErrorContains(t, refusal, "refused with Unavailable")
	synctest.Test(t, func(t *testing.T) {
		ready := true
		delivery := testDelivery(func(context.Context) error {
			if ready {
				ready = false
				return nil
			}
			return errors.New("the host is not ready: saas/auth-gateway: lifecycle: runtime start has not completed")
		}, func(context.Context) error { return refusal })
		delivery.schedule.Deadline = 30 * time.Millisecond
		err := delivery.run(context.Background())
		require.ErrorContains(t, err, "configured bound 30ms")
		require.ErrorContains(t, err, "saas/auth-gateway: lifecycle: runtime start has not completed")
		require.ErrorContains(t, err, "refused with Unavailable")
	})
}

// fakeLauncherFlow answers readiness per service from ready, and counts the
// deliveries that reached the host's address — the first flow read of a
// delivery attempt, after its preconditions.
type fakeLauncherFlow struct {
	ready   func(service string) bool
	runtime string
	// address, when set, is every endpoint's address.
	address string
	// routing, when set, is the routing snapshot check's refusal.
	routing error

	mu                       sync.Mutex
	attempts                 int
	attemptedBeforeHostReady bool
}

func (f *fakeLauncherFlow) WorkspaceConfigurationsFor(context.Context, *resources.Service) ([]*basev1.Configuration, error) {
	return nil, nil
}

func (f *fakeLauncherFlow) World() *orchestration.World { return nil }
func (f *fakeLauncherFlow) ServiceFromUnique(string) (*resources.Service, error) {
	return nil, errors.New("no service in this test")
}
func (f *fakeLauncherFlow) CheckRoutingSnapshot(context.Context, *resources.Workspace) error {
	return f.routing
}
func (f *fakeLauncherFlow) attempt() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.attempts++
	f.attemptedBeforeHostReady = f.attemptedBeforeHostReady || !f.ready("saas/auth-gateway") || !f.ready("saas/accounts")
}
func (f *fakeLauncherFlow) GetAddressForEndpoint(context.Context, string, string, string) (string, error) {
	f.attempt()
	if f.address != "" {
		return f.address, nil
	}
	return "", errors.New("no address in this test") // refused at once: the delivery ends after this one attempt
}
func (f *fakeLauncherFlow) GRPCEndpointTarget(context.Context, string, string, string) (orchestration.GRPCTarget, error) {
	f.attempt()
	return orchestration.GRPCTarget{}, errors.New("no address in this test")
}
func (f *fakeLauncherFlow) ServiceRuntimeContext(string) string {
	if f.runtime != "" {
		return f.runtime
	}
	return resources.RuntimeContextNative
}
func (f *fakeLauncherFlow) EndpointCarriers(context.Context, string, *basev1.NetworkAccess) (map[string]string, error) {
	return nil, errors.New("no endpoints in this test")
}
func (f *fakeLauncherFlow) ReadyEndpointCarriers(context.Context, string, *basev1.NetworkAccess, []string) (map[string]string, error) {
	return nil, errors.New("no endpoints in this test")
}
func (f *fakeLauncherFlow) LocalAuthorityServices() []string { return []string{"model/api"} }
func (f *fakeLauncherFlow) ServiceReadiness(_ context.Context, service string) *orchestration.ReadinessFailure {
	if f.ready(service) {
		return nil
	}
	return &orchestration.ReadinessFailure{Service: service, Predicate: orchestration.PredicateLifecycle, Reason: "runtime start has not completed"}
}

// launcherWithFakeFlow composes module "model" for a host whose gateway is
// saas/auth-gateway and whose delivery service is saas/accounts.
// The host, saas, is composed and declares no codefly.dev/composition: the
// legacy HTTP delivery is the one the run takes.
func launcherWithFakeFlow(t *testing.T, ready func(string) bool) (*launcher, *fakeLauncherFlow, string) {
	workspace, err := resources.LoadWorkspaceFromDir(context.Background(), writeLegacyHostedDir(t, "model"))
	require.NoError(t, err)
	unique := "model/api"
	flow := &fakeLauncherFlow{ready: ready}
	return &launcher{
		workspace: workspace, flow: flow, hostModule: "saas", hostService: "accounts", hostEndpoint: "rest",
		env:        &environments.Environment{Host: &environments.EnvironmentHost{Gateway: "saas/auth-gateway", Delivery: "saas/accounts/rest"}},
		identities: map[string]gitops.NativeIdentity{unique: {Module: "model", Service: "api"}},
		running:    map[string]bool{},
		delivered:  map[string]*solutionhost.ModuleManifest{},
		schedule:   testDeliverySchedule,
	}, flow, unique
}

// writeLegacyHostedDir is writeNonGoWorkloadDir with the saas host composed:
// its accounts service's rest endpoint implements no Codefly interface.
func writeLegacyHostedDir(t *testing.T, name string) string {
	t.Helper()
	root := writeNonGoWorkloadDir(t, name)
	config := filepath.Join(root, resources.WorkspaceConfigurationName)
	data, err := os.ReadFile(config)
	require.NoError(t, err)
	composed := strings.Replace(string(data), "  - name: "+name+"\n", "  - name: "+name+"\n  - name: saas\n", 1)
	require.NotEqual(t, string(data), composed)
	require.NoError(t, os.WriteFile(config, []byte(composed), 0o644))
	for relative, content := range map[string]string{
		filepath.Join("modules", "saas", resources.ModuleConfigurationName):                          "kind: module\nname: saas\nservices:\n  - name: accounts\n",
		filepath.Join("modules", "saas", "services", "accounts", resources.ServiceConfigurationName): "kind: service\nname: accounts\nversion: 0.0.0\nagent:\n  kind: runtime::service\n  name: go\n  version: 0.0.1\n  publisher: codefly.dev\nendpoints:\n  - name: rest\n    api: rest\n    visibility: internal\n",
	} {
		full := filepath.Join(root, relative)
		require.NoError(t, os.MkdirAll(filepath.Dir(full), 0o755))
		require.NoError(t, os.WriteFile(full, []byte(content), 0o644))
	}
	return root
}

// The transport is the host's declaration, never a fallback: a host whose
// delivery endpoint declares no codefly.dev/composition takes the legacy HTTP
// delivery, its envelope written through the gateway; a host whose module does
// not load is a refusal naming why, with nothing delivered.
func TestTheDeliveryTransportIsTheHostsDeclaration(t *testing.T) {
	cluster, flow, _ := launcherWithFakeFlow(t, func(string) bool { return true })
	_, _, err := cluster.newDeliverer(context.Background())
	require.ErrorContains(t, err, "the host's delivery endpoint is unresolved")
	require.Equal(t, 1, flow.attempts, "the legacy HTTP route was resolved, not the composition interface")

	module := filepath.Join(cluster.workspace.Dir(), "modules", "saas", resources.ModuleConfigurationName)
	require.NoError(t, os.WriteFile(module, []byte("kind: module\nname: saas\nservices: {not: a list}\n"), 0o644))
	_, _, err = cluster.newDeliverer(context.Background())
	require.ErrorContains(t, err, "cannot tell whether host saas/accounts implements codefly.dev/composition")
	require.Equal(t, 1, flow.attempts, "an unreadable host is resolved over no transport")
}

// A module Running before the gateway is delivered once the gateway is ready,
// once, and not before.
func TestAModuleRunningBeforeTheGatewayIsDeliveredOnceTheGatewayIsReady(t *testing.T) {
	var checks atomic.Int64
	cluster, flow, unique := launcherWithFakeFlow(t, func(service string) bool {
		if service == "saas/auth-gateway" {
			return checks.Add(1) > 3 // the gateway finishes starting
		}
		return true
	})
	cluster.onRunning(context.Background(), unique)
	require.Equal(t, 1, flow.attempts, "delivered once the gateway is ready")
	require.False(t, flow.attemptedBeforeHostReady, "never delivered to a gateway that is not ready")
}

// The delivery service is part of the host: a gateway that is ready in front
// of a delivery service that is not is not a host to deliver to.
func TestANativeDeliveryWaitsForTheHostsDeliveryServiceToo(t *testing.T) {
	cluster, flow, unique := launcherWithFakeFlow(t, func(service string) bool { return service != "saas/accounts" })
	cluster.schedule.Deadline = 30 * time.Millisecond
	cluster.onRunning(context.Background(), unique)
	require.Zero(t, flow.attempts)
	require.ErrorContains(t, cluster.hostReady(context.Background()), "saas/accounts: lifecycle: runtime start has not completed")
}

// A workload the composition withdraws while its delivery waits is not
// delivered on its behalf.
func TestANativeDeliveryOfAWithdrawnWorkloadStops(t *testing.T) {
	var cluster *launcher
	var unique string
	cluster, flow, unique := launcherWithFakeFlow(t, func(string) bool {
		cluster.forget(unique)
		return false
	})
	cluster.stateDir = t.TempDir()
	cluster.schedule.Deadline = time.Minute
	done := make(chan struct{})
	go func() {
		defer close(done)
		cluster.onRunning(context.Background(), unique)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the delivery of a withdrawn workload is still waiting")
	}
	require.Zero(t, flow.attempts)
}

// A workload that starts again replaces its waiting delivery: one waiter per
// workload, and the run stopping ends a wait without reporting anything.
func TestARestartedWorkloadSupersedesItsWaitingDelivery(t *testing.T) {
	cluster, flow, unique := launcherWithFakeFlow(t, func(string) bool { return false })
	cluster.schedule.Deadline = time.Minute
	done := make(chan struct{})
	go func() {
		defer close(done)
		cluster.onRunning(context.Background(), unique)
	}()
	require.Eventually(t, func() bool {
		cluster.waitersMu.Lock()
		defer cluster.waitersMu.Unlock()
		return cluster.waiters[unique] != nil
	}, time.Second, time.Millisecond)
	next := cluster.waitFor(unique)
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("the superseded delivery is still waiting")
	}
	cluster.doneWaiting(unique, next)
	require.Zero(t, flow.attempts)

	stop := make(chan struct{})
	close(stop)
	delivery := testDelivery(func(context.Context) error { return errors.New("not ready") }, hostAlwaysReady)
	delivery.stop = stop
	require.ErrorIs(t, delivery.run(context.Background()), errRunStopped)
}

// These helpers drive a completed attempt through runReadyDelivery without
// starting an agent. Production completion is wired at Runner.Start.
func (cluster *launcher) registerRunningHook(ctx context.Context, register func(func(string, int))) {
	register(func(service string, _ int) {
		if deliver := cluster.runningDelivery(service); deliver != nil {
			go deliver(ctx)
		}
	})
}

func (cluster *launcher) onRunning(ctx context.Context, unique string) {
	if deliver := cluster.runningDelivery(unique); deliver != nil {
		deliver(ctx)
	}
}

// Capture readiness synchronously with the lifecycle notification, before the
// delivery goroutine. A restart can then invalidate it without an old queued
// callback marking the replacement process ready.
func (cluster *launcher) runningDelivery(unique string) func(context.Context) {
	identity, ok := cluster.identity(unique)
	if !ok || !cluster.delivers(identity) {
		return nil
	}
	cluster.mu.Lock()
	cluster.running[unique] = true
	waiter := cluster.waitFor(unique)
	cluster.mu.Unlock()
	return func(ctx context.Context) { cluster.runReadyDelivery(ctx, unique, identity, waiter, false) }
}

func TestAdmissionDeadlineReportsTheInterruptedOperation(t *testing.T) {
	delivery := testDelivery(hostAlwaysReady, func(ctx context.Context) error {
		<-ctx.Done()
		return fmt.Errorf("prepare frontend for module notes: %w", ctx.Err())
	})
	delivery.schedule.Deadline = 30 * time.Millisecond
	err := delivery.run(t.Context())
	require.ErrorIs(t, err, context.DeadlineExceeded)
	require.ErrorContains(t, err, "prepare frontend for module notes")
	require.NotContains(t, err.Error(), "last wait reason: \"\"")
}
