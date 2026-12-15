package run

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codefly-dev/cli/cmd/common"
	"github.com/codefly-dev/cli/pkg/cli"
	"github.com/codefly-dev/cli/pkg/composition"
	"github.com/codefly-dev/cli/pkg/control"
	"github.com/codefly-dev/cli/pkg/engine"
	"github.com/codefly-dev/cli/pkg/environments"
	"github.com/codefly-dev/cli/pkg/gitops"
	"github.com/codefly-dev/cli/pkg/orchestration"
	"github.com/codefly-dev/cli/pkg/portclaims"
	"github.com/codefly-dev/cli/pkg/processgroup"
	"github.com/codefly-dev/cli/pkg/solutionrun"
	"github.com/codefly-dev/cli/pkg/web"
	"github.com/codefly-dev/core/resources"
	dockerrun "github.com/codefly-dev/core/runners/dockerrun"
	"github.com/codefly-dev/core/runners/recoveryscope"
	"github.com/codefly-dev/core/sdk/session"
	"github.com/codefly-dev/core/services"
	"github.com/codefly-dev/core/tui"
	"github.com/codefly-dev/core/wool"
	"github.com/spf13/cobra"
)

// ServiceCmd represents the run command
var ServiceCmd = &cobra.Command{
	Use:   "service [service...]",
	Short: "Start one or more services locally with their dependency graph",
	Long: `Start services locally with their dependency graph.

Naming several services runs them as roots of a single graph: the services they
share are resolved once and started once, and each root is wired to them as it
would be on its own. This is what a product composition needs — several
solutions against one host — since a graph per solution collides on ports and
on container-recovery scope.

Examples:
  codefly run service app/backend
  codefly run service greeter-go/backend greeter-python/backend notes/backend`,
	Args: cobra.ArbitraryArgs,
	RunE: runServiceCommand,
}

// resolveRunPins materializes the workspace's composed pinned modules unless the
// caller already did, which pinsAlreadyResolved records.
//
// The signal travels as package state rather than a parameter because this
// function is cobra's RunE and the whole run path reads its inputs that way;
// widening the signature would also rewrite a declaration line that carries a
// long-standing complexity finding, which would then read as newly introduced.
func resolveRunPins(ctx context.Context) error {
	if pinsAlreadyResolved {
		return nil
	}
	return common.ResolvePinnedModules(ctx)
}

// forcedQuitFlow is the flow of the run this process is running, for the
// forced quit, which reads it from the signal handler's goroutine.
var forcedQuitFlow atomic.Pointer[orchestration.Flow]

