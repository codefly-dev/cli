package ci

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/codefly-dev/cli/pkg/orchestration"
	"github.com/codefly-dev/core/architecture"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/services"
	"github.com/codefly-dev/core/wool"
)

// Silent services in the CLI
var silent []string

// Scope for the runtime: affect ports to avoid conflict with run
// Useful for testing/CI
var scope string

// Runtime context
var runtimeContext string

// load only mode
var loadOnly bool

// init only mode
var initOnly bool

// Test suites selected for CI. Empty means each agent's advertised default.
var testSuites []string

// ciTestTimeout is the budget forwarded to each agent's Test request. Empty
// leaves the agent's own default in force.
var ciTestTimeout string

const ciTestTimeoutFlag = "test-timeout"
const ciTestTimeoutUsage = "Test budget forwarded to each agent's Test request, as a Go duration (e.g. 45m); the agent decides what it bounds (Go: the whole test binary). Default: each agent's own budget"

// validateTestTimeout refuses a budget no agent could honour before any
// service starts, so a typo is not discovered after the dependencies are up.
func validateTestTimeout(value string) error {
	_, err := parseTestTimeout(value)
	return err
}

// Zero preserves the agent's own budget, distinct from any explicit duration.
func parseTestTimeout(value string) (time.Duration, error) {
	if value == "" {
		return 0, nil
	}
	budget, err := time.ParseDuration(value)
	if err != nil {
		return 0, fmt.Errorf("--test-timeout %q is not a duration (e.g. 45m): %w", value, err)
	}
	if budget <= 0 {
		return 0, fmt.Errorf("--test-timeout %q must be positive", value)
	}
	return budget, nil
}

// temporaryPorts asks the runtime allocator for OS-probed ephemeral ports so a
// CI run's port space cannot collide with another run's on the same host.
var temporaryPorts bool

// portOverrideFlags carries raw --override-port entries (endpoint=port) before
// they are parsed into an EndpointDestination→port map.
var portOverrideFlags []string

// parsePortOverrides turns "app/subject/rest=45001" entries into an
// EndpointDestination→port map for orchestration.Flow.WithPortOverrides.
func parsePortOverrides(entries []string) (map[string]uint16, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	overrides := make(map[string]uint16, len(entries))
	for _, entry := range entries {
		destination, raw, ok := strings.Cut(entry, "=")
		destination = strings.TrimSpace(destination)
		raw = strings.TrimSpace(raw)
		if !ok || destination == "" || raw == "" {
			return nil, fmt.Errorf("invalid --override-port %q: want endpoint=port (e.g. app/subject/rest=45001)", entry)
		}
		port, err := strconv.ParseUint(raw, 10, 16)
		if err != nil || port == 0 {
			return nil, fmt.Errorf("invalid --override-port %q: %q is not a valid port", entry, raw)
		}
		overrides[destination] = uint16(port)
	}
	return overrides, nil
}

// Scheduler controls shared by every affected-service validation command.
// Zero jobs selects a conservative machine-derived default.
var (
	ciJobs     int
	ciFailFast bool
)

type Action func(ctx context.Context, workspace *resources.Workspace, module *resources.Module, service *resources.Service) error

type flowStopper interface {
	Stop() error
}

type flowAgentOwner interface {
	AgentCacheKeys() []string
}

// runAndStopFlow guarantees that every CI flow is stopped exactly once. Both
// the operation and teardown errors are retained so a cleanup failure cannot
// hide the original build/test/deploy failure (or vice versa).
func runAndStopFlow(flow flowStopper, action func() error) (result error) {
	stopped := false
	stop := func() error {
		if stopped {
			return nil
		}
		stopped = true
		if flow == nil {
			return nil
		}
		err := flow.Stop()
		if owner, ok := flow.(flowAgentOwner); ok {
			for _, cacheKey := range owner.AgentCacheKeys() {
				services.ClearAgent(cacheKey)
			}
		}
		return err
	}
	defer func() {
		if err := stop(); err != nil {
			result = errors.Join(result, fmt.Errorf("cannot stop flow: %w", err))
		}
	}()

	if action == nil {
		return nil
	}
	return action()
}

func stopFlowAfterError(flow *orchestration.Flow, err error) error {
	return runAndStopFlow(flow, func() error { return err })
}

