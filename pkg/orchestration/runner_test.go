package orchestration

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"testing"
	"time"

	agentservices "github.com/codefly-dev/core/agents/services"
	basev1 "github.com/codefly-dev/core/generated/go/codefly/base/v1"
	runtimev1 "github.com/codefly-dev/core/generated/go/codefly/services/runtime/v1"
	"github.com/codefly-dev/core/resources"
	coreservices "github.com/codefly-dev/core/services"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

type restartRuntimeClient struct {
	runtimev1.RuntimeClient
	stopCalls int
	stopErr   error

	information      []*runtimev1.InformationResponse
	informationCalls int
}

func (client *restartRuntimeClient) Stop(context.Context, *runtimev1.StopRequest, ...grpc.CallOption) (*runtimev1.StopResponse, error) {
	client.stopCalls++
	if client.stopErr != nil {
		return nil, client.stopErr
	}
	return &runtimev1.StopResponse{Status: &runtimev1.StopStatus{State: runtimev1.StopStatus_SUCCESS}}, nil
}

func (client *restartRuntimeClient) Information(context.Context, *runtimev1.InformationRequest, ...grpc.CallOption) (*runtimev1.InformationResponse, error) {
	if client.informationCalls >= len(client.information) {
		return &runtimev1.InformationResponse{DesiredState: &runtimev1.DesiredState{Stage: runtimev1.DesiredState_NOOP}}, nil
	}
	response := client.information[client.informationCalls]
	client.informationCalls++
	return response, nil
}

func runnerWithRuntimeClient(client runtimev1.RuntimeClient) *Runner {
	instance := &coreservices.Instance{
		Identity: &resources.ServiceIdentity{Module: "backend", Name: "auth-sidecar"},
	}
	instance.Runtime = &coreservices.RuntimeInstance{
		Instance: instance,
		Runtime:  &agentservices.RuntimeAgent{RuntimeClient: client},
	}
	return &Runner{instance: instance, stopped: make(chan struct{}, 1)}
}

func nativeMapping(name string, port uint16) *basev1.NetworkMapping {
	instance := resources.NewNetworkInstance("localhost", port)
	instance.Access = resources.NewNativeNetworkAccess()
	return &basev1.NetworkMapping{
		Endpoint:  &basev1.Endpoint{Name: name},
		Instances: []*basev1.NetworkInstance{instance},
	}
}

func TestBoundNativePortsDetectsHeldPort(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	held := ln.Addr().(*net.TCPAddr).Port

	// A free port: bind then release so nothing is listening on it.
	freeLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	free := freeLn.Addr().(*net.TCPAddr).Port
	require.NoError(t, freeLn.Close())

	reported := boundNativePorts(context.Background(), []*basev1.NetworkMapping{
		nativeMapping("grpc", uint16(held)),
		nativeMapping("free", uint16(free)),
	}, nil)
	require.Len(t, reported, 1)
	require.Contains(t, reported[0], fmt.Sprintf("%d (grpc)", held))
	// The holder is this test process, so the report must name its pid —
	// otherwise a port collision still forces the user to go hunting with lsof.
	require.Contains(t, reported[0], fmt.Sprintf("held by pid %d", os.Getpid()))
}

// TestHolderLookupContextImposesADeadline guards the Init hang: identifying a
// holder enumerates the machine's sockets (lsof on darwin), which blocks
// forever on an unreachable network mount. boundNativePorts runs under the run
// context, which carries NO deadline, so the attribution must impose its own —
// otherwise a diagnostic outlives the failure it explains and `codefly run`
// hangs silently at Init.
func TestHolderLookupContextImposesADeadline(t *testing.T) {
	ctx, cancel := holderLookupContext(context.Background())
	defer cancel()
	deadline, ok := ctx.Deadline()
	require.True(t, ok, "holder lookup must run under a deadline, not the caller's open-ended context")
	require.LessOrEqual(t, time.Until(deadline), portHolderLookupTimeout)
}

func TestRunnerInformationContextImposesADeadline(t *testing.T) {
	ctx, cancel := runnerInformationContext(context.Background())
	defer cancel()
	deadline, ok := ctx.Deadline()
	require.True(t, ok, "runner information calls must not inherit an open-ended flow context")
	require.LessOrEqual(t, time.Until(deadline), runnerInformationTimeout)
}

// TestBoundNativePortsDegradesWhenHolderLookupFails covers the other half: when
// the lookup cannot answer, the port report itself must still be produced —
// losing the holder's name must never cost us the collision report.
func TestBoundNativePortsDegradesWhenHolderLookupFails(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	held := ln.Addr().(*net.TCPAddr).Port

	mappings := []*basev1.NetworkMapping{nativeMapping("grpc", uint16(held))}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	done := make(chan []string, 1)
	go func() { done <- boundNativePorts(ctx, mappings, nil) }()
	select {
	case reported := <-done:
		require.Len(t, reported, 1)
		require.Contains(t, reported[0], fmt.Sprintf("%d (grpc)", held))
	case <-time.After(portHolderLookupTimeout + 5*time.Second):
		t.Fatal("boundNativePorts did not return after its holder lookup failed")
	}
}

