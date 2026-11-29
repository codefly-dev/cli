package agents

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/codefly-dev/cli/cmd/common"
	"github.com/codefly-dev/cli/pkg/cli"
	"github.com/codefly-dev/cli/pkg/dockerhost"
	"github.com/codefly-dev/cli/pkg/sourceworkspace"
	"github.com/codefly-dev/core/agents/manager"
	"github.com/codefly-dev/core/failures"
	civ1 "github.com/codefly-dev/core/generated/go/codefly/ci/v1"
	agentv1 "github.com/codefly-dev/core/generated/go/codefly/services/agent/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/codefly-dev/core/services"
	"github.com/codefly-dev/core/wool"
	"github.com/spf13/cobra"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/structpb"
	"gopkg.in/yaml.v3"
)

// withoutTimestamps strips the timestamps from every public CLI line a
// conformance run captures, so its output reads and compares the same.
const withoutTimestamps = "--timestamps=false"

// formatJSON is the machine-readable report format.
const formatJSON = "json"

// containerPlatform is the platform the container build targets.
const containerPlatform = "linux/amd64"

// The statuses an agent CI report and its stages carry.
const (
	statusPending = "pending"
	statusRunning = "running"
	statusPassed  = "passed"
	statusFailed  = "failed"
	statusSkipped = "skipped"
)

// The stages of an agent CI run, in the order the report lists them.
const (
	stageManifest    = "manifest"
	stageSource      = "source"
	stageBuild       = "build"
	stageAudit       = "audit"
	stageConformance = "conformance"
	stageDrift       = "drift"
)

// The fixture workspace every conformance run creates through the public CLI:
// one module holding one subject the agent under test backs.
const (
	conformanceModule  = "app"
	conformanceSubject = "subject"
)

const (
	agentCIReportSchemaVersion = 1
	agentCIReportFilename      = "report.json"
	serviceAgentKind           = "codefly:service"

	// conformanceModeGeneratedService scaffolds a brand-new service through
	// Builder.Create before running the workspace gate. It is the default.
	conformanceModeGeneratedService = "generated-service"
	// conformanceModeAttachSource runs the workspace gate against a fixture
	// workspace the agent ships, for attach-only agents whose Builder.Create
	// intentionally declines to generate a project template.
	conformanceModeAttachSource    = "attach-existing-source"
	conformanceModeRunnableCreate  = "runnable-create"
	conformanceModeRunnablePackage = "runnable-package"
	// conformanceModeToolboxSession launches the built toolbox through Core's
	// toolbox session — its own sandbox and permission ceiling, a host-owned
	// principal and policy decision point — and runs the owner-declared
	// operations against the live catalog.
	conformanceModeToolboxSession = "toolbox-session"
	// conformanceModeProviderRequests composes each owner-declared operation
	// into the exact request the host would plan and runs it through the real
	// provider broker.
	conformanceModeProviderRequests = "provider-requests"
)

// kindConformanceModes is the conformance mode each non-service agent kind
// owns. A kind absent from this table has no suite wired in and must waive
// conformance explicitly.
var kindConformanceModes = map[string]string{
	string(resources.ToolboxAgent):  conformanceModeToolboxSession,
	string(resources.ProviderAgent): conformanceModeProviderRequests,
}

var AgentCICmd = &cobra.Command{
	Use:   "ci",
	Short: "Validate an agent against source, release, and generated-service CI gates",
	Args:  cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, done := common.NewContext()
		defer done()
		ctx, stop := common.SignalContext(ctx)
		defer stop()

		dir, err := cmd.Flags().GetString("dir")
		if err != nil {
			return err
		}
		if strings.TrimSpace(dir) == "" {
			dir, err = os.Getwd()
			if err != nil {
				return fmt.Errorf("get agent directory: %w", err)
			}
		}
		dir, err = filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("resolve agent directory: %w", err)
		}
		format, err := cmd.Flags().GetString("format")
		if err != nil {
			return err
		}
		format = strings.ToLower(strings.TrimSpace(format))
		if format != "text" && format != formatJSON {
			return fmt.Errorf("unsupported agent CI format %q (use text or json)", format)
		}
		if format == formatJSON {
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			cli.SuppressOutput()
			cli.SetOutputSink(func(wool.Loglevel, string) {})
			defer func() {
				cli.SetOutputSink(nil)
				cli.RestoreOutput()
			}()
		}

		output, err := cmd.Flags().GetString("output")
		if err != nil {
			return err
		}
		if !filepath.IsAbs(output) {
			output = filepath.Join(dir, output)
		}
		if err = os.MkdirAll(output, 0o755); err != nil {
			return fmt.Errorf("create agent CI output directory: %w", err)
		}
		nativeOnly, err := cmd.Flags().GetBool("native-only")
		if err != nil {
			return err
		}
		skipAudit, err := cmd.Flags().GetBool("skip-audit")
		if err != nil {
			return err
		}
		failOnVuln, err := cmd.Flags().GetBool("fail-on-vuln")
		if err != nil {
			return err
		}
		skipConformance, err := cmd.Flags().GetBool("skip-conformance")
		if err != nil {
			return err
		}

		report, runErr := runAgentCI(ctx, agentCIOptions{
			dir:             dir,
			output:          output,
			nativeOnly:      nativeOnly,
			skipAudit:       skipAudit,
			failOnVuln:      failOnVuln,
			skipConformance: skipConformance,
		})
		payload, marshalErr := marshalAgentCIReport(report)
		if marshalErr == nil {
			marshalErr = atomicWrite(filepath.Join(output, agentCIReportFilename), payload, 0o644)
		}
		runErr = errors.Join(runErr, marshalErr)
		if format == formatJSON && len(payload) > 0 {
			_, _ = os.Stdout.Write(payload)
			if runErr != nil {
				return machineReadableAgentCIError{error: runErr}
			}
			return nil
		}
		if marshalErr == nil {
			summary := report.GetSummary()
			cli.Header(1, "Codefly agent CI %s: %d passed, %d failed, %d skipped", report.GetStatus(), summary.GetPassed(), summary.GetFailed(), summary.GetSkipped())
			cli.Info("Report: %s", filepath.Join(output, agentCIReportFilename))
		}
		return runErr
	},
}