func CI(ctx context.Context, workspace *resources.Workspace, action Action) error {
	w := wool.Get(ctx).In("deployCI")
	// Load dependencies
	deps, err := architecture.NewServiceDependencies(ctx, workspace)
	if err != nil {
		return w.Wrapf(err, "Cannot load dependencies")
	}
	entryPoints, err := deps.EntryPoints(ctx)
	if err != nil {
		return w.Wrapf(err, "Cannot get entrypoints")
	}
	alreadyRan := make(map[string]bool)
	for _, entry := range entryPoints {
		// Get a topological order of the services up to entryPoint
		order, err := deps.OrderTo(ctx, entry.Unique)
		if err != nil {
			return w.Wrapf(err, "Cannot get order to <%s>", entry.Unique)
		}
		w.Debug("Order", wool.Field("to", entry.Unique), wool.Field("order", order))
		order = append(order, entry)
		for _, svc := range order {
			if alreadyRan[svc.Unique] {
				continue
			}
			w.Info("Handling services", wool.Field("service", svc.Unique))

			ref, err := resources.ParseServiceWithOptionalModule(svc.Unique)
			if err != nil {
				return w.Wrapf(err, "Cannot parse service <%s>", svc.Unique)
			}

			module, err := workspace.LoadModuleFromName(ctx, ref.Module)
			if err != nil {
				return w.Wrapf(err, "Cannot load module <%s>", ref.Module)
			}
			service, err := module.LoadServiceFromName(ctx, ref.Name)
			if err != nil {
				return w.Wrapf(err, "Cannot load service <%s>", svc.Unique)
			}

			service.WithModule(module.Name)

			err = action(ctx, workspace, module, service)
			if err != nil {
				return w.Wrapf(err, "Cannot run CI %T for service <%s>", action, svc.Unique)
			}
			alreadyRan[svc.Unique] = true
		}
	}
	return nil
}

// ScheduleOptions controls bounded affected-service execution. Tasks of
// LockDependencyClosure phases, and always the test phase whatever the flag
// says, lock their runtime dependency closure so two flows cannot concurrently
// own one runtime dependency agent. A fresh test plan then narrows this using
// the advertised suite (see prepareTestTasks); a replayed plan keeps its saved
// ownership.
type ScheduleOptions struct {
	Jobs                  int
	FailFast              bool
	LockDependencyClosure bool
	DisposableImages      bool
	Phase                 string
	Suite                 string
	RuntimeContext        string
	Reporter              *Reporter
}

// WithPlan retains the serial, fail-fast behavior expected by older callers.
// User-facing CI commands call WithPlanOptions with their scheduler flags.
func WithPlan(ctx context.Context, workspace *resources.Workspace, plan *Plan, action Action) error {
	return WithPlanOptions(ctx, workspace, plan, action, ScheduleOptions{Jobs: 1, FailFast: true})
}

type ciScheduledTask struct {
	index          int
	planned        PlannedService
	remaining      int
	dependents     []int
	prerequisites  []string
	failedRequired []string
	resources      []string
	preparationErr error
}

type ciTaskResult struct {
	index int
	err   error
}

type ciTaskFailure struct {
	index   int
	service string
	err     error
}