func runServiceCommand(cmd *cobra.Command, args []string) (returnErr error) {
	if err := validateOpenDashboardFlag(openDashboard, withCLIServer); err != nil {
		return err
	}
	if err := validateSingleRootFlags(args, servicePath, standAlone); err != nil {
		return err
	}

	readinessTimeout, err := cmd.Flags().GetDuration("readiness-timeout")
	if err != nil {
		return err
	}

	ctx, done := common.NewContext()
	defer done()

	// Catch SIGINT (Ctrl-C), SIGTERM (kill, container shutdown) and SIGHUP (a
	// closed terminal, a stopped parent shell): each stops the run in order.
	// os.Kill / SIGKILL cannot be caught, so listing it was a noop bug —
	// it gave the false impression the parent would clean up on `kill <pid>`,
	// but `kill` sends SIGTERM, which fell through and orphaned every plugin.
	// SIGHUP used to be ignored here, which left the whole stack running with
	// nothing above it once the shell that started it was gone.
	ctx, stop := common.SignalContext(ctx)
	defer stop()
	// The stop has to run to its end even when nothing reads this command's
	// output any more: the reader that went away is what the run stops for.
	defer common.OutliveOutput()()
	// A run started for a process (the SDK's dependency stack for a test) is
	// that process's: once it is gone the run stops the same way, because a
	// test binary that timed out or was killed asks for nothing.
	owner, owned, err := takeOwner()
	if err != nil {
		return err
	}
	if owned {
		var release func()
		ctx, release = stopWithOwner(ctx, owner)
		defer release()
	}
	// signalled tells a run stopped on purpose apart from one that failed.
	signalled := ctx
	started := time.Now()
	ctx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()

	// A forced quit (a signal repeated after common.ForceQuitInterval) abandons
	// the stop below. A disposable run is still stopped and taken back then,
	// in the short time a forced quit has: nothing else ever would.
	defer forcedQuitFlow.Store(nil)
	defer common.OnForcedQuit(func(quit context.Context) {
		takeBackOnForcedQuit(quit, forcedQuitFlow.Load(), started)
	})()

	// cleanupRun is the run once it exists, for the deferred cleanup below,
	// which is registered before it.
	var cleanupRun *serviceRun
	cli.Init()
	defer func() {
		services.ClearAgents()
		// Once the agents are gone, what they started and left behind is this
		// run's to take back, whichever way it ended.
		if cleanupRun != nil {
			returnErr = errors.Join(returnErr, ReclaimRun(context.WithoutCancel(ctx), cleanupRun.flow, started, runFailed(signalled, returnErr)))
		}
		var flow *orchestration.Flow
		if cleanupRun != nil {
			flow = cleanupRun.flow
		}
		returnErr = errors.Join(returnErr, reapAfterRun(context.WithoutCancel(ctx), flow))
	}()

	namingScopeExplicit = cmd.Flags().Changed("naming-scope")

	// Auto-detect headless: no TTY or explicit --headless flag.
	isHeadless := headless || withCLIServer || !isTerminal()

	// In interactive mode the TUI takes over the terminal further down. Start
	// recording codefly's narration now so the pre-flow work below (stale-process
	// reaping, workspace load) is replayed into the log pane when the TUI opens,
	// instead of being painted to a terminal the alt screen then erases — which
	// is why the interactive log pane used to start mid-init. Capture tees rather
	// than diverts, so a load failure that prints-and-exits here stays visible.
	if !isHeadless {
		cli.StartCapture()
	}

	// Reap any process groups orphaned by a prior ungraceful CLI exit
	// (parent SIGKILL, terminal force-closed). Without this, zombie
	// trees from a previous `codefly run` survive and hold ports,
	// making the next run appear to fork-bomb or fail port binding.
	if err = processgroup.ReapStaleProcessGroups(ctx); err != nil {
		cli.Warning("stale process-group sweep failed: %v", err)
	}
	// SDK / test runs (`codefly run --cli-server`) spawn per-run dependency
	// containers under a unique naming scope that are never reused. Mark
	// them ephemeral BEFORE provisioning so the sweep can reap them even
	// while running — otherwise a killed test leaks its Neo4j/Postgres and
	// they accumulate (the OrbStack-memory-blowup bug). Must be set before
	// the flow creates any container.
	if withCLIServer {
		dockerrun.SetEphemeralContainers(true)
		defer dockerrun.SetEphemeralContainers(false)
	}

	defer func() { _ = os.Unsetenv(recoveryscope.EnvironmentVariable) }()

	var workspace *resources.Workspace
	var module *resources.Module
	var service *resources.Service

	// Materialize composed pinned modules before resolving the service: a module
	// referenced by identity is not loadable as a local checkout until the CLI
	// has pulled it, so the load below is precisely what fails without this —
	// including for the dependency stacks the SDK spawns here.
	if err = resolveRunPins(ctx); err != nil {
		return err
	}

	if servicePath != "" {
		workspace, module, service, err = common.LoadWithServicePathOverrideE(ctx, servicePath)
	} else {
		workspace, module, service, err = loadRequiredServiceForRun(ctx, args, isHeadless)
	}
	if err != nil {
		return fmt.Errorf("cannot load required service: %w", err)
	}

	if err = common.WithSilenceE(ctx, workspace, silent); err != nil {
		return err
	}

	serviceName := resources.WithUnique(service).Unique()

	coRoots, coRootServices, err := loadCoRoots(ctx, workspace, args, serviceName)
	if err != nil {
		return err
	}
	runCoRoots = coRoots

	derived, derivedErr := derivedInputsForRoots(module, service, serviceName, coRootServices)
	if derivedErr != nil {
		return derivedErr
	}
	// The derivation reports rather than prints, so the narration only reaches a
	// terminal from a caller that owns one. This is that caller.
	for _, note := range derived.Notes {
		if note.Warning {
			cli.Warning("%s", note.Message)
			continue
		}
		cli.Info("%s", note.Message)
	}
	derivedOverrides = derived.Overrides

	run := &serviceRun{workspace: workspace, module: module, service: service, serviceName: serviceName, readinessTimeout: readinessTimeout}
	cleanupRun = run

	var serverResult chan error
	defer func() {
		cancelRun()
		if serverResult != nil {
			if serverErr := <-serverResult; serverErr != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("CLI server failed: %w", serverErr))
			}
		}
	}()
	if withCLIServer {
		run.flowManager = engine.NewFlowManager()
		serverResult, err = startCLIServer(ctx, workspace, run.flowManager, cancelRun)
		if err != nil {
			return err
		}
	}

	// stopFresh tears down whatever the flow started, using a FRESH context
	// (ctx/runCtx are cancelled by the time we shut down) with a generous
	// timeout so docker stop + agent shutdown run to completion. Used on
	// every exit path — including failures — so a partially-started flow
	// never orphans agents or containers.
	stopFresh := func() error {
		stopLauncher() // Cancel delivery before waiting for service teardown.
		if run.flowManager != nil {
			run.flowManager.Release(serviceName, run.flow)
		}
		shutdownCtx, shutdownCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		err := stopService(shutdownCtx, run.flow)
		shutdownCancel()
		return err
	}
	defer func() { returnErr = errors.Join(returnErr, stopFresh()) }()

	if isHeadless {
		return run.headless(ctx)
	}
	if runErr := run.interactive(ctx); runErr != nil {
		return fmt.Errorf("service %s stopped with an error: %w", serviceName, runErr)
	}
	return nil
}

// serviceRun is what one `codefly run service` shares between its load, its
// headless or interactive drive, and its teardown.
type serviceRun struct {
	workspace        *resources.Workspace
	module           *resources.Module
	service          *resources.Service
	serviceName      string
	readinessTimeout time.Duration
	// flowManager, when the CLI server is up, is how the server's RPCs
	// resolve this run's flow — never through a process-global, which would
	// alias a second flow started elsewhere in the same process.
	flowManager *engine.FlowManager
	flow        *orchestration.Flow
}

func (run *serviceRun) registerFlow() {
	if run.flowManager != nil && run.flow != nil {
		_ = run.flowManager.Register(run.serviceName, run.flow)
	}
}

// startCLIServer owns the control channel before the flow exists and serves
// it for the run's lifetime; the returned channel carries the server's exit.
func startCLIServer(ctx context.Context, workspace *resources.Workspace, flowManager *engine.FlowManager, cancelRun context.CancelFunc) (chan error, error) {
	// Propagate --naming-scope into the server's port derivation.
	// The test SDK (WithDependencies) appends the naming scope to
	// the workspace name when deriving CLIServerPort, so the spawned
	// CLI MUST use the same derivation or the client connects to a
	// port nobody's listening on — the documented cli-server ready
	// flake. Deliberately the raw flag, NOT the resolved environment's
	// naming scope: the SDK client only knows the scope it passed, so
	// a workspace-declared scope must affect service naming only,
	// never this port contract.
	server, err := web.NewServer(web.ServerData{Workspace: workspace, NamingScope: namingScope, Flows: flowManager})
	if err != nil {
		return nil, fmt.Errorf("cannot create web server: %w", err)
	}
	// Own the control channel before the flow exists. A run that loses this
	// race must not go on to start agents and containers that its own
	// abort then has to reclaim — and the client driving Stop/Destroy over
	// that address is talking to whoever won it, not to us.
	if listenErr := server.Listen(); listenErr != nil {
		return nil, listenErr
	}
	serverResult := make(chan error, 1)
	go func() {
		startErr := server.Start(ctx)
		serverResult <- startErr
		if startErr != nil {
			cancelRun()
		}
	}()
	if dashboardURL := server.DashboardURL(); dashboardURL != "" {
		common.AnnounceDashboardWhenReady(ctx, dashboardURL, openDashboard)
	}
	return serverResult, nil
}