func init() {
	AgentCICmd.Flags().String("dir", "", "Agent source directory (default: current directory)")
	AgentCICmd.Flags().String("format", "text", "Final agent CI report format: text or json")
	AgentCICmd.Flags().String("output", ".codefly/agent-ci", "Agent CI report and artifact directory (relative to the agent repository)")
	AgentCICmd.Flags().Bool("native-only", false, "Build only the host agent binary; skip the Linux/amd64 release artifact")
	AgentCICmd.Flags().Bool("skip-audit", false, "Explicitly skip the agent-binary vulnerability audit")
	AgentCICmd.Flags().Bool("fail-on-vuln", true, "Fail on actionable HIGH or CRITICAL agent vulnerabilities")
	AgentCICmd.Flags().Bool("skip-conformance", false, "Explicitly skip fresh generated-service conformance")
}

type machineReadableAgentCIError struct{ error }

func (machineReadableAgentCIError) MachineReadable() bool { return true }

type agentCIOptions struct {
	dir             string
	output          string
	nativeOnly      bool
	skipAudit       bool
	failOnVuln      bool
	skipConformance bool
	// Only release supplies this lookup; standalone agent ci always tests locally.
	sourceAttestation func(context.Context) bool
}

type agentCIState struct {
	report       *civ1.AgentCIReport
	started      time.Time
	manifest     agentYAML
	build        *agentBuildResult
	before       agentWorktreeSnapshot
	temporary    string
	agentHome    string
	conformance  string
	workspaceRaw []byte
	// conformanceApplicable is derived from the installed agent's advertised
	// capabilities. Generated-service conformance requires Builder; attach-source
	// conformance does not. It defaults true until the built binary is inspected.
	conformanceApplicable bool
}

func runAgentCI(ctx context.Context, options agentCIOptions) (*civ1.AgentCIReport, error) {
	started := time.Now().UTC()
	state := &agentCIState{
		started:               started,
		conformanceApplicable: true,
		report: &civ1.AgentCIReport{
			SchemaVersion: uint32(agentCIReportSchemaVersion),
			Command:       "codefly agent ci",
			Options: &civ1.AgentCIOptions{
				NativeOnly:         options.nativeOnly,
				AuditEnabled:       !options.skipAudit,
				FailOnVuln:         options.failOnVuln,
				ConformanceEnabled: !options.skipConformance,
			},
			Status:    statusRunning,
			StartedAt: started.Format(time.RFC3339Nano),
			Summary:   &civ1.AgentCISummary{},
			Stages: []*civ1.AgentCIStage{
				{Name: stageManifest, Status: statusPending},
				{Name: stageSource, Status: statusPending},
				{Name: stageBuild, Status: statusPending},
				{Name: stageAudit, Status: statusPending},
				{Name: stageConformance, Status: statusPending},
				{Name: stageDrift, Status: statusPending},
			},
		},
	}
	temporary, err := os.MkdirTemp("", "codefly-agent-ci-*")
	if err != nil {
		return finalizeAgentCI(state, err), err
	}
	state.temporary = temporary
	state.agentHome = filepath.Join(temporary, "home")
	defer os.RemoveAll(temporary)

	previousHome, hadHome := os.LookupEnv(resources.CodeflyHomeEnv)
	defer func() {
		if hadHome {
			_ = os.Setenv(resources.CodeflyHomeEnv, previousHome)
		} else {
			_ = os.Unsetenv(resources.CodeflyHomeEnv)
		}
		services.ClearAgents()
	}()

	runStage := func(name string, action func() error) error {
		return state.runStage(name, action)
	}

	if err = runStage(stageManifest, func() error {
		manifest, manifestErr := loadAgentCIManifest(options.dir, options.skipConformance)
		if manifestErr != nil {
			return manifestErr
		}
		state.manifest = manifest
		state.report.Agent = &civ1.AgentCIIdentity{Publisher: manifest.Publisher, Kind: manifest.Kind, Name: manifest.Name, Version: manifest.Version}
		state.before, err = snapshotAgentWorktree(ctx, options.dir)
		return err
	}); err != nil {
		return finalizeAgentCI(state, err), err
	}
	var source *agentSourceInvocation
	defer func() {
		if source != nil {
			_ = source.prepared.Close()
		}
	}()
	if err = state.runSourceStage(ctx, options.sourceAttestation, func() error {
		// Resolve against the original home once, before isolating CI. Both
		// validation and packaging use this same private executable selection.
		source, err = prepareAgentCISource(ctx, options.dir, &state.manifest, state.temporary)
		if err != nil {
			return err
		}
		if err = os.Setenv(resources.CodeflyHomeEnv, state.agentHome); err != nil {
			return err
		}
		return nil
	}, func() error { return validateAgentSource(ctx, source) }); err != nil {
		return finalizeAgentCI(state, err), err
	}
	if err := runStage(stageBuild, func() error {
		log := &agentLogger{}
		result := compileAgent(ctx, options.dir, log, options.nativeOnly, true, source)
		state.build = result
		if result.err != nil {
			diagnostics := strings.TrimSpace(strings.Join(log.lines, "\n"))
			if diagnostics != "" {
				return fmt.Errorf("%w\n%s", result.err, boundedAgentCIOutput([]byte(diagnostics)))
			}
			return result.err
		}
		if state.manifest.Kind != serviceAgentKind {
			return nil
		}
		var info *agentv1.AgentInformation
		err := withLocalAgentResolution(func() (err error) {
			info, err = loadBuiltAgentInformation(ctx, &state.manifest)
			return err
		})
		if err != nil {
			return err
		}
		if conformanceMode(&state.manifest) == conformanceModeGeneratedService && !agentAdvertisesCapability(info, agentv1.Capability_BUILDER) {
			state.conformanceApplicable = false
			state.report.Options.ConformanceEnabled = false
		}
		return nil
	}); err != nil {
		return finalizeAgentCI(state, err), err
	}
	if options.skipAudit {
		state.skipStage(stageAudit)
	} else if err := runStage(stageAudit, func() error {
		// Audit the same source selection used for validation and packaging.
		// The candidate's isolated home need not contain a source auditor.
		response, err := runPreparedAgentSourceAudit(ctx, source.prepared, source.home, source.childAgentSource()...)
		if err != nil {
			return fmt.Errorf("audit selected agent source: %w", err)
		}
		return applyAgentAuditPolicy(options.dir, &state.build.ag, response, options.failOnVuln)
	}); err != nil {
		return finalizeAgentCI(state, err), err
	}
	if options.skipConformance || !state.conformanceApplicable {
		state.skipStage(stageConformance)
	} else if err := runStage(stageConformance, func() error {
		workspaceReport, conformanceDir, err := runAgentConformance(ctx, state.temporary, state.agentHome, options.dir, &state.manifest)
		state.workspaceRaw = workspaceReport
		state.conformance = conformanceDir
		return err
	}); err != nil {
		return finalizeAgentCI(state, err), err
	}
	if err := runStage(stageDrift, func() error {
		after, err := snapshotAgentWorktree(ctx, options.dir)
		if err != nil {
			return err
		}
		if !reflect.DeepEqual(state.before.entries, after.entries) {
			return fmt.Errorf("agent CI changed repository state: before=%v after=%v", state.before.entries, after.entries)
		}
		return nil
	}); err != nil {
		// Snapshot comparison is complete, so persisting evidence cannot mask or
		// create source drift. Keep the successful build/conformance artifacts
		// available even when an external edit or a restoration bug trips this
		// final safety gate.
		persistErr := persistAgentCIArtifacts(options, state)
		err = errors.Join(err, persistErr)
		return finalizeAgentCI(state, err), err
	}
	if err := persistAgentCIArtifacts(options, state); err != nil {
		return finalizeAgentCI(state, err), err
	}
	return finalizeAgentCI(state, nil), nil
}