// WithPlanOptions executes each affected service once, allowing independent
// graph nodes to run concurrently while each phase's prerequisites complete
// first (test tasks do not depend on other test results). Failures and blocked
// dependents are reported in plan order regardless of completion order.
func WithPlanOptions(ctx context.Context, workspace *resources.Workspace, plan *Plan, action Action, options ScheduleOptions) error {
	w := wool.Get(ctx).In("affectedCI")
	if plan == nil {
		return w.NewError("CI plan is nil")
	}
	if workspace == nil {
		return w.NewError("workspace is nil")
	}
	if action == nil {
		return w.NewError("CI action is nil")
	}
	if len(plan.Services) == 0 {
		if options.Reporter != nil {
			_, err := options.Reporter.registerTasks(ctx, workspace, options, nil)
			return err
		}
		return nil
	}
	jobs, err := normalizeCIJobs(options.Jobs)
	if err != nil {
		return err
	}

	tasks, err := buildScheduledTasks(ctx, workspace, plan, options)
	if err != nil {
		return err
	}
	if jobs > len(tasks) {
		jobs = len(tasks)
	}
	var reportTaskIDs []string
	if options.Reporter != nil {
		reportTaskIDs, err = options.Reporter.registerTasks(ctx, workspace, options, tasks)
		if err != nil {
			return err
		}
	}
	// A replayed plan binds its saved ownership; only fresh plans are narrowed.
	if options.Phase == ciPhaseTest && plan.replay == nil {
		prepareTestTasks(ctx, workspace, tasks, options.Suite, options.Reporter, reportTaskIDs)
	}

	scheduler := &ciScheduler{
		workspace:       workspace,
		action:          action,
		options:         options,
		jobs:            jobs,
		tasks:           tasks,
		reportTaskIDs:   reportTaskIDs,
		results:         make(chan ciTaskResult, len(tasks)),
		activeResources: map[string]bool{},
	}
	for i := range tasks {
		if tasks[i].remaining == 0 {
			scheduler.ready = append(scheduler.ready, i)
		}
	}

	for scheduler.settled < len(tasks) {
		scheduler.launchRunnable(ctx)

		if scheduler.running == 0 {
			if scheduler.stopScheduling {
				break
			}
			if len(scheduler.ready) == 0 {
				return fmt.Errorf("affected-service scheduler stalled: selected dependency graph is cyclic or incomplete")
			}
			return fmt.Errorf("affected-service scheduler stalled on resource ownership")
		}

		select {
		case result := <-scheduler.results:
			scheduler.collect(result)
			if result.err != nil && options.FailFast {
				scheduler.stopScheduling = true
			}
			scheduler.settle(result.index, result.err == nil, []string{tasks[result.index].planned.Service})
		case <-ctx.Done():
			if scheduler.contextErr == nil {
				scheduler.contextErr = ctx.Err()
			}
			scheduler.stopScheduling = true
		}
	}

	// A cancellation can win the select repeatedly while workers are cleaning
	// up. Drain every running action before returning so no flow or agent is
	// left behind after the command exits.
	for scheduler.running > 0 {
		scheduler.collect(<-scheduler.results)
	}

	return scheduler.conclude(w)
}

// ciScheduler is the state of one WithPlanOptions run: the tasks, which of
// them are ready, running or settled, and what the run owes the reporter.
type ciScheduler struct {
	workspace     *resources.Workspace
	action        Action
	options       ScheduleOptions
	jobs          int
	tasks         []ciScheduledTask
	reportTaskIDs []string

	ready           []int
	results         chan ciTaskResult
	activeResources map[string]bool
	running         int
	settled         int
	stopScheduling  bool
	contextErr      error
	failures        []ciTaskFailure
	blocked         []string
}

// launchRunnable starts ready tasks until the job limit, a resource conflict
// or a stop is reached.
func (scheduler *ciScheduler) launchRunnable(ctx context.Context) {
	for scheduler.running < scheduler.jobs && !scheduler.stopScheduling {
		if err := ctx.Err(); err != nil {
			scheduler.contextErr = err
			scheduler.stopScheduling = true
			return
		}
		position := firstRunnableTask(scheduler.ready, scheduler.tasks, scheduler.activeResources)
		if position < 0 {
			return
		}
		index := scheduler.ready[position]
		scheduler.ready = append(scheduler.ready[:position], scheduler.ready[position+1:]...)
		for _, resource := range scheduler.tasks[index].resources {
			scheduler.activeResources[resource] = true
		}
		scheduler.running++
		task := scheduler.tasks[index]
		taskContext := ctx
		if scheduler.options.Phase == ciPhaseTest {
			taskContext = context.WithValue(taskContext, testOwnershipKey{}, task.resources)
		}
		reportID := ""
		if scheduler.options.Reporter != nil {
			reportID = scheduler.reportTaskIDs[index]
			scheduler.options.Reporter.startTask(reportID)
			taskContext = withCIReportTask(taskContext, scheduler.options.Reporter, reportID)
		}
		go func() {
			err := task.preparationErr
			if err == nil {
				err = runScheduledTask(taskContext, scheduler.options.Reporter, reportID, scheduler.workspace, &task.planned, scheduler.action)
			}
			scheduler.results <- ciTaskResult{index: task.index, err: err}
		}()
	}
}