// TestPortHolderSuffixNamesExecutableNotCommandLine is the credential guard: a
// port collision report reaches the terminal and, headless, the CI log, so it
// must identify the holder by executable path — which is what marks a stale
// codefly binary — and never by argv, which routinely carries secrets.
func TestPortHolderSuffixNamesExecutableNotCommandLine(t *testing.T) {
	self := int32(os.Getpid())
	suffix := portHolderSuffix(context.Background(), self)
	require.Contains(t, suffix, fmt.Sprintf("held by pid %d", self))

	executable, err := os.Executable()
	require.NoError(t, err)
	require.Contains(t, suffix, executable)

	// This test binary is run with arguments (-test.run=...); none of them may
	// appear in a string destined for a log.
	for _, arg := range os.Args[1:] {
		require.NotContains(t, suffix, arg)
	}
}

// TestPortHolderSuffixOmitsUnknownHolder keeps an unidentifiable listener from
// costing us the port report itself: socket ownership is not always readable.
func TestPortHolderSuffixOmitsUnknownHolder(t *testing.T) {
	require.Empty(t, portHolderSuffix(context.Background(), 0))
}

// The holder named is the one on the address that answered: a squatter on
// [::1]:P beside another process on 127.0.0.1:P is the one reported.
func TestHolderPIDNamesTheListenerOnTheAddressThatAnswered(t *testing.T) {
	sockets := []listeningSocket{{ip: "127.0.0.1", port: 5432, pid: 10}, {ip: "::1", port: 5432, pid: 20}, {ip: "*", port: 6000, pid: 30}}
	require.Equal(t, int32(20), holderPID(sockets, "[::1]:5432", 5432))
	require.Equal(t, int32(10), holderPID(sockets, "127.0.0.1:5432", 5432))
	require.Equal(t, int32(30), holderPID(sockets, "[::1]:6000", 6000), "a wildcard listener holds both families")
	require.Equal(t, int32(10), holderPID(sockets, "db.internal:5432", 5432), "an unattributable address falls back to the port")
	require.Zero(t, holderPID(sockets, "127.0.0.1:7000", 7000))
}

func TestBoundNativePortsToleratesNilMappings(t *testing.T) {
	require.Empty(t, boundNativePorts(context.Background(), []*basev1.NetworkMapping{
		nil,
		{Endpoint: nil},
		{Endpoint: &basev1.Endpoint{Name: "grpc"}, Instances: nil},
	}, nil))
}

// A port is held whichever loopback family the holder bound, even when the
// instance names the other one: each family is a separate socket, and on
// macOS a squatter on one coexists with the service's later wildcard bind.
func TestBoundNativePortsProbesBothLoopbackFamilies(t *testing.T) {
	for _, tc := range []struct{ squatter, named string }{{"::1", "127.0.0.1"}, {"127.0.0.1", "::1"}} {
		t.Run(tc.squatter, func(t *testing.T) {
			ln, err := net.Listen("tcp", net.JoinHostPort(tc.squatter, "0"))
			if err != nil {
				t.Skipf("no %s loopback here: %v", tc.squatter, err)
			}
			defer ln.Close()
			held := ln.Addr().(*net.TCPAddr).Port
			instance := resources.NewNetworkInstance(tc.named, uint16(held))
			instance.Access = resources.NewNativeNetworkAccess()
			reported := boundNativePorts(context.Background(), []*basev1.NetworkMapping{{
				Endpoint: &basev1.Endpoint{Name: "grpc"}, Instances: []*basev1.NetworkInstance{instance},
			}}, nil)
			require.Len(t, reported, 1, "a holder on %s is missed when the instance names %s", tc.squatter, tc.named)
		})
	}
}

func TestInitialPortGuardRejectsFirstInitAndSkipsRunningService(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	held := ln.Addr().(*net.TCPAddr).Port

	runner := &Runner{}
	proposed := []*basev1.NetworkMapping{nativeMapping("http", uint16(held))}

	err = runner.checkInitialPortAvailability(context.Background(), proposed)
	require.ErrorContains(t, err, fmt.Sprintf("port %d (http)", held))
	require.ErrorContains(t, err, "already in use")
	// The holder here is this test process, not a leftover codefly run, so the
	// remedy must be offered conditionally rather than asserted.
	require.ErrorContains(t, err, "if it is a leftover codefly run")

	// An initialized infrastructure runtime may already own this listener by
	// the time Start is called. Once the service is marked running, reloads
	// must not classify its own port as stale.
	runner.isStarted.Store(true)
	require.NoError(t, runner.checkInitialPortAvailability(context.Background(), proposed))
}

func TestStatusDiagnosticPreservesAgentMessage(t *testing.T) {
	require.Equal(t, "compile failed on line 12", statusDiagnostic("  compile failed on line 12  ", "fallback"))
	require.Equal(t, "fallback", statusDiagnostic("  ", "fallback"))
}