// withLocalAgentResolution runs action with this process resolving agents
// locally, as CODEFLY_AGENT_SOURCE=local does, and restores the selection
// after. The candidate the build stage just installed into CI's private home
// is a local build under its own release name: under remote resolution core
// would fetch that release over it — inspecting the release rather than the
// candidate when it exists, failing when it does not. Only the inspection is
// scoped: children keep the selection their own source asks for.
func withLocalAgentResolution(action func() error) error {
	previous, had := os.LookupEnv(manager.AgentSourceEnv)
	if err := os.Setenv(manager.AgentSourceEnv, "local"); err != nil {
		return err
	}
	defer func() {
		if had {
			_ = os.Setenv(manager.AgentSourceEnv, previous)
		} else {
			_ = os.Unsetenv(manager.AgentSourceEnv)
		}
	}()
	return action()
}

// loadBuiltAgentInformation validates the installed binary produced by the
// build stage and returns its authoritative capability advertisement. This is
// a real agent process/gRPC boundary, not manifest inference: an unreadable
// embedded guide or malformed advertisement fails qualification before
// conformance routing can make a false assumption.
func loadBuiltAgentInformation(ctx context.Context, manifest *agentYAML) (*agentv1.AgentInformation, error) {
	agent := &resources.Agent{
		Kind:      resources.ServiceAgent,
		Publisher: manifest.Publisher,
		Name:      manifest.Name,
		Version:   manifest.Version,
	}
	loaded, err := services.LoadAgent(ctx, agent, "agent-ci-capabilities:"+agent.Unique())
	if err != nil {
		return nil, fmt.Errorf("load built agent capability advertisement: %w", err)
	}
	info, err := loaded.GetAgentInformation(ctx, &agentv1.AgentInformationRequest{})
	if err != nil {
		return nil, fmt.Errorf("read built agent capability advertisement: %w", err)
	}
	return info, nil
}

func agentAdvertisesCapability(info *agentv1.AgentInformation, capability agentv1.Capability_Type) bool {
	if info == nil {
		return false
	}
	for _, advertised := range info.GetCapabilities() {
		if advertised.GetType() == capability {
			return true
		}
	}
	return false
}

func (state *agentCIState) runStage(name string, action func() error) error {
	stage := state.stage(name)
	if stage == nil {
		return fmt.Errorf("unknown agent CI stage %q", name)
	}
	started := time.Now().UTC()
	stage.Status = statusRunning
	startedAt := started.Format(time.RFC3339Nano)
	stage.StartedAt = &startedAt
	err := action()
	finished := time.Now().UTC()
	finishedAt := finished.Format(time.RFC3339Nano)
	stage.FinishedAt = &finishedAt
	stage.DurationMs = agentCIDurationMS(finished.Sub(started))
	if err != nil {
		stage.Status = statusFailed
		stageError := err.Error()
		stage.Error = &stageError
		stage.Failure = failures.FromError("agent-ci."+name, err)
		return fmt.Errorf("agent CI stage %s failed: %w", name, err)
	}
	stage.Status = statusPassed
	return nil
}

// Preparation is shared by source validation, build and audit and always runs.
func (state *agentCIState) runSourceStage(ctx context.Context, attested func(context.Context) bool, prepare, validate func() error) error {
	skip := attested != nil && attested(ctx)
	err := state.runStage(stageSource, func() error {
		if err := prepare(); err != nil {
			return err
		}
		if skip {
			return nil
		}
		return validate()
	})
	if err == nil && skip {
		state.stage(stageSource).Status = statusSkipped
	}
	return err
}

func (state *agentCIState) skipStage(name string) {
	if stage := state.stage(name); stage != nil && stage.Status == statusPending {
		stage.Status = statusSkipped
	}
}