// The readiness wait covers the entire run. Only a single-service plan can
// attribute that wait to a particular service.
func startupHeartbeat(services []string) string {
	if len(services) == 1 {
		return "still starting " + services[0]
	}
	return "still starting the service run"
}

// headless drives the run with plain log output and no TUI, which works in
// MCP, Claude Code, CI, Docker, pipes and scripts. It returns when the run is
// stopped, when readiness is missed, or — with --load-only or --init-only —
// when the requested phase is done.
func (run *serviceRun) headless(ctx context.Context) error {
	serviceName := run.serviceName
	// Headless mode: plain log output, no TUI.
	// Works in: MCP, Claude Code, CI, Docker, pipes, scripts.
	//
	// phase reports a lifecycle milestone using the SAME marker (">>")
	// and vocabulary (tui.ServiceState.String()) as the core/tui
	// aggregate layer, so headless and interactive runs share one form —
	// ">> svc: Loading → Starting → Running" — instead of the old ad-hoc
	// "[codefly] svc: ..." colon form that collided with the TUI's ">>".
	// milestones de-dupes exact per-service repeats so the action loop
	// and the readiness poller can't print the same ">>" line twice.
	milestones := cli.NewMilestoneEmitter()
	runStart := time.Now()
	phase := func(state tui.ServiceState) {
		var elapsed time.Duration
		if state == tui.StateRunning {
			elapsed = time.Since(runStart)
		}
		milestones.Emit(serviceName, cli.Milestone(serviceName, state.String(), 0, elapsed))
	}

	fmt.Printf("[codefly] %s\n", cli.Legend())
	phase(tui.StateLoading)
	var err error
	run.flow, err = initRunService(ctx, run.workspace, run.module, run.service)
	forcedQuitFlow.Store(run.flow)
	run.registerFlow()
	if err != nil {
		return fmt.Errorf("cannot initialize service %s: %w", serviceName, err)
	}
	heartbeat := startupHeartbeat(run.flow.OrderedServiceUniques())
	go watchForExtensions(ctx, run.flow, extensionBaseline(ctx, run.workspace))
	// Print each dependency's lifecycle (Loading→Init→Starting→Running,
	// or Failed) using the same ">>" milestone form as the origin, so a
	// stalled dependency (e.g. vault waiting on its health probe) is
	// visible in headless/MCP/CI logs instead of silent until timeout.
	// printReady prints a dependency's "Running on :port" milestone
	// exactly once, whichever source observes it first — the action-loop
	// emit below or the readiness poller further down — so the loop's
	// eventual StateRunning doesn't duplicate a line the poller printed.
	var promotedMu sync.Mutex
	promoted := map[string]bool{}
	printReady := func(service string, port int) {
		promotedMu.Lock()
		already := promoted[service]
		promoted[service] = true
		promotedMu.Unlock()
		if already {
			return
		}
		milestones.Emit(service, cli.Milestone(service, tui.StateRunning.String(), port, 0))
	}

	run.flow.WithStateListener(func(service string, state tui.ServiceState, port int) {
		if service == serviceName {
			return
		}
		if state == tui.StateRunning {
			printReady(service, port)
			return
		}
		milestones.Emit(service, cli.Milestone(service, state.String(), 0, 0))
	})

	phase(tui.StateStarting)

	// In run mode runService blocks for the LIFETIME of the stack —
	// the playbook action loop only returns on cancellation or a
	// failure — so the "still starting" heartbeat below must be
	// stopped by READINESS, not by runService returning. Without
	// this, a healthy long-lived headless run (e.g. a bench under
	// sdk.WithDependencies) prints "still starting <svc>… Ns"
	// forever even though every dependency has been Running for
	// hours. markRunning emits the Running milestone exactly once,
	// whichever observer sees readiness first, and silences the
	// heartbeat.
	hbCtx, hbCancel := context.WithCancel(ctx)
	defer hbCancel()
	var runningOnce sync.Once
	markRunning := func() {
		runningOnce.Do(func() {
			phase(tui.StateRunning)
			hbCancel()
		})
	}
	// Flow.Start owns the stack for its whole lifetime. Give WaitReady its
	// own copy of the result so it can diagnose an early exit without
	// stealing the result the shutdown path must still join.
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()
	started := make(chan error, 1)
	startDone := make(chan error, 1)
	go func() {
		startErr := runService(runCtx, run.flow)
		started <- startErr
		startDone <- startErr
	}()

	// hbCtx only scopes the heartbeat ticker. The flow itself stays under
	// runCtx until the run is stopped, fails, or misses its readiness
	// deadline.
	err = common.WithHeartbeat(hbCtx, heartbeat, func() error {
		if !shouldWaitForRun(loadOnly, initOnly) {
			return <-startDone
		}
		promoted := map[string]bool{}
		readinessErr := waitForServiceReadiness(runCtx, run.flow, started, run.readinessTimeout, func(probeCtx context.Context, _ *orchestration.ReadinessFailure) {
			run.flow.PromoteReachable(probeCtx, serviceName, promoted, printReady)
		})
		if readinessErr != nil {
			parentCanceled := runCtx.Err() != nil
			runCancel()
			startErr := <-startDone
			if parentCanceled {
				return startErr
			}
			return orFirst(readinessErr, startErr)
		}
		markRunning()
		return <-startDone
	})
	if err != nil {
		// A stack timeout cancels in-flight service operations. Any failure
		// recorded during teardown cannot explain the original deadline.
		if errors.Is(err, errStackReadinessDeadline) {
			return err
		}
		// Attribute the failure to the service that actually failed (e.g. a
		// dependency that couldn't start), not always to the origin.
		if culprit, phase, ok := run.flow.FailedService(); ok && culprit != serviceName {
			return fmt.Errorf("service %s failed during %s (while starting %s): %w", culprit, phase, serviceName, err)
		}
		return fmt.Errorf("cannot start service %s: %w", serviceName, err)
	}
	if ctx.Err() != nil {
		return nil
	}
	if !shouldWaitForRun(loadOnly, initOnly) {
		phase(tui.StateStopped)
		return nil
	}
	// runningOnce keeps this from double-printing when the poller already
	// announced readiness.
	markRunning()

	<-ctx.Done()
	return nil
}