func TestRestartActionType(t *testing.T) {
	// A watch-triggered restart (START) must re-enter at configure (Init) so a
	// fresh compiler error gets re-attempted rather than relaunching the stale
	// binary.
	require.Equal(t, RuntimeInit, restartActionType(runtimev1.DesiredState_START))
	require.Equal(t, RuntimeInit, restartActionType(runtimev1.DesiredState_INIT))
	require.Equal(t, RuntimeLoad, restartActionType(runtimev1.DesiredState_LOAD))
}

func TestRestartSerializesEveryStartGeneration(t *testing.T) {
	client := &restartRuntimeClient{}
	runner := runnerWithRuntimeClient(client)
	var actions []Action
	var stopsBeforeCallback []int
	runner.callback = func(_ context.Context, action Action) error {
		actions = append(actions, action)
		stopsBeforeCallback = append(stopsBeforeCallback, client.stopCalls)
		return nil
	}

	require.NoError(t, runner.handleDesiredState(context.Background(), runtimev1.DesiredState_INIT))
	require.Empty(t, actions)
	require.Zero(t, client.stopCalls)

	runner.markStarted()
	require.NoError(t, runner.handleDesiredState(context.Background(), runtimev1.DesiredState_NOOP))
	require.Len(t, actions, 1)

	require.NoError(t, runner.handleDesiredState(context.Background(), runtimev1.DesiredState_START))
	require.Len(t, actions, 1)
	require.Equal(t, 1, client.stopCalls)

	runner.markStarted()
	require.NoError(t, runner.handleDesiredState(context.Background(), runtimev1.DesiredState_NOOP))
	require.Equal(t, []Action{
		{Service: "backend/auth-sidecar", Type: RuntimeInit},
		{Service: "backend/auth-sidecar", Type: RuntimeInit},
	}, actions)
	require.Equal(t, []int{1, 2}, stopsBeforeCallback)
}

func TestRestartDoesNotStartReplacementWhenStopFails(t *testing.T) {
	client := &restartRuntimeClient{stopErr: errors.New("runner still alive")}
	runner := runnerWithRuntimeClient(client)
	runner.markStarted()
	callbackCalls := 0
	runner.callback = func(context.Context, Action) error {
		callbackCalls++
		return nil
	}

	err := runner.handleDesiredState(context.Background(), runtimev1.DesiredState_START)

	require.ErrorContains(t, err, "stop before restart")
	require.ErrorContains(t, err, "runner still alive")
	require.Equal(t, 1, client.stopCalls)
	require.Zero(t, callbackCalls)
}

func TestFollowKeepsMonitoringAfterFastRestart(t *testing.T) {
	client := &restartRuntimeClient{information: []*runtimev1.InformationResponse{
		{
			DesiredState: &runtimev1.DesiredState{Stage: runtimev1.DesiredState_START},
			StartStatus:  &runtimev1.StartStatus{State: runtimev1.StartStatus_STARTED},
		},
		{
			DesiredState: &runtimev1.DesiredState{Stage: runtimev1.DesiredState_NOOP},
			StartStatus:  &runtimev1.StartStatus{State: runtimev1.StartStatus_ERROR, Message: "runner exited after restart"},
		},
	}}
	runner := runnerWithRuntimeClient(client)
	runner.markStarted()
	callbackCalls := 0
	runner.callback = func(context.Context, Action) error {
		callbackCalls++
		runner.markStarted()
		return nil
	}
	failures := make(chan FlowFailure, 1)
	runner.failureSink = func(unique, message string) {
		failures <- FlowFailure{Service: unique, Message: message}
	}

	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	require.NoError(t, runner.Follow(ctx))

	select {
	case failure := <-failures:
		require.Equal(t, FlowFailure{Service: "backend/auth-sidecar", Message: "runner exited after restart"}, failure)
		require.Equal(t, 1, callbackCalls)
	case <-ctx.Done():
		t.Fatal("runner death was not reported after restart")
	}
}

func TestFollowRecoversOnlyTheSelectedServiceOnce(t *testing.T) {
	for _, selected := range []string{"", "other/service", "backend/auth-sidecar"} {
		t.Run("select="+selected, func(t *testing.T) {
			exited := &runtimev1.InformationResponse{StartStatus: &runtimev1.StartStatus{State: runtimev1.StartStatus_ERROR, Message: "runner exited"}}
			client := &restartRuntimeClient{information: []*runtimev1.InformationResponse{exited, exited}}
			runner := runnerWithRuntimeClient(client)
			runner.world = &World{serviceExitRecovery: selected}
			runner.markStarted()
			var restarted []Action
			runner.callback = func(_ context.Context, action Action) error {
				restarted = append(restarted, action)
				runner.markStarted()
				return nil
			}
			failures := make(chan FlowFailure, 1)
			runner.failureSink = func(name, msg string) { failures <- FlowFailure{Service: name, Message: msg} }
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			require.NoError(t, runner.Follow(ctx))
			select {
			case failure := <-failures:
				require.Equal(t, FlowFailure{Service: runner.Unique(), Message: "runner exited"}, failure)
				if selected == runner.Unique() {
					require.Equal(t, []Action{{Service: runner.Unique(), Type: RuntimeInit}}, restarted)
				} else {
					require.Empty(t, restarted)
				}
			case <-ctx.Done():
				t.Fatal("child exit was not reported")
			}
		})
	}
}