func (state *agentCIState) stage(name string) *civ1.AgentCIStage {
	for _, stage := range state.report.Stages {
		if stage.GetName() == name {
			return stage
		}
	}
	return nil
}

func finalizeAgentCI(state *agentCIState, runErr error) *civ1.AgentCIReport {
	for _, stage := range state.report.Stages {
		if stage.GetStatus() == statusPending || stage.GetStatus() == statusRunning {
			stage.Status = statusSkipped
		}
	}
	finished := time.Now().UTC()
	state.report.FinishedAt = finished.Format(time.RFC3339Nano)
	state.report.DurationMs = agentCIDurationMS(finished.Sub(state.started))
	state.report.Status = statusPassed
	state.report.Summary.Total = reportCount(len(state.report.Stages))
	for _, stage := range state.report.Stages {
		switch stage.GetStatus() {
		case statusPassed:
			state.report.Summary.Passed++
		case statusFailed:
			state.report.Summary.Failed++
		case statusSkipped:
			state.report.Summary.Skipped++
		}
	}
	if runErr != nil {
		state.report.Status = statusFailed
		reportError := runErr.Error()
		state.report.Error = &reportError
		state.report.Failure = failures.FromError("agent-ci", runErr)
	}
	if len(state.workspaceRaw) > 0 && json.Valid(state.workspaceRaw) {
		workspaceReport := &structpb.Struct{}
		if err := protojson.Unmarshal(state.workspaceRaw, workspaceReport); err == nil {
			state.report.WorkspaceReport = workspaceReport
		}
	}
	return state.report
}

func marshalAgentCIReport(report *civ1.AgentCIReport) ([]byte, error) {
	payload, err := (protojson.MarshalOptions{
		Indent:            "  ",
		UseProtoNames:     true,
		EmitDefaultValues: true,
	}).Marshal(report)
	if err != nil {
		return nil, fmt.Errorf("encode agent CI report: %w", err)
	}
	return append(payload, '\n'), nil
}

// reportCount fits a stage count into the report's uint32 counters; a run
// declares six stages, so the saturation is only the conversion's guard.
func reportCount(count int) uint32 {
	if count <= 0 {
		return 0
	}
	if count > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(count)
}

func agentCIDurationMS(duration time.Duration) int32 {
	milliseconds := duration.Milliseconds()
	if milliseconds <= 0 {
		return 0
	}
	const maximum = int64(1<<31 - 1)
	if milliseconds > maximum {
		return int32(maximum)
	}
	return int32(milliseconds)
}

func loadAgentCIManifest(dir string, skipConformance bool) (agentYAML, error) {
	payload, err := os.ReadFile(filepath.Join(dir, "agent.codefly.yaml"))
	if err != nil {
		return agentYAML{}, fmt.Errorf("read agent.codefly.yaml: %w", err)
	}
	var manifest agentYAML
	if err := yaml.Unmarshal(payload, &manifest); err != nil {
		return agentYAML{}, fmt.Errorf("parse agent.codefly.yaml: %w", err)
	}
	if manifest.Publisher == "" || manifest.Kind == "" || manifest.Name == "" || manifest.Version == "" {
		return agentYAML{}, fmt.Errorf("agent.codefly.yaml must have publisher, kind, name, and version")
	}
	if _, _, err := resolveAgentSource(context.Background(), dir, &manifest); err != nil {
		return agentYAML{}, err
	}
	if manifest.Kind == string(resources.RunnableAgent) {
		mode := conformanceMode(&manifest)
		if mode != conformanceModeRunnableCreate && mode != conformanceModeRunnablePackage {
			return agentYAML{}, fmt.Errorf("runnable CI requires explicit conformance.mode: runnable-create or runnable-package")
		}
		handler := manifest.Conformance.Handler
		if !filepath.IsLocal(handler) || handler == "." || filepath.Clean(handler) != handler {
			return agentYAML{}, fmt.Errorf("runnable conformance.handler must name a relative handler file inside the runnable")
		}
		return manifest, nil
	}
	if manifest.Kind != serviceAgentKind {
		if required, owned := kindConformanceModes[manifest.Kind]; owned {
			// The declaration is required whether or not this run waives
			// conformance: a release that ships no fixture has nothing to
			// qualify, and a waiver must stay a waiver of a real suite.
			if conformanceMode(&manifest) != required {
				return agentYAML{}, fmt.Errorf("%s CI requires conformance.mode: %s", manifest.Kind, required)
			}
			if strings.TrimSpace(manifest.Conformance.Fixture) == "" {
				return agentYAML{}, fmt.Errorf("%s conformance requires conformance.fixture naming the owner-declared operations", required)
			}
			return manifest, nil
		}
		// A module agent ships no runtime surface to exercise, so it has no
		// conformance suite and must acknowledge that with --skip-conformance.
		if manifest.Kind == string(resources.ModuleAgent) {
			if !skipConformance {
				return agentYAML{}, fmt.Errorf("%s CI requires --skip-conformance: a module agent has no runtime conformance suite", manifest.Kind)
			}
			return manifest, nil
		}
		return agentYAML{}, fmt.Errorf("agent CI supports codefly:service, codefly:module, codefly:toolbox, codefly:provider, codefly:runnable; got %s", manifest.Kind)
	}
	mode := conformanceMode(&manifest)
	switch mode {
	case conformanceModeGeneratedService:
	case conformanceModeAttachSource:
		if manifest.Conformance == nil || strings.TrimSpace(manifest.Conformance.Fixture) == "" {
			return agentYAML{}, fmt.Errorf("attach-existing-source conformance requires conformance.fixture pointing to a fixture workspace")
		}
	default:
		return agentYAML{}, fmt.Errorf("unsupported conformance mode %q (use %s or %s)", mode, conformanceModeGeneratedService, conformanceModeAttachSource)
	}
	return manifest, nil
}