// interactive drives the run under the TUI and returns the error the run
// stopped with, if any.
func (run *serviceRun) interactive(ctx context.Context) (runErr error) {
	serviceName := run.serviceName
	logCh := tui.NewLogChannel()
	cli.SuppressOutput()

	// The TUI quits on a Ctrl-C KEYPRESS (raw mode → byte 0x03 →
	// tea.Quit), NOT a SIGINT — so the process-level signal context is
	// NOT cancelled when the user quits the TUI. We therefore drive the
	// flow with our own cancelable context and cancel it explicitly once
	// the TUI exits, so flow.Start's action loop unwinds before we stop.
	runCtx, runCancel := context.WithCancel(ctx)
	defer runCancel()

	// runErr is written by the startFn goroutine and read only after
	// <-finished, which the deferred close synchronizes — so the read
	// (and the read of `flow` below) is race-free.
	finished := make(chan struct{})

	// The async update check started in cli.Init() lands at an arbitrary
	// time. Routed to stderr (its default) it fires mid-render and leaves
	// a stale duplicate of the status bar (#57); route it into the TUI as
	// a one-shot log line above the live status bar instead. Set up the
	// capture before the TUI starts so no notice ever reaches stderr while
	// it owns the terminal, buffering until the ServiceTUI exists.
	var noticeMu sync.Mutex
	var noticeTUI *tui.ServiceTUI
	var pendingNotice string
	restoreNotice := cli.CaptureUpdateNotice(func(msg string) {
		noticeMu.Lock()
		defer noticeMu.Unlock()
		if noticeTUI != nil {
			noticeTUI.SendLog(wool.WARN, "codefly", msg)
		} else {
			pendingNotice = msg
		}
	})
	defer restoreNotice()

	tuiErr := tui.RunServiceTUI(serviceName, logCh, func(t *tui.ServiceTUI) {
		defer close(finished)

		noticeMu.Lock()
		noticeTUI = t
		if pendingNotice != "" {
			t.SendLog(wool.WARN, "codefly", pendingNotice)
			pendingNotice = ""
		}
		noticeMu.Unlock()

		// Replay everything narrated before the TUI owned the screen
		// (stale-process reaping, workspace load) so the log pane starts
		// where a headless run does instead of mid-init.
		for _, line := range cli.DrainCapture() {
			t.SendLog(line.Level, "codefly", line.Message)
		}

		// Route codefly's own narration (e.g. "Handling <frontend> with
		// these dependent services: …") into the TUI log pane while it
		// owns the screen — otherwise it goes to stdout and the alt
		// screen overwrites it, leaving a blank "Loading" for the whole
		// init phase. Cleared when the flow returns so the post-TUI
		// error report prints to the real terminal again.
		cli.SetOutputSink(func(level wool.Loglevel, msg string) {
			t.SendLog(level, "codefly", msg)
		})
		defer cli.SetOutputSink(nil)

		var err error
		t.SendState(serviceName, tui.StateLoading)
		run.flow, err = initRunService(runCtx, run.workspace, run.module, run.service)
		forcedQuitFlow.Store(run.flow)
		run.registerFlow()
		if err != nil {
			// Keep the full error: initRunService returns w.NewError
			// (unwrapped) for an invalid runtime context, so Unwrap
			// returned nil and silently swallowed the failure.
			runErr = err
			t.SendError(runErr)
			t.SendDone(runErr) // quit the TUI instead of hanging on the error
			return
		}
		go watchForExtensions(runCtx, run.flow, extensionBaseline(runCtx, run.workspace))

		// Drive per-dependency live status from the orchestrator so each
		// dependency shows its own Loading→Init→Starting→Running (and any
		// stall) instead of hiding behind the origin's spinner. The origin
		// is already driven by the control flow here, so skip it to avoid
		// double milestones.
		run.flow.WithStateListener(func(service string, state tui.ServiceState, port int) {
			if service == serviceName {
				return
			}
			switch state {
			case tui.StateRunning:
				t.SendReady(service, port)
			case tui.StateFailed:
				t.SendFailed(service)
			default:
				t.SendState(service, state)
			}
		})
		t.SendPlan(run.flow.OrderedServiceUniques())

		t.SendState(serviceName, tui.StateStarting)

		// flow.Start runs the playbook action loop and only returns once
		// runCtx is cancelled (or start fails). WaitReady receives one copy
		// of that result, while startDone preserves a copy for the mandatory
		// goroutine join before teardown.
		started := make(chan error, 1)
		startDone := make(chan error, 1)
		go func() {
			startErr := runService(runCtx, run.flow)
			started <- startErr
			startDone <- startErr
		}()

		// drainStart waits for the background flow.Start goroutine to
		// return, so it is never still running when stopService begins.
		drainStart := func() { runCancel(); runErr = orFirst(runErr, <-startDone) }

		// While the action loop is blocked inside a long phase (the origin's
		// go compile being the usual culprit), it can't emit a dependency's
		// StateRunning even after that dependency is actually listening — so
		// an up-and-ready postgres keeps showing as "slow". Promote each
		// dependency to ready from a real readiness probe instead, so the
		// live status reflects what's actually up rather than where the
		// synchronous loop happens to be parked. `promoted` is touched only
		// by this goroutine.
		promoted := map[string]bool{}

		readinessErr := waitForServiceReadiness(runCtx, run.flow, started, run.readinessTimeout, func(probeCtx context.Context, _ *orchestration.ReadinessFailure) {
			run.flow.PromoteReachable(probeCtx, serviceName, promoted, t.SendReady)
		})
		if readinessErr != nil {
			parentCanceled := runCtx.Err() != nil
			runCancel()
			startErr := <-startDone
			if parentCanceled {
				runErr = startErr
			} else {
				runErr = orFirst(readinessErr, startErr)
			}
			if runErr != nil {
				t.SendError(runErr)
			}
			t.SendDone(runErr)
			return
		}

		t.SendReady(serviceName, 0)
		// Tell the TUI which dependencies are running alongside the
		// origin, so the shutdown view names exactly what gets torn down
		// on quit (origin + these — none stay alive).
		if _, deps := run.flow.ManagedServices(); len(deps) > 0 {
			t.SendStopPlan(deps)
		}
		select {
		case <-runCtx.Done():
		case err := <-startDone:
			// flow.Start returned on its own after readiness — already
			// drained, so don't call drainStart (it would block).
			runErr = err
			if err != nil {
				t.SendError(err)
			}
			t.SendDone(err)
			return
		}
		drainStart()
		t.SendDone(runErr)
	})
	if tuiErr != nil {
		runErr = orFirst(runErr, fmt.Errorf("TUI error: %w", tuiErr))
	}

	// TUI exited (quit/Done). Cancel the run context so flow.Start
	// unwinds, then wait for the startFn goroutine to finish before we
	// tear down — this also establishes happens-before on `flow`.
	runCancel()
	<-finished
	cli.RestoreOutput()
	return runErr
}