// collect records one finished task: its report, its released resources and
// its failure.
func (scheduler *ciScheduler) collect(result ciTaskResult) {
	scheduler.running--
	if scheduler.options.Reporter != nil {
		scheduler.options.Reporter.finishTask(scheduler.reportTaskIDs[result.index], result.err)
		scheduler.options.Reporter.publishResult(scheduler.reportTaskIDs[result.index])
	}
	for _, resource := range scheduler.tasks[result.index].resources {
		delete(scheduler.activeResources, resource)
	}
	if result.err != nil {
		scheduler.failures = append(scheduler.failures, ciTaskFailure{index: result.index, service: scheduler.tasks[result.index].planned.Service, err: result.err})
	}
}

// settle marks a task settled and releases or blocks its dependents, walking
// the blocked ones transitively.
func (scheduler *ciScheduler) settle(index int, success bool, blockers []string) {
	queue := []struct {
		index    int
		success  bool
		blockers []string
	}{{index: index, success: success, blockers: blockers}}
	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]
		scheduler.settled++
		for _, dependent := range scheduler.tasks[current.index].dependents {
			task := &scheduler.tasks[dependent]
			task.remaining--
			if !current.success {
				task.failedRequired = append(task.failedRequired, current.blockers...)
			}
			if task.remaining != 0 {
				continue
			}
			if len(task.failedRequired) > 0 {
				blockers := sortedUnique(task.failedRequired)
				scheduler.blocked = append(scheduler.blocked, fmt.Sprintf("%s (failed prerequisite: %s)", task.planned.Service, strings.Join(blockers, ", ")))
				if scheduler.options.Reporter != nil {
					scheduler.options.Reporter.skipTask(scheduler.reportTaskIDs[dependent], reportReasonFailedPrerequisite, blockers)
				}
				queue = append(queue, struct {
					index    int
					success  bool
					blockers []string
				}{index: dependent, blockers: blockers})
				continue
			}
			scheduler.ready = append(scheduler.ready, dependent)
			sort.Ints(scheduler.ready)
		}
	}
}

// conclude reports what the run skipped and joins its failures in plan order.
func (scheduler *ciScheduler) conclude(w *wool.Wool) error {
	options, tasks := scheduler.options, scheduler.tasks
	if len(scheduler.blocked) > 0 {
		sort.Strings(scheduler.blocked)
		w.Warn("Skipping services whose selected prerequisites failed", wool.Field("services", scheduler.blocked))
	}
	if scheduler.stopScheduling && options.FailFast && scheduler.settled < len(tasks) {
		w.Info("Fail-fast stopped unscheduled CI tasks", wool.Field("count", len(tasks)-scheduler.settled))
	}
	if options.Reporter != nil {
		for _, id := range scheduler.reportTaskIDs {
			if scheduler.contextErr != nil {
				options.Reporter.cancelPendingTask(id)
				continue
			}
			if scheduler.stopScheduling && options.FailFast {
				options.Reporter.skipTask(id, reportReasonFailFast, nil)
				continue
			}
		}
	}
	sort.Slice(scheduler.failures, func(i, j int) bool { return scheduler.failures[i].index < scheduler.failures[j].index })
	joined := scheduler.contextErr
	for _, failure := range scheduler.failures {
		joined = errors.Join(joined, fmt.Errorf("service %s: %w", failure.service, failure.err))
	}
	return joined
}

func normalizeCIJobs(jobs int) (int, error) {
	if jobs < 0 {
		return 0, fmt.Errorf("--jobs must be zero (auto) or a positive integer")
	}
	if jobs > 0 {
		return jobs, nil
	}
	jobs = runtime.GOMAXPROCS(0)
	if jobs > 4 {
		jobs = 4
	}
	if jobs < 1 {
		jobs = 1
	}
	return jobs, nil
}

// locksClosureAlways names the phases whose tasks own their runtime closure
// regardless of ScheduleOptions.LockDependencyClosure.
func locksClosureAlways(phase string) bool { return phase == ciPhaseTest }