func conformanceMode(manifest *agentYAML) string {
	if manifest.Conformance == nil || strings.TrimSpace(manifest.Conformance.Mode) == "" {
		return conformanceModeGeneratedService
	}
	return strings.TrimSpace(manifest.Conformance.Mode)
}

type agentSourceInvocation struct {
	prepared  *sourceworkspace.Prepared
	directory string
	home      string
	// bootstrapped says the source packager was built from the candidate's own
	// source (source.agent: self) into home, under the candidate's name and
	// version.
	bootstrapped bool
}

// childCIEnv and childNoColorEnv are what every agent CI child runs under:
// non-interactive, and with output a report can carry verbatim.
const (
	childCIEnv      = "CI=1"
	childNoColorEnv = "CODEFLY_COLOR=never"
)

// childAgentSource is the agent selection a source child runs under. A
// bootstrapped packager is a local build under the candidate's own name and
// version: no release stands for it yet, or one does and must not be fetched
// over the candidate being qualified, so its children run it deliberately
// (CODEFLY_AGENT_SOURCE=local). An explicit selection stays the release it
// names, and core admits it by its release record.
func (s *agentSourceInvocation) childAgentSource() []string {
	if s.bootstrapped {
		return []string{manager.AgentSourceEnv + "=local"}
	}
	return nil
}

func prepareAgentCISource(ctx context.Context, dir string, manifest *agentYAML, temporary string) (*agentSourceInvocation, error) {
	sourceDir, _, err := resolveAgentSource(ctx, dir, manifest)
	if err != nil {
		return nil, err
	}
	prepared, sourceHome, err := prepareAgentPackager(ctx, dir, manifest, temporary)
	if err != nil {
		return nil, err
	}
	failed := true
	defer func() {
		if failed {
			_ = prepared.Close()
		}
	}()
	privateHome := filepath.Join(temporary, "source-packager")
	if !isSelfHostedSourcePackager(manifest) {
		if _, err := manager.ResolveLatest(ctx, prepared.Service.Agent); err != nil {
			return nil, err
		}
		if err := prepared.Service.Save(ctx); err != nil {
			return nil, err
		}
		if err := seedAgentCISourcePackager(sourceHome, privateHome, prepared.Service.Agent); err != nil {
			return nil, err
		}
	}
	failed = false
	return &agentSourceInvocation{prepared: prepared, directory: sourceDir, home: privateHome, bootstrapped: isSelfHostedSourcePackager(manifest)}, nil
}

