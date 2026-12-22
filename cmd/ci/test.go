package ci

import (
	"context"
	"errors"
	"fmt"

	"github.com/codefly-dev/cli/cmd/common"
	"github.com/codefly-dev/cli/pkg/cli"
	"github.com/codefly-dev/cli/pkg/environments"
	"github.com/codefly-dev/cli/pkg/orchestration"
	runtimev1 "github.com/codefly-dev/core/generated/go/codefly/services/runtime/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/services"
	"github.com/codefly-dev/core/wool"
	"github.com/spf13/cobra"
)

// TestCmd represents the run command
var testSelection SelectionFlags

// disposableRuntime authorizes destruction only for freshly scoped runtime flows.
// Ordinary CI keeps the normal Stop semantics of stateful service agents.
var disposableRuntime bool

const disposableRuntimeUsage = "Isolate runtime resources and host recipe outputs; destroy owned runtime resources but retain images (independent single-recipe fixtures only)"

type disposableTestFlow struct{ *orchestration.Flow }

func (flow disposableTestFlow) Stop() error {
	return errors.Join(flow.Flow.Stop(), flow.Shutdown())
}

func testFlowOwner(flow *orchestration.Flow) flowStopper {
	if disposableRuntime {
		return disposableTestFlow{flow}
	}
	return flow
}

func testEnvironment(workspace *resources.Workspace, disposable bool) (*environments.Environment, error) {
	env, err := orchestration.SelectEnvironment(workspace, orchestration.LocalEnvironmentName)
	if err != nil {
		return nil, err
	}
	if disposable {
		// The fixture's declared scope may name retained data. Never destroy
		// it: disposal requires a new scope even when the fixture names one.
		orchestration.IsolateEnvironment(env)
	}
	return env, nil
}

var TestCmd = &cobra.Command{
	Use:   "test",
	Short: "Test affected services and emit CI reports",
	Args:  cobra.NoArgs,
	RunE: func(_ *cobra.Command, _ []string) error {
		ctx, done := common.NewContext()
		defer done()

		ctx, stop := common.SignalContext(ctx)
		defer stop()

		cli.Init()
		defer services.ClearAgents()

		if err := validateTestTimeout(ciTestTimeout); err != nil {
			return err
		}
		workspace, err := common.LoadWorkspaceWithPinnedModules(ctx)
		if err != nil {
			return err
		}

		if err = common.WithSilenceE(ctx, workspace, silent); err != nil {
			return fmt.Errorf("cannot configure silent services: %w", err)
		}

		plan, err := testSelection.BuildPlan(ctx, workspace, ReplayInvocation{Phases: []string{string(resources.PhaseTest)}, Suites: testSuites, RuntimeContext: runtimeContext})
		if err != nil {
			return fmt.Errorf("cannot build affected-service plan: %w", err)
		}
		return runWithCIReport(ctx, workspace, plan, "codefly ci test", func(reporter *Reporter) error {
			return executeCIPhase(ctx, reporter, workspace, plan, ciPhaseTest, normalizeTestSuites(testSuites), ciFailFast)
		})
	},
}

func runTestService(ctx context.Context, workspace *resources.Workspace, module *resources.Module, service *resources.Service) error {
	return runTestServiceForSuite("", false)(ctx, workspace, module, service)
}

func runTestServiceForSuite(suite string, failFast bool) Action {
	return func(ctx context.Context, workspace *resources.Workspace, module *resources.Module, service *resources.Service) error {
		w := wool.Get(ctx).In("deployService")
		flow, err := initTestService(ctx, workspace, module, service, suite, failFast)
		if err != nil {
			return w.Wrapf(err, "Cannot init flow")
		}
		return runAndStopFlow(testFlowOwner(flow), func() error {
			if err := testService(ctx, flow); err != nil {
				return w.Wrapf(err, "Cannot test service")
			}
			if flow.OriginTestSkipped() {
				recordCIReportSkip(ctx, reportReasonAgentNoTestCapability)
			}
			return nil
		})
	}
}

func initTestService(ctx context.Context, workspace *resources.Workspace, module *resources.Module, service *resources.Service, suite string, failFast bool) (*orchestration.Flow, error) {
	w := wool.Get(ctx).In("TestService", wool.ThisField(resources.WithUnique(service)))
	if err := resources.ValidateRuntimeContext(runtimeContext); err != nil {
		return nil, w.NewError("Invalid runtime context: %s", runtimeContext)
	}

	env, err := testEnvironment(workspace, disposableRuntime)
	if err != nil {
		return nil, w.Wrap(err)
	}

	flow, err := orchestration.NewFlow(ctx, workspace, module, service, env, orchestration.TestMode)
	if err != nil {
		return nil, w.Wrap(err)
	}
	if disposableRuntime {
		flow.WithDisposableImages()
	}
	flow.WithOutputSink(cli.NewOutputSink())
	flow.WithLoadOnly(loadOnly)
	flow.WithInitOnly(initOnly)
	flow.WithRuntimeContext(runtimeContext)
	flow.WithTemporaryPorts(temporaryPorts || disposableRuntime)
	overrides, err := parsePortOverrides(portOverrideFlags)
	if err != nil {
		return nil, w.Wrap(err)
	}
	flow.WithPortOverrides(overrides)
	flow.WithTestRequest(testRequestForSuite(suite, failFast))
	if owned, ok := ctx.Value(testOwnershipKey{}).([]string); ok {
		flow.WithOwnedServices(owned)
	}

	err = flow.InitManagers(ctx)
	if err != nil {
		return nil, runAndStopFlow(testFlowOwner(flow), func() error { return w.Wrap(err) })
	}
	err = flow.Load(ctx)
	if err != nil {
		return nil, runAndStopFlow(testFlowOwner(flow), func() error { return w.Wrap(err) })
	}
	return flow, nil
}

func testRequestForSuite(suite string, failFast bool) *runtimev1.TestRequest {
	return &runtimev1.TestRequest{Suite: suite, FailFast: failFast, Timeout: ciTestTimeout}
}

func testService(ctx context.Context, flow *orchestration.Flow) error {
	w := wool.Get(ctx).In("TestService")
	err := flow.Start(ctx)
	if err != nil {
		return w.Wrapf(err, "cannot start service")
	}
	return nil
}

func init() {
	testSelection.Bind(TestCmd)
	TestCmd.Flags().BoolVar(&disposableRuntime, "disposable", false, disposableRuntimeUsage)
	TestCmd.Flags().StringSliceVar(&silent, "silent", []string{}, "Silent services")
	TestCmd.Flags().StringVar(&runtimeContext, "runtime-context", "free", "Runtime context for the flow")
	TestCmd.Flags().StringVar(&scope, "scope", "", "Runtime scope (for testing encapsulation)")
	TestCmd.Flags().BoolVar(&initOnly, "init-only", false, "Initialize service only, i.e. without running it")
	TestCmd.Flags().BoolVar(&loadOnly, "load-only", false, "LoadRequired service only, i.e. without running it")
	TestCmd.Flags().StringSliceVar(&testSuites, "suite", nil, "Named test suite to run (repeatable; default: each agent's advertised default)")
	TestCmd.Flags().StringVar(&ciTestTimeout, ciTestTimeoutFlag, "", ciTestTimeoutUsage)
	bindSchedulingFlags(TestCmd)
	bindReportFlags(TestCmd)
}