func resolveScheduledTasks(ctx context.Context, workspace *resources.Workspace, plan *Plan, options ScheduleOptions) ([]ciScheduledTask, error) {
	dependencies, err := architecture.NewServiceDependencies(ctx, workspace)
	if err != nil {
		return nil, fmt.Errorf("load CI scheduler dependency graph: %w", err)
	}
	stage := scheduleStage(options)
	runtimeDependencies := dependencies
	dependencies, err = dependencies.ForStage(stage)
	if err != nil {
		return nil, fmt.Errorf("resolve CI %s graph: %w", stage, err)
	}
	if _, err := dependencies.Graph().TopologicalSort(); err != nil {
		return nil, fmt.Errorf("validate CI scheduler %s dependency graph: %w", stage, err)
	}
	plannedServices := append([]PlannedService(nil), plan.Services...)
	if options.Phase == string(resources.PhaseBuild) {
		selectedServices := map[string]bool{}
		for _, planned := range plannedServices {
			selectedServices[planned.Service] = true
		}
		for _, planned := range plan.Services {
			required, orderErr := dependencies.OrderTo(ctx, planned.Service)
			if orderErr != nil {
				return nil, orderErr
			}
			for _, service := range required {
				if selectedServices[service.Unique] {
					continue
				}
				selectedServices[service.Unique] = true
				plannedServices = append(plannedServices, PlannedService{Service: service.Unique, Classification: "prerequisite", Reasons: []string{"build prerequisite of " + planned.Service}})
			}
		}
	}
	tasks := make([]ciScheduledTask, len(plannedServices))
	selected := make(map[string]int, len(plannedServices))
	for index, planned := range plannedServices {
		if _, exists := selected[planned.Service]; exists {
			return nil, fmt.Errorf("CI plan contains duplicate service %q", planned.Service)
		}
		selected[planned.Service] = index
		tasks[index] = ciScheduledTask{index: index, planned: planned, resources: []string{planned.Service}}
		if !options.LockDependencyClosure && !locksClosureAlways(options.Phase) {
			continue
		}
		// Offline plans retain conservative ownership. Test execution narrows it
		// only after inspecting the selected agent, before any task starts.
		for _, required := range runtimeDependencies.Services() {
			depends, err := runtimeDependencies.DependsOn(planned.Service, required.Unique)
			if err != nil {
				return nil, fmt.Errorf("resolve runtime resources for %s: %w", planned.Service, err)
			}
			if depends {
				tasks[index].resources = append(tasks[index].resources, required.Unique)
			}
		}
		tasks[index].resources = sortedUnique(tasks[index].resources)
	}
	// Tests consume runtime/build readiness, never another service's test result.
	// Their flows own lifecycle ordering; resource locks protect shared agents.
	if options.Phase == ciPhaseTest {
		return tasks, nil
	}
	// Preserve transitive ordering even when an intermediate service is not in
	// the affected set (for example two library consumers separated by a
	// non-selected gateway).
	for dependent := range tasks {
		dependentTask := &tasks[dependent]
		for prerequisite := range tasks {
			if dependent == prerequisite {
				continue
			}
			prerequisiteTask := &tasks[prerequisite]
			depends, err := dependencies.DependsOn(dependentTask.planned.Service, prerequisiteTask.planned.Service)
			if err != nil {
				return nil, fmt.Errorf("resolve scheduler ordering between %s and %s: %w", dependentTask.planned.Service, prerequisiteTask.planned.Service, err)
			}
			if !depends {
				continue
			}
			tasks[prerequisite].dependents = append(tasks[prerequisite].dependents, dependent)
			tasks[dependent].prerequisites = append(tasks[dependent].prerequisites, prerequisiteTask.planned.Service)
			tasks[dependent].remaining++
		}
	}
	for i := range tasks {
		sort.Ints(tasks[i].dependents)
		tasks[i].prerequisites = sortedUnique(tasks[i].prerequisites)
	}
	return tasks, nil
}

func firstRunnableTask(ready []int, tasks []ciScheduledTask, activeResources map[string]bool) int {
	for position, index := range ready {
		runnable := true
		for _, resource := range tasks[index].resources {
			if activeResources[resource] {
				runnable = false
				break
			}
		}
		if runnable {
			return position
		}
	}
	return -1
}