func validateAgentSource(ctx context.Context, source *agentSourceInvocation) error {
	executable, err := os.Executable()
	if err != nil {
		return fmt.Errorf("resolve Codefly executable: %w", err)
	}
	command := exec.CommandContext(ctx, executable,
		withoutTimestamps,
		"test", "source",
		"--dir", source.directory,
		"--runtime-context", "free",
	)
	agent := source.prepared.Service.Agent
	command.Args = append(command.Args, "--agent", fmt.Sprintf("%s/%s:%s", agent.Publisher, agent.Name, agent.Version))
	command.Dir = source.directory
	command.Env = agentCIChildEnvironment(source.home, append([]string{
		childCIEnv,
		childNoColorEnv,
	}, source.childAgentSource()...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("plugin-owned agent source validation: %w\n%s", err, boundedAgentCIOutput(output))
	}
	return nil
}

func agentCIChildEnvironment(codeflyHome string, additional ...string) []string {
	return agentChildEnvironment(codeflyHome, goWorkOff, additional...)
}

// agentBuildChildEnvironment binds local builds to the exact workspace that
// contains the source module. An empty path means the checkout is standalone;
// it must not inherit an unrelated parent workspace from the operator shell.
func agentBuildChildEnvironment(codeflyHome, goWorkFile string, additional ...string) []string {
	if strings.TrimSpace(goWorkFile) == "" {
		goWorkFile = goWorkOff
	}
	return agentChildEnvironment(codeflyHome, goWorkFile, additional...)
}

func agentChildEnvironment(codeflyHome, goWorkFile string, additional ...string) []string {
	overrideOrder := []string{}
	overrides := map[string]string{}
	setOverride := func(name, value string) {
		if _, exists := overrides[name]; !exists {
			overrideOrder = append(overrideOrder, name)
		}
		overrides[name] = value
	}
	setOverride(resources.CodeflyHomeEnv, codeflyHome)
	for _, entry := range additional {
		name, value, ok := strings.Cut(entry, "=")
		if ok && name != "GOWORK" {
			setOverride(name, value)
		}
	}
	setOverride("GOWORK", goWorkFile)

	environment := make([]string, 0, len(os.Environ())+len(overrides))
	for _, entry := range os.Environ() {
		name, _, ok := strings.Cut(entry, "=")
		if _, overridden := overrides[name]; ok && overridden {
			continue
		}
		environment = append(environment, entry)
	}
	for _, name := range overrideOrder {
		environment = append(environment, name+"="+overrides[name])
	}
	// Agent CI children scan the images they build with syft, which dials
	// DOCKER_HOST or the default socket and never reads the active docker
	// context. Hand them the endpoint the CLI itself resolves, so the SBOM step
	// reaches the same engine as the build on OrbStack, colima or Docker Desktop.
	return dockerhost.Bind(environment)
}

type agentWorktreeSnapshot struct {
	root    string
	entries []string
}

func snapshotAgentWorktree(ctx context.Context, dir string) (agentWorktreeSnapshot, error) {
	rootCommand := exec.CommandContext(ctx, "git", "-C", dir, "rev-parse", "--show-toplevel")
	rootOutput, err := rootCommand.CombinedOutput()
	if err != nil {
		return agentWorktreeSnapshot{}, fmt.Errorf("resolve agent Git root: %w: %s", err, boundedAgentCIOutput(rootOutput))
	}
	root := strings.TrimSpace(string(rootOutput))
	statusCommand := exec.CommandContext(ctx, "git", "-C", root, "status", "--porcelain=v1", "-z", "--untracked-files=all")
	statusOutput, err := statusCommand.Output()
	if err != nil {
		return agentWorktreeSnapshot{}, fmt.Errorf("snapshot agent Git state: %w", err)
	}
	entries := []string{}
	for entry := range bytes.SplitSeq(statusOutput, []byte{0}) {
		if len(entry) > 0 {
			entries = append(entries, string(entry))
		}
	}
	sort.Strings(entries)
	return agentWorktreeSnapshot{root: root, entries: entries}, nil
}

func runAgentConformance(ctx context.Context, temporary, agentHome, agentDir string, manifest *agentYAML) ([]byte, string, error) {
	switch manifest.Kind {
	case string(resources.RunnableAgent):
		return runRunnableConformance(ctx, temporary, agentHome, manifest)
	case string(resources.ToolboxAgent):
		return runToolboxConformance(ctx, temporary, agentDir, manifest)
	case string(resources.ProviderAgent):
		return runProviderConformance(ctx, temporary, agentDir, manifest)
	}
	if conformanceMode(manifest) == conformanceModeAttachSource {
		return runAttachSourceConformance(ctx, temporary, agentHome, agentDir, manifest)
	}
	return runGeneratedServiceConformance(ctx, temporary, agentHome, manifest)
}

// conformanceWorkspaceArguments creates the fixture workspace.
func conformanceWorkspaceArguments(workspace string) []string {
	return []string{withoutTimestamps, "init", "workspace", workspace, "--layout", "modules", "--default"}
}

// conformanceModuleArguments creates the fixture module.
func conformanceModuleArguments() []string {
	return []string{withoutTimestamps, "add", "module", conformanceModule, "--yes"}
}

// localAgentsArguments prefixes a public CLI command line that resolves the
// agent under test from the local agent home.
func localAgentsArguments(arguments ...string) []string {
	return append([]string{withoutTimestamps, "--local-agents"}, arguments...)
}

func runnableConformanceArguments(manifest *agentYAML, output string) [][]string {
	commands := [][]string{
		conformanceWorkspaceArguments("runnable-conformance"),
		conformanceModuleArguments(),
		localAgentsArguments("add", "runnable", conformanceSubject, "--module", conformanceModule, "--agent", manifest.Publisher+"/"+manifest.Name+":"+manifest.Version, "--handler", manifest.Conformance.Handler),
	}
	if conformanceMode(manifest) == conformanceModeRunnablePackage {
		commands = append(commands, localAgentsArguments("build", "runnable", conformanceModule+"/"+conformanceSubject, "--output", output, "--json"))
	}
	return commands
}

// Exercise the exact installed candidate through the public CLI and its live
// Builder contract. The owner declares its supported operation and handler;
// language names and release-version compatibility never select behavior here.
func runRunnableConformance(ctx context.Context, temporary, agentHome string, manifest *agentYAML) ([]byte, string, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, "", err
	}
	workspaceDir := filepath.Join(temporary, "runnable-conformance")
	for i, args := range runnableConformanceArguments(manifest, filepath.Join(workspaceDir, ".codefly", "package")) {
		command := exec.CommandContext(ctx, executable, args...)
		command.Dir = workspaceDir
		if i == 0 {
			command.Dir = temporary
		}
		command.Env = agentCIChildEnvironment(agentHome, "CODEFLY_AGENT_SOURCE=local", childNoColorEnv, childCIEnv)
		if output, err := command.CombinedOutput(); err != nil {
			return nil, workspaceDir, fmt.Errorf("runnable conformance %v: %w\n%s", args, err, boundedAgentCIOutput(output))
		}
	}
	return nil, workspaceDir, nil
}

func agentConformanceEnvironment(agentHome string) []string {
	return dockerhost.Bind(append(os.Environ(),
		resources.CodeflyHomeEnv+"="+agentHome,
		"CODEFLY_AGENT_SOURCE=local",
		childNoColorEnv,
		childCIEnv,
	))
}

func runGeneratedServiceConformance(ctx context.Context, temporary, agentHome string, manifest *agentYAML) ([]byte, string, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, "", fmt.Errorf("resolve Codefly executable: %w", err)
	}
	workspaceName := "agent-conformance"
	workspaceDir := filepath.Join(temporary, workspaceName)
	environment := agentConformanceEnvironment(agentHome)
	setup := []struct {
		label string
		dir   string
		args  []string
	}{
		{label: "create workspace", dir: temporary, args: conformanceWorkspaceArguments(workspaceName)},
		{label: "create module", dir: workspaceDir, args: conformanceModuleArguments()},
		{label: "generate service", dir: workspaceDir, args: localAgentsArguments("add", "service", conformanceModule+"/"+conformanceSubject, "--agent", manifest.Publisher+"/"+manifest.Name+":"+manifest.Version, "--default")},
	}
	for _, item := range setup {
		command := exec.CommandContext(ctx, executable, item.args...)
		command.Dir = item.dir
		command.Env = environment
		if output, err := command.CombinedOutput(); err != nil {
			return readGeneratedWorkspaceReport(workspaceDir), filepath.Join(workspaceDir, ".codefly", "ci"), fmt.Errorf("%s: %w\n%s", item.label, err, boundedAgentCIOutput(output))
		}
	}
	return runWorkspaceGate(ctx, executable, workspaceDir, environment)
}