// shouldSweepStaleContainers keeps explicit Local/Nix runs independent of the
// Docker control plane. A free run may select Docker and an explicit container
// run requires it, so those startup paths retain orphan cleanup.
//
// Apply it to every context the run can select, not only the one it was
// launched with: preferences override the launch context per service, so a
// native run holding one container-pinned service still creates containers —
// and deciding from the flag alone left them with no ownership guard.
func shouldSweepStaleContainers(selectedRuntime string) bool {
	return orchestration.ReachesDocker(selectedRuntime)
}

// loadRequiredServiceForRun keeps terminal access aligned with the execution
// mode selected at the command boundary. SDK, CI, and explicit headless runs
// must fail on ambiguous workspace context instead of opening /dev/tty from a
// background process group.
func loadRequiredServiceForRun(ctx context.Context, args []string, isHeadless bool) (*resources.Workspace, *resources.Module, *resources.Service, error) {
	if isHeadless {
		return common.LoadRequiredNonInteractiveE(ctx, args)
	}
	return common.LoadRequiredE(ctx, args)
}

func shouldWaitForRun(loadOnly, initOnly bool) bool {
	return !loadOnly && !initOnly
}

var errStackReadinessDeadline = errors.New("stack readiness deadline")

// waitForServiceReadiness owns the command-level deadline. WaitReady owns the
// diagnosis and retry policy, so headless and interactive runs cannot drift
// into separate polling implementations again.
func waitForServiceReadiness(
	ctx context.Context,
	flow *orchestration.Flow,
	started <-chan error,
	timeout time.Duration,
	afterCheck func(context.Context, *orchestration.ReadinessFailure),
) error {
	readinessCtx, cancel := context.WithTimeoutCause(ctx, timeout, errStackReadinessDeadline)
	defer cancel()
	err := control.WaitReady(readinessCtx, flow, started, afterCheck)
	if errors.Is(context.Cause(readinessCtx), errStackReadinessDeadline) && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("%w reached after %s: %w", errStackReadinessDeadline, timeout, err)
	}
	return err
}

// shouldIsolateInvocation decides whether this run takes a generated identity
// for the resources it owns. A run with temporary ports is throwaway, and the
// run path is the only caller that knows it: `codefly ci run` shares the flag
// name to isolate a port space inside a CODEFLY_HOME that is already per-run,
// and its conformance workspace must keep the resource names it has always
// used. An explicit --naming-scope, including an explicitly empty one, is the
// caller stating what it wants the run named — honored either way.
func shouldIsolateInvocation(temporaryPorts, namingScopeExplicit bool) bool {
	return temporaryPorts && !namingScopeExplicit
}

func validateOpenDashboardFlag(open, cliServer bool) error {
	if open && !cliServer {
		return errors.New("--open requires --cli-server")
	}
	return nil
}

// validateSingleRootFlags rejects the flags that only mean something for a run
// with one root. --service-path IS the service selection, and --stand-alone
// carves the origin out of its own graph — neither has a reading that extends
// to a second root.
//
// --exclude-root does: it leaves out the origin, the first service named, and
// the services named after it are still roots the run starts beside what the
// origin depends on. That is the run a dependency session asks for when the
// journey it drives needs a service in nobody's closure (the SDK's
// WithCoRoots): the caller stands where the origin would, and names the rest.
func validateSingleRootFlags(args []string, servicePath string, standAlone bool) error {
	if len(args) < 2 {
		return nil
	}
	for _, flag := range []struct {
		name string
		set  bool
	}{
		{"--service-path", servicePath != ""},
		{"--stand-alone", standAlone},
	} {
		if flag.set {
			return fmt.Errorf("%s runs a single service, but %d were named", flag.name, len(args))
		}
	}
	return nil
}

// rootService is a co-root resolved from the command line: a service this run
// starts beside the origin, with the module it belongs to.
type rootService struct {
	module  *resources.Module
	service *resources.Service
	unique  string
}

// loadCoRoots resolves every service named after the first into the co-roots
// the flow starts alongside the origin.
func loadCoRoots(ctx context.Context, workspace *resources.Workspace, args []string, origin string) ([]string, []*rootService, error) {
	if len(args) < 2 {
		return nil, nil, nil
	}
	named := map[string]bool{origin: true}
	var uniques []string
	var roots []*rootService
	for _, arg := range args[1:] {
		service, module, err := workspace.FindUniqueModuleServiceByName(ctx, arg)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot find service %s: %w", arg, err)
		}
		unique := resources.WithUnique(service).Unique()
		if named[unique] {
			return nil, nil, fmt.Errorf("service %s is named twice: a service is one root of the run", unique)
		}
		named[unique] = true
		uniques = append(uniques, unique)
		roots = append(roots, &rootService{module: module, service: service, unique: unique})
	}
	return uniques, roots, nil
}

// derivedInputsForRoots resolves the solution injection for every root of the
// run and merges them. Every root that is a solution's service-entry derives
// its own projection onto its own unique, so the merge is solutionrun's, which
// layers the roots' overrides key by key and keeps their notes in order.
func derivedInputsForRoots(module *resources.Module, service *resources.Service, serviceName string, coRoots []*rootService) (solutionrun.RunInputs, error) {
	merged, err := solutionrun.DerivedRunInputs(module, service, serviceName)
	if err != nil {
		return solutionrun.RunInputs{}, err
	}
	for _, root := range coRoots {
		derived, err := solutionrun.DerivedRunInputs(root.module, root.service, root.unique)
		if err != nil {
			return solutionrun.RunInputs{}, err
		}
		merged = solutionrun.Merge(merged, derived)
	}
	return merged, nil
}