// runScheduledTask stands the task on a verified earlier execution when one is
// eligible and fully restorable, and otherwise executes it. Reuse replaces the
// execution only after its artifacts are on disk and verified, so a dependent
// released by this task reads the same bytes either way.
func runScheduledTask(ctx context.Context, reporter *Reporter, reportID string, workspace *resources.Workspace, planned *PlannedService, action Action) error {
	if reporter != nil && reporter.attemptReuse(reportID) {
		wool.Get(ctx).In("affectedCI").Info("Reusing verified result",
			wool.Field("task", reportID),
			wool.Field("service", planned.Service))
		return nil
	}
	return executePlannedService(ctx, workspace, planned, action)
}

// loadPlannedService resolves one planned service of a plan to its module and
// service.
func loadPlannedService(ctx context.Context, workspace *resources.Workspace, planned *PlannedService) (*resources.Module, *resources.Service, error) {
	ref, err := resources.ParseServiceWithOptionalModule(planned.Service)
	if err != nil {
		return nil, nil, fmt.Errorf("parse planned service %q: %w", planned.Service, err)
	}
	module, err := workspace.LoadModuleFromName(ctx, ref.Module)
	if err != nil {
		return nil, nil, fmt.Errorf("load module %q: %w", ref.Module, err)
	}
	service, err := module.LoadServiceFromName(ctx, ref.Name)
	if err != nil {
		return nil, nil, fmt.Errorf("load service %q: %w", planned.Service, err)
	}
	return module, service, nil
}

func executePlannedService(ctx context.Context, workspace *resources.Workspace, planned *PlannedService, action Action) error {
	w := wool.Get(ctx).In("affectedCI")
	module, service, err := loadPlannedService(ctx, workspace, planned)
	if err != nil {
		return w.Wrap(err)
	}
	service.WithModule(module.Name)
	w.Info("Handling affected service",
		wool.Field("service", planned.Service),
		wool.Field("classification", planned.Classification))
	if err := action(ctx, workspace, module, service); err != nil {
		return w.Wrapf(err, "Cannot run CI action for service <%s>", planned.Service)
	}
	return nil
}

func scheduleStage(options ScheduleOptions) resources.Stage {
	if phaseLocksDependencyClosure(options.Phase) || options.Phase == string(resources.PhaseDeploy) {
		return resources.StageRun
	}
	return resources.StageBuild
}

func buildScheduledTasks(ctx context.Context, workspace *resources.Workspace, plan *Plan, options ScheduleOptions) ([]ciScheduledTask, error) {
	if options.DisposableImages {
		if err := checkDisposablePlan(ctx, workspace, plan, options.Phase); err != nil {
			return nil, err
		}
	}
	if plan.replay == nil {
		return resolveScheduledTasks(ctx, workspace, plan, options)
	}
	allowedPhase := false
	for _, phase := range plan.replay.Invocation.Phases {
		if phase == options.Phase {
			allowedPhase = true
		}
	}
	if !allowedPhase {
		return nil, fmt.Errorf("phase %s is not bound by the replay plan", options.Phase)
	}
	if options.Phase == string(resources.PhaseTest) {
		allowedSuite := false
		for _, suite := range plan.replay.Invocation.Suites {
			if suite == options.Suite {
				allowedSuite = true
			}
		}
		if !allowedSuite {
			return nil, fmt.Errorf("suite %s is not bound by the replay plan", options.Suite)
		}
	}
	var tasks []ciScheduledTask
	for index := range plan.replay.Tasks {
		saved := &plan.replay.Tasks[index]
		if saved.Phase != options.Phase || saved.Suite != options.Suite {
			continue
		}
		tasks = append(tasks, ciScheduledTask{index: len(tasks), planned: saved.Service, prerequisites: cloneStrings(saved.Prerequisites), resources: cloneStrings(saved.Resources)})
	}
	indices := make(map[string]int, len(tasks))
	for index := range tasks {
		indices[tasks[index].planned.Service] = index
	}
	for dependent := range tasks {
		for _, name := range tasks[dependent].prerequisites {
			prerequisite := indices[name]
			tasks[dependent].remaining++
			tasks[prerequisite].dependents = append(tasks[prerequisite].dependents, dependent)
		}
	}

	return tasks, nil
}