// runAttachSourceConformance exercises the agent against a fixture workspace it
// ships, so attach-only agents whose Builder.Create declines to scaffold a
// project template are still covered end to end. The fixture is copied out of
// the agent repository so the gate never mutates the agent worktree.
func runAttachSourceConformance(ctx context.Context, temporary, agentHome, agentDir string, manifest *agentYAML) ([]byte, string, error) {
	fixture := manifest.Conformance.Fixture
	fixtureDir := fixture
	if !filepath.IsAbs(fixtureDir) {
		fixtureDir = filepath.Join(agentDir, fixture)
	}
	if _, err := os.Stat(filepath.Join(fixtureDir, resources.WorkspaceConfigurationName)); err != nil {
		return nil, "", fmt.Errorf("attach-existing-source conformance fixture %q must contain %s: %w", fixture, resources.WorkspaceConfigurationName, err)
	}
	if err := assertFixtureTargetsAgent(fixtureDir, fixture, manifest); err != nil {
		return nil, "", err
	}
	executable, err := os.Executable()
	if err != nil {
		return nil, "", fmt.Errorf("resolve Codefly executable: %w", err)
	}
	workspaceDir := filepath.Join(temporary, "agent-conformance")
	if err := copyAgentCIDirectory(fixtureDir, workspaceDir); err != nil {
		return nil, "", fmt.Errorf("provision attach-existing-source fixture: %w", err)
	}
	// The gate owns .codefly/ci; discard any copy the fixture happened to ship so
	// the run starts from a clean report directory.
	if err := os.RemoveAll(filepath.Join(workspaceDir, ".codefly")); err != nil {
		return nil, "", fmt.Errorf("reset attach-existing-source fixture state: %w", err)
	}
	if err := installFixtureDependencies(ctx, executable, workspaceDir, agentHome, manifest); err != nil {
		return nil, "", err
	}
	return runWorkspaceGate(ctx, executable, workspaceDir, agentConformanceEnvironment(agentHome))
}