// orFirst returns a when it is non-nil, otherwise b. Used to keep the first
// (more meaningful) error when draining a secondary error source.
func orFirst(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// isTerminal checks if stdout is connected to a terminal.
// Returns false in: MCP, Claude Code, CI, Docker, piped output.
func isTerminal() bool {
	fi, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return (fi.Mode() & os.ModeCharDevice) != 0
}

// defaultRuntimeContext seeds the --runtime-context flag default from
// CODEFLY__RUNTIME_CONTEXT when set (so dependency stacks spawned by the SDK
// inherit it), otherwise "free" (codefly picks the first backend advertised
// as available by each service agent at run time).
func defaultRuntimeContext() string {
	if rc := strings.TrimSpace(os.Getenv("CODEFLY__RUNTIME_CONTEXT")); rc != "" {
		return rc
	}
	return resources.RuntimeContextFree
}

// probeDocker reports whether the Docker engine is reachable and, for the
// fallback error/warning, names the docker context/endpoint being probed.
// core's dockerrun clients resolve the active docker context internally for the
// actual connection; resolveDockerHost is a read-only mirror used only to make
// the message actionable ("docker context "orbstack" → unix:///…").
func probeDocker(ctx context.Context) orchestration.DockerStatus {
	name, endpoint := resolveDockerHost(ctx)
	return orchestration.DockerStatus{
		Running:  dockerrun.DockerEngineRunning(ctx),
		Context:  name,
		Endpoint: endpoint,
	}
}

// resolveDockerHost resolves the Docker endpoint the way the docker CLI does —
// an explicit DOCKER_HOST wins, otherwise the active `docker context` endpoint —
// for user-facing messaging only (it does not mutate the environment). Returns
// the resolved context name (empty when DOCKER_HOST is set) and endpoint.
func resolveDockerHost(ctx context.Context) (contextName, endpoint string) {
	if h := strings.TrimSpace(os.Getenv("DOCKER_HOST")); h != "" {
		return "", h
	}
	name := strings.TrimSpace(os.Getenv("DOCKER_CONTEXT"))
	if name == "" {
		if out, err := exec.CommandContext(ctx, "docker", "context", "show").Output(); err == nil {
			name = strings.TrimSpace(string(out))
		}
	}
	if name == "" || name == "default" {
		return name, ""
	}
	// docker resolves the active context itself (DOCKER_CONTEXT, then the
	// configured current context), so the inspect names none.
	out, err := exec.CommandContext(ctx, "docker", "context", "inspect", "--format", "{{ .Endpoints.docker.Host }}").Output()
	if err != nil {
		return name, ""
	}
	return name, strings.TrimSpace(string(out))
}

// runEnvironment resolves the selected environment this run executes in. The
// workspace declaration (secret backends, configuration profile, naming
// policy, …) wins over defaults, and the --naming-scope override applies to
// this invocation's copy only — never to the shared declaration.
// An explicitly passed empty --naming-scope clears a declared scope; an
// absent flag keeps it.
func runEnvironment(workspace *resources.Workspace) (*environments.Environment, error) {
	env, err := orchestration.SelectEnvironment(workspace, environmentName)
	if err != nil {
		return nil, err
	}
	if namingScope != "" || namingScopeExplicit {
		env.NamingScope = namingScope
		// The SDK names a test's dependency stack itself: a scope its session
		// generated is throwaway, as one this command generates is.
		orchestration.DeclareSessionScope(env, session.FromEnvironment(os.Environ()))
	}
	return env, nil
}

// runFixture resolves the fixture this run uses and verifies it against the
// composed packages. The verified value is the RESOLVED one, not the --fixture
// flag: an environment declares the fixture its runtime uses, so a workspace
// naming one in workspace.codefly.yaml runs with the flag unset, and a typo
// there reaches the stack exactly as an unverified flag would.
func runFixture(ctx context.Context, workspace *resources.Workspace, env *environments.Environment) (string, error) {
	return composition.ResolveFixtureSelection(ctx, workspace, env, fixture)
}

// runModuleSeeds names the modules this run starts from: the origin's, plus one
// per co-root. Everything else in the graph is reached from these, so nothing
// has to restate which modules take part in the run.
//
// coRoots is a parameter rather than a read of the package var it is always
// called with: the seeds have to cover every root, so a caller that forgets to
// assign that var first would derive the graph of the origin alone, and the
// co-root would then fail to resolve against a graph that never held it.
func runModuleSeeds(module *resources.Module, coRoots []string) []string {
	seeds := make([]string, 0, 1+len(coRoots))
	seeds = append(seeds, module.Name)
	for _, unique := range coRoots {
		name, _ := resources.SplitUnique(unique)
		seeds = append(seeds, name)
	}
	return seeds
}

// newRunFlow selects the environment and wires the run flow up to — but
// excluding — agent creation, so this call site stays testable without
// spawning agent processes.
func newRunFlow(ctx context.Context, workspace *resources.Workspace, module *resources.Module, service *resources.Service) (*orchestration.Flow, error) {
	w := wool.Get(ctx).In("runService", wool.ThisField(resources.WithUnique(service)))

	if err := resources.ValidateRuntimeContext(runtimeContext); err != nil {
		return nil, w.NewError("Invalid runtime context: %s", runtimeContext)
	}

	env, err := runEnvironment(workspace)
	if err != nil {
		return nil, w.Wrap(err)
	}

	// The local authority's fixture-composition document is merged from the
	// composed modules' fragments before anything reads the configuration.
	if fixtureErr := provisionFixtureComposition(ctx, workspace, env); fixtureErr != nil {
		return nil, w.Wrap(fixtureErr)
	}

	// Parse remote services
	remoteServices, err := parseRemote(workspace, remotes)
	if err != nil {
		return nil, w.Wrap(err)
	}
	w.Info("Running with remotes", wool.Field("remotes", remoteServices))

	flow, err := orchestration.NewFlow(ctx, workspace, module, service, env, orchestration.RunMode,
		orchestration.WithRunModuleClosure(runModuleSeeds(module, runCoRoots)...),
		NativeAuthorityPrerequisites(env),
		orchestration.WithCompositionCheck(gitops.PermissionPreflight(false)))
	if err != nil {
		return nil, w.Wrap(err)
	}

	generated, err := provisionGeneratedSecrets(ctx, workspace, env)
	if err != nil {
		return nil, w.Wrap(err)
	}
	if len(generated) > 0 {
		cli.Info("generated %s, as environment %s's service-secrets declare (values never printed)", strings.Join(generated, ", "), env.Name)
	}

	if recoverServiceOnce != "" {
		if err = flow.WithServiceExitRecovery(recoverServiceOnce); err != nil {
			return nil, w.Wrap(err)
		}
	}
	flow.WithOutputSink(cli.NewOutputSink())
	flow.WithLoadOnly(loadOnly)
	flow.WithInitOnly(initOnly)
	flow.WithOutputEnv(outputEnv)
	if outputEnvService != "" {
		if outputEnv == "" {
			return nil, w.NewError("--output-env-service requires --output-env")
		}
		if _, err = flow.ServiceFromUnique(outputEnvService); err != nil {
			return nil, w.Wrapf(err, "cannot select output environment service %q", outputEnvService)
		}
		flow.WithOutputEnvService(outputEnvService)
	}
	flow.WithCoRoots(runCoRoots...)
	flow.WithStandAlone(standAlone)
	flow.WithExcludeRoot(excludeRoot)
	flow.WithRuntimeContext(runtimeContext)
	flow.WithTemporaryPorts(temporaryPorts)
	// Derived ports are claimed on this machine, so a run beside another run
	// skips a port that run claims or another process holds.
	flow.WithPortClaims(portclaims.Default())
	if shouldIsolateInvocation(temporaryPorts, namingScopeExplicit) {
		if invocation := flow.WithIsolatedInvocation(); invocation != "" {
			cli.Info(
				"isolated invocation %s: ephemeral ports, and every agent, container and runtime state directory this run owns is named under that scope",
				invocation,
			)
		}
	}
	// Only the "free" default lets codefly pick an advertised backend, so only
	// then do we probe Docker (which shells out to the docker CLI). An explicit
	// context is honored as-is and needs no probe.
	if runtimeContext == resources.RuntimeContextFree {
		flow.WithStartDocker(startDocker)
		flow.WithDockerStatus(probeDocker(ctx))
	}
	selectedFixture, err := runFixture(ctx, workspace, env)
	if err != nil {
		return nil, w.Wrap(err)
	}
	flow.WithFixture(selectedFixture)
	overrides, err := parseSetOverrides(setOverrides)
	if err != nil {
		return nil, w.Wrap(err)
	}
	// --set is layered last so an operator pinning a key by hand is
	// authoritative by construction, rather than by parseSetOverrides happening
	// to let the final duplicate entry win.
	flow.WithOverrides(mergeOverrides(derivedOverrides, overrides))
	if attachErr := attachLauncher(ctx, flow, workspace, env, selectedFixture); attachErr != nil {
		return nil, w.Wrap(attachErr)
	}
	flow.WithRemotes(remoteServices)
	runtimeSelection, err := parseRuntimeContextFor(runtimeContextFor)
	if err != nil {
		return nil, w.Wrap(err)
	}
	resolvedProfile, err := workspace.ResolveRunProfile(ctx, profile, resources.RunProfile{ExcludeDependencies: excludeDependencies, ExcludeWorkspaceConfigurations: excludeWorkspaceConfigurations, Runtime: runtimeSelection})
	if err != nil {
		return nil, w.Wrap(err)
	}
	if err := flow.WithRunProfile(resolvedProfile); err != nil {
		return nil, w.Wrap(err)
	}
	return flow, nil
}

func initRunService(ctx context.Context, workspace *resources.Workspace, module *resources.Module, service *resources.Service) (*orchestration.Flow, error) {
	w := wool.Get(ctx).In("runService", wool.ThisField(resources.WithUnique(service)))
	// Catch panic
	defer w.Catch()

	flow, err := newRunFlow(ctx, workspace, module, service)
	if err != nil {
		return nil, err
	}

	// Projection is unconditional. A companion agent reaches Docker only
	// through a Core package, so it creates containers even on a run where
	// nothing selects a Docker-capable context, and one created with no
	// recovery label is one no later sweep can ever match. The flow projects
	// it again for every agent it spawns; resolving it here is what lets the
	// sweep below run before InitManagers does.
	scope, scopeErr := flow.ContainerRecoveryScope()
	if scopeErr != nil {
		return flow, scopeErr
	}
	// Sweeping talks to a daemon a Local/Nix selection must not require, so it
	// stays keyed to what this run can actually select.
	if slices.ContainsFunc(flow.SelectableRuntimeContexts(), shouldSweepStaleContainers) {
		if err = dockerrun.ReapDisposableContainers(ctx, scope); err != nil {
			return flow, fmt.Errorf("recover disposable containers: %w", err)
		}
		if err = dockerrun.ReapStaleContainers(ctx, scope); err != nil {
			return flow, fmt.Errorf("recover scoped containers: %w", err)
		}
	}

	// Return the flow even when init fails: InitManagers spawns agents
	// incrementally (and Load can fail after they're live), so a partial failure
	// leaves live runners the caller must tear down via stopFresh(). Handing back
	// a nil flow here silently orphaned them — their process groups then survived
	// until the next run's reaper.
	err = flow.InitManagers(ctx)
	if err != nil {
		return flow, w.Wrap(err)
	}
	err = flow.Load(ctx)
	if err != nil {
		return flow, w.Wrap(err)
	}
	return flow, nil
}

// parseSetOverrides turns repeatable --set entries of the form
// "service:KEY=VAL" into a serviceName -> KEY -> VAL map. It splits on the
// first ':' (so the service prefix is unambiguous) and the first '=' (so the
// value may contain '=' or ':'). Malformed entries are rejected with a clear error.
func parseSetOverrides(entries []string) (map[string]map[string]string, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	out := make(map[string]map[string]string)
	for _, entry := range entries {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		service, kv, ok := strings.Cut(entry, ":")
		if !ok || service == "" {
			return nil, fmt.Errorf("--set %q is malformed: expected <service>:KEY=VAL", entry)
		}
		key, value, ok := strings.Cut(kv, "=")
		if !ok || key == "" {
			return nil, fmt.Errorf("--set %q is malformed: expected <service>:KEY=VAL", entry)
		}
		if out[service] == nil {
			out[service] = make(map[string]string)
		}
		out[service][key] = value
	}
	return out, nil
}

// mergeOverrides layers per-service override maps, later layers winning key by
// key. It is what lets --set be applied over the run path's derived injections
// without either silently dropping the other. Returns nil when nothing is set,
// so a flow with no overrides is indistinguishable from one that never had any.
func mergeOverrides(layers ...map[string]map[string]string) map[string]map[string]string {
	merged := make(map[string]map[string]string)
	for _, layer := range layers {
		for service, values := range layer {
			if merged[service] == nil {
				merged[service] = make(map[string]string, len(values))
			}
			maps.Copy(merged[service], values)
		}
	}
	if len(merged) == 0 {
		return nil
	}
	return merged
}

func parseRemote(_ *resources.Workspace, remotes []string) ([]*orchestration.Remote, error) {
	var out []*orchestration.Remote
	// Remote should be unique-ish:env
	for _, remote := range remotes {
		tokens := strings.Split(remote, ":")
		if len(tokens) != 2 {
			return nil, errors.New("remote should be in the format: service:env")
		}
		serviceWithModule, err := resources.ParseServiceWithOptionalModule(tokens[0])
		if err != nil {
			return nil, err
		}
		// Need to check if we know this environment
		env := &environments.Environment{Name: tokens[1]}
		out = append(out, &orchestration.Remote{ServiceWithModule: serviceWithModule, Environment: env})
	}
	return out, nil
}

func runService(ctx context.Context, flow *orchestration.Flow) error {
	// Catch panic
	w := wool.Get(ctx).In("runService")
	defer w.Catch()
	err := flow.Start(ctx)
	if err != nil {
		return w.Wrapf(err, "cannot start service")
	}
	return nil
}

func stopService(ctx context.Context, flow *orchestration.Flow) error {
	// Catch panic
	w := wool.Get(ctx).In("stopService")
	defer w.Catch()
	if flow == nil {
		return nil
	}
	w.Debug("Stopping services")
	err := flow.Stop()
	if err != nil {
		return w.Wrapf(err, "cannot stop service")
	}
	return nil
}

func init() {
	ServiceCmd.Flags().BoolVar(&withCLIServer, "cli-server", false, "Start CLI server")
	ServiceCmd.Flags().BoolVar(&openDashboard, "open", false, "Open the dashboard in the default browser (requires --cli-server)")
	ServiceCmd.Flags().StringVar(&runtimeContext, "runtime-context", defaultRuntimeContext(), "Runtime context for the flow (native/container/nix/free; free picks the first advertised backend)")
	ServiceCmd.Flags().Lookup("runtime-context").Annotations = map[string][]string{"codefly.dev/reference-default": {resources.RuntimeContextFree}}
	ServiceCmd.Flags().StringVar(&namingScope, "naming-scope", "", NamingScopeUsage)
	ServiceCmd.Flags().BoolVar(&temporaryPorts, "temporary-ports", false, TemporaryPortsUsage)
	ServiceCmd.Flags().BoolVar(&standAlone, "stand-alone", false, "Begin service as standalone, i.e. without its dependencies")
	ServiceCmd.Flags().StringVar(&servicePath, "service-path", "", "Path to the service")
	ServiceCmd.Flags().StringVar(&outputEnv, "output-env", "", "Write one service's full SDK/runtime environment to an owner-only file")
	ServiceCmd.Flags().StringVar(&recoverServiceOnce, "recover-service-once", "", "Restart the named module/service once if its workload exits after startup")
	ServiceCmd.Flags().StringVar(&outputEnvService, "output-env-service", "", "Service whose runtime environment to export (module/service; defaults to the root service)")
	ServiceCmd.Flags().BoolVar(&excludeRoot, "exclude-root", false, "Exclude root service (the first one named; services named after it still start)")
	ServiceCmd.Flags().BoolVar(&initOnly, "init-only", false, "Initialize service only, i.e. without running it")
	ServiceCmd.Flags().BoolVar(&loadOnly, "load-only", false, "LoadRequired service only, i.e. without running it")
	ServiceCmd.Flags().StringVar(&environmentName, "env", orchestration.LocalEnvironmentName, "Workspace environment to run")
	ServiceCmd.Flags().StringSliceVar(&silent, "silent", nil, "Silence services in CLI output")
	ServiceCmd.Flags().StringVar(&profile, "profile", "", "Named workspace run profile")
	ServiceCmd.Flags().StringSliceVar(&runtimeContextFor, "runtime-context-for", nil, RuntimeContextForUsage)
	ServiceCmd.Flags().StringSliceVar(&excludeDependencies, "exclude-dependency", nil, "Exclude optional dependency services from the run (repeatable, e.g. infra/temporal)")
	ServiceCmd.Flags().StringSliceVar(&excludeWorkspaceConfigurations, "exclude-workspace-configuration", nil, "Exclude a workspace configuration group from the run, with the producers its values name (repeatable)")
	ServiceCmd.Flags().StringVar(&fixture, "fixture", "", "Fixture override (defaults to the selected Codefly environment)")
	ServiceCmd.Flags().StringSliceVar(&setOverrides, "set", nil, "Per-service runtime env override (repeatable), e.g. --set warden:CODEFLY__FIXTURE=dogfood")
	ServiceCmd.Flags().StringSliceVar(&remotes, "remote", nil, "Remote services")
	ServiceCmd.Flags().BoolVar(&headless, "headless", false, "Run without TUI (auto-enabled when no TTY, e.g. MCP, CI, pipes)")
	ServiceCmd.Flags().Duration("readiness-timeout", 5*time.Minute, "Maximum time to wait for the flow to become ready")
	ServiceCmd.Flags().BoolVar(&startDocker, "start-docker", true, "Auto-start a local Docker engine (OrbStack/Docker Desktop/colima/…) if a service needs Docker and it isn't running; --start-docker=false to disable")
}