// assertFixtureTargetsAgent fails closed when no fixture service exercises the
// agent under test at a version the local build can resolve. Conformance runs
// under CODEFLY_AGENT_SOURCE=local, where "latest" resolves to the just-built
// binary and a pin only resolves when it equals the version under test; any
// other pin would silently exercise nothing, so we reject it up front with a
// targeted message instead of a generic downstream "agent not found".
func assertFixtureTargetsAgent(fixtureDir, fixture string, manifest *agentYAML) error {
	root, err := os.OpenRoot(fixtureDir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	referenced := false
	err = fs.WalkDir(root.FS(), ".", func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.IsDir() || entry.Name() != resources.ServiceConfigurationName {
			return nil
		}
		payload, readErr := root.ReadFile(path)
		if readErr != nil {
			return readErr
		}
		var declaration struct {
			Agent struct {
				Name      string `yaml:"name"`
				Version   string `yaml:"version"`
				Publisher string `yaml:"publisher"`
			} `yaml:"agent"`
		}
		if parseErr := yaml.Unmarshal(payload, &declaration); parseErr != nil {
			return fmt.Errorf("parse fixture service %s: %w", filepath.Join(fixtureDir, path), parseErr)
		}
		agent := declaration.Agent
		if agent.Publisher != manifest.Publisher || agent.Name != manifest.Name {
			return nil
		}
		referenced = true
		if agent.Version != latestAgentVersion && agent.Version != manifest.Version {
			return fmt.Errorf("attach-existing-source fixture %q pins agent %s/%s at version %q; use \"latest\" or %q so the locally built agent under test is exercised", fixture, manifest.Publisher, manifest.Name, agent.Version, manifest.Version)
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !referenced {
		return fmt.Errorf("attach-existing-source fixture %q must declare a service using agent %s/%s", fixture, manifest.Publisher, manifest.Name)
	}
	return nil
}

func runWorkspaceGate(ctx context.Context, executable, workspaceDir string, environment []string) ([]byte, string, error) {
	baseline, err := prepareConformanceBaseline(ctx, workspaceDir)
	if err != nil {
		return nil, "", err
	}
	arguments := append(agentConformanceGateArguments(), "--base", baseline, "--head", "HEAD")
	command := exec.CommandContext(ctx, executable, arguments...)
	command.Dir = workspaceDir
	command.Env = environment
	output, err := command.CombinedOutput()
	conformanceDir := filepath.Join(workspaceDir, ".codefly", "ci")
	report := readGeneratedWorkspaceReport(workspaceDir)
	if len(report) == 0 {
		if candidate := bytes.TrimSpace(output); json.Valid(candidate) {
			report = append([]byte(nil), candidate...)
		}
	}
	if err != nil {
		return report, conformanceDir, fmt.Errorf("run workspace gate: %w\n%s", err, boundedAgentCIOutput(output))
	}
	return report, conformanceDir, nil
}

// A fresh conformance workspace has no upstream history. Record its entire
// initial source as additions to an empty commit so the ordinary integrity gate
// can prove newly introduced ownership, including a fixture's base manifest.
// This runs only inside the disposable generated/copied workspace.
func prepareConformanceBaseline(ctx context.Context, workspaceDir string) (string, error) {
	if _, err := os.Lstat(filepath.Join(workspaceDir, ".git")); !os.IsNotExist(err) {
		return "", fmt.Errorf("conformance workspace must have no existing Git metadata")
	}
	environment := make([]string, 0, len(os.Environ()))
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			environment = append(environment, entry)
		}
	}
	environment = append(environment, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL="+os.DevNull)
	run := func(arguments ...string) ([]byte, error) {
		args := append([]string{"-c", "user.name=Codefly conformance", "-c", "user.email=conformance@codefly.dev", "-c", "commit.gpgsign=false", "-c", "core.hooksPath=" + os.DevNull}, arguments...)
		command := exec.CommandContext(ctx, "git", args...)
		command.Dir, command.Env = workspaceDir, environment
		output, err := command.CombinedOutput()
		if err != nil {
			return nil, fmt.Errorf("prepare conformance integrity baseline: %w\n%s", err, boundedAgentCIOutput(output))
		}
		return output, nil
	}
	if _, err := run("init", "--template="); err != nil {
		return "", err
	}
	if _, err := run("commit", "--allow-empty", "-m", "Empty conformance baseline"); err != nil {
		return "", err
	}
	baseline, err := run("rev-parse", "HEAD")
	if err != nil {
		return "", err
	}
	for _, args := range [][]string{{"add", "--all"}, {"commit", "-m", "Conformance source under test"}} {
		if _, err := run(args...); err != nil {
			return "", err
		}
	}
	return strings.TrimSpace(string(baseline)), nil
}

func agentConformanceGateArguments() []string {
	return []string{
		withoutTimestamps,
		"--local-agents",
		"ci", "run",
		"--all",
		"--format", formatJSON,
		"--output", ".codefly/ci",
		// Every agent's conformance workspace has the identical
		// agent-conformance/app/subject identity, so the deterministic port
		// hash lands on the same host port for every agent. One leaked process
		// from a prior run would then block every agent that follows. Ephemeral
		// ports isolate each run's port space so a leak cannot cross runs.
		"--temporary-ports",
		// The workspace and all of its runtime state belong to this gate.
		// Fresh names isolate concurrent runs; Destroy releases containers
		// whose ordinary Stop deliberately retains development state.
		"--disposable",
		// The preceding agent audit is the release's vulnerability policy gate
		// and fails on actionable HIGH/CRITICAL findings. Conformance still
		// records audit evidence, but must not reinterpret unpatched upstream
		// findings as a second, stricter release failure.
		"--fail-on-vuln=false",
	}
}

func readGeneratedWorkspaceReport(workspaceDir string) []byte {
	payload, _ := os.ReadFile(filepath.Join(workspaceDir, ".codefly", "ci", "report.json"))
	return payload
}

func persistAgentCIArtifacts(options agentCIOptions, state *agentCIState) error {
	if err := os.MkdirAll(options.output, 0o755); err != nil {
		return err
	}
	// The child writes its report atomically as it exits. Recover it from the
	// persisted conformance directory if the immediate post-command read raced
	// that final rename, so the outer report remains self-contained.
	if len(state.workspaceRaw) == 0 && state.conformance != "" {
		payload, err := os.ReadFile(filepath.Join(state.conformance, agentCIReportFilename))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		if json.Valid(payload) {
			state.workspaceRaw = payload
		}
	}
	if state.build != nil {
		releaseArtifacts := []struct {
			source string
			target string
			kind   string
		}{
			{source: state.build.nativePath, target: runtime.GOOS + "/" + runtime.GOARCH, kind: "agent-binary"},
			{source: state.build.containerPath, target: containerPlatform, kind: "agent-binary"},
			{source: state.build.nativePath + ".cdx.json", target: runtime.GOOS + "/" + runtime.GOARCH, kind: "cyclonedx-sbom"},
			{source: state.build.containerPath + ".cdx.json", target: containerPlatform, kind: "cyclonedx-sbom"},
		}
		// On a linux/amd64 host the native and container builds share a
		// target, so both would map to the same release path; publish the
		// first and skip the duplicate instead of silently overwriting it.
		persisted := make(map[string]bool)
		for _, artifact := range releaseArtifacts {
			if artifact.source == "" || artifact.source == ".cdx.json" {
				continue
			}
			if _, err := os.Stat(artifact.source); err != nil {
				if os.IsNotExist(err) {
					continue
				}
				return err
			}
			platformDirectory := strings.ReplaceAll(artifact.target, "/", "-")
			relative := filepath.Join("artifacts", platformDirectory, filepath.Base(artifact.source))
			if persisted[relative] {
				continue
			}
			persisted[relative] = true
			destination := filepath.Join(options.output, relative)
			if err := copyAgentCIFile(artifact.source, destination); err != nil {
				return err
			}
			digest, err := fileSHA256(destination)
			if err != nil {
				return err
			}
			state.report.Artifacts = append(state.report.Artifacts, &civ1.AgentCIArtifact{
				Kind:   artifact.kind,
				Path:   filepath.ToSlash(relative),
				Sha256: "sha256:" + digest,
				Target: artifact.target,
			})
		}
	}
	if state.conformance != "" {
		if err := copyAgentCIDirectory(state.conformance, filepath.Join(options.output, "workspace")); err != nil {
			return err
		}
	}
	return nil
}

// Preserve the exact selection, including an older installed version. Discovery's
// latest-per-name inventory cannot represent an explicitly selected predecessor.
func seedAgentCISourcePackager(sourceHome, agentHome string, agent *resources.Agent) error {
	registration, err := resources.AgentKindRegistrationFor(agent.Kind)
	if err != nil {
		return err
	}
	for _, component := range []string{agent.Publisher, agent.Name, agent.Version} {
		if !filepath.IsLocal(component) || component == "." || strings.ContainsAny(component, "/\\") {
			return fmt.Errorf("source agent identity must contain single path components")
		}
	}
	relative := filepath.Join("agents", registration.InstallSubdirectory, agent.Publisher, agent.Name+"__"+agent.Version)
	source := filepath.Join(sourceHome, relative)
	if _, err := os.Stat(source); os.IsNotExist(err) {
		// An explicit remote selection is acquired by the ordinary loader into
		// the private home during validation, never into the user's installation.
		return nil
	} else if err != nil {
		return err
	}
	if err := copyAgentCIFile(source, filepath.Join(agentHome, relative)); err != nil {
		return fmt.Errorf("seed isolated source agent %s: %w", agent, err)
	}
	return nil
}

func copyAgentCIDirectory(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return os.MkdirAll(filepath.Join(destination, relative), 0o755)
		}
		return copyAgentCIFile(path, filepath.Join(destination, relative))
	})
}

func copyAgentCIFile(source, destination string) error {
	payload, err := os.ReadFile(source)
	if err != nil {
		return err
	}
	mode := os.FileMode(0o644)
	if info, err := os.Stat(source); err == nil && info.Mode()&0o111 != 0 {
		mode = 0o755
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	return atomicWrite(destination, payload, mode)
}

func boundedAgentCIOutput(output []byte) string {
	const maximum = 6000
	text := strings.TrimSpace(string(output))
	if len(text) <= maximum {
		return text
	}
	const marker = "\n… output truncated …\n"
	end := maximum / 4
	start := maximum - end - len(marker)
	return text[:start] + marker + text[len(text)-end:]
}
