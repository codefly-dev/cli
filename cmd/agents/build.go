package agents

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/codefly-dev/core/localsource"

	"github.com/blang/semver"
	"github.com/codefly-dev/cli/cmd/common"
	"github.com/codefly-dev/cli/pkg/cli"
	"github.com/codefly-dev/cli/pkg/monorepo"
	"github.com/codefly-dev/cli/pkg/sourceworkspace"
	"github.com/codefly-dev/core/agents/manager"
	builderv1 "github.com/codefly-dev/core/generated/go/codefly/services/builder/v1"
	"github.com/codefly-dev/core/resources"
	"github.com/spf13/cobra"
	"golang.org/x/sync/errgroup"
	"gopkg.in/yaml.v3"
)

type agentYAML struct {
	Publisher string       `yaml:"publisher"`
	Kind      string       `yaml:"kind"`
	Name      string       `yaml:"name"`
	Version   string       `yaml:"version"`
	Source    *agentSource `yaml:"source,omitempty"`

	// Quarantine marks an agent as NOT ready for the new-style architecture.
	// `agent build --all` (and `self build --with-agents`) SKIP quarantined
	// agents so a bulk rebuild only touches agents that have been migrated —
	// you don't ship half-converted plugins. An explicit single build
	// (`agent build --dir X`) still builds it, with a warning, so you can
	// iterate on the fix. QuarantineReason is shown in the skip/warn line.
	Quarantine       bool   `yaml:"quarantine"`
	QuarantineReason string `yaml:"quarantine_reason"`

	// Conformance selects how `codefly agent ci` exercises the agent's
	// Code/Runtime/Tooling lifecycle. Absent means generated-service (the
	// default): CI scaffolds a fresh service through Builder.Create. Attach-only
	// generic agents whose Builder.Create declines to invent a project template
	// declare attach-existing-source and point at a fixture workspace instead.
	Conformance *agentConformance `yaml:"conformance,omitempty"`
}

// agentSource selects the exact source root and plugin used to qualify an
// agent release when the repository root is not itself one language project.
type agentSource struct {
	Directory string   `yaml:"directory"`
	Agent     string   `yaml:"agent"`
	Bootstrap []string `yaml:"bootstrap,omitempty"`
}

type agentConformance struct {
	Mode    string `yaml:"mode"`
	Fixture string `yaml:"fixture"`
	Handler string `yaml:"handler,omitempty"`
}

// BuildCmd builds an agent binary from source and installs it locally.
var BuildCmd = &cobra.Command{
	Use:   "build",
	Short: "Compile an agent from source and install it for local use",
	Long: `Build compiles the agent in the current (or specified) directory and
installs the binary to ~/.codefly/agents/ so it can be loaded by the
Gateway daemon.

The directory must contain an agent.codefly.yaml with publisher, kind,
name, and version fields.

When run inside the codefly.dev monorepo, local replace directives for
wool and core are added automatically so go mod tidy succeeds without
requiring published module versions.

Use --all from the agents/services/ directory (or any parent containing
agent directories) to build every agent that has an agent.codefly.yaml.

Examples:
  cd agents/services/go-generic && codefly agent build
  codefly agent build --dir ./agents/services/go-generic
  cd agents/services && codefly agent build --all`,
	Args: cobra.NoArgs,
	RunE: func(cmd *cobra.Command, _ []string) error {
		ctx, done := common.NewContext()
		defer done()
		ctx, stop := common.SignalContext(ctx)
		defer stop()

		all, err := cmd.Flags().GetBool("all")
		if err != nil {
			return fmt.Errorf("cannot read --all: %w", err)
		}
		dir, err := cmd.Flags().GetString("dir")
		if err != nil {
			return fmt.Errorf("cannot read --dir: %w", err)
		}
		skipAudit, err := cmd.Flags().GetBool("skip-audit")
		if err != nil {
			return fmt.Errorf("cannot read --skip-audit: %w", err)
		}
		failOnVuln, err := cmd.Flags().GetBool("fail-on-vuln")
		if err != nil {
			return fmt.Errorf("cannot read --fail-on-vuln: %w", err)
		}
		jobs, err := cmd.Flags().GetInt("jobs")
		if err != nil {
			return fmt.Errorf("cannot read --jobs: %w", err)
		}
		nativeOnly, err := cmd.Flags().GetBool("native-only")
		if err != nil {
			return fmt.Errorf("cannot read --native-only: %w", err)
		}
		opts := buildOptions{skipAudit: skipAudit, failOnVuln: failOnVuln, jobs: jobs, nativeOnly: nativeOnly}

		if all {
			if dir == "" {
				dir, err = os.Getwd()
				if err != nil {
					return fmt.Errorf("cannot get working directory: %w", err)
				}
			}
			absDir, absDirErr := filepath.Abs(dir)
			if absDirErr != nil {
				return fmt.Errorf("cannot resolve directory: %w", absDirErr)
			}
			if err = buildAllAgents(ctx, absDir, opts); err != nil {
				return fmt.Errorf("build --all failed: %w", err)
			}
			return nil
		}

		if dir == "" {
			dir, err = os.Getwd()
			if err != nil {
				return fmt.Errorf("cannot get working directory: %w", err)
			}
		}

		absDir, err := filepath.Abs(dir)
		if err != nil {
			return fmt.Errorf("cannot resolve directory: %w", err)
		}

		if err := buildAgent(ctx, absDir, opts); err != nil {
			return fmt.Errorf("build failed: %w", err)
		}
		return nil
	},
}

type buildOptions struct {
	skipAudit  bool
	failOnVuln bool
	// jobs caps how many agents `--all` builds concurrently. <= 0 means
	// runtime.NumCPU(). Ignored for a single-agent build.
	jobs int
	// nativeOnly skips the Linux/amd64 container cross-build, producing only
	// the host-platform binary. The container binary is only needed for
	// Docker-mode runs, so local mac/native dev doesn't require it.
	nativeOnly bool
}

// BuildOptions is the exported form of buildOptions for callers in other
// packages (e.g. `codefly self build --with-agents`).
type BuildOptions struct {
	SkipAudit  bool
	FailOnVuln bool
	Jobs       int
	NativeOnly bool
}

// BuildAllAgents builds every agent under root.
func BuildAllAgents(ctx context.Context, root string, opts BuildOptions) error {
	return buildAllAgents(ctx, root, buildOptions{skipAudit: opts.SkipAudit, failOnVuln: opts.FailOnVuln, jobs: opts.Jobs, nativeOnly: opts.NativeOnly})
}

func BuildAgents(ctx context.Context, root string, dirs []string, opts BuildOptions) error {
	if len(dirs) == 0 {
		return nil
	}
	dirs = append([]string(nil), dirs...)
	sort.Strings(dirs)
	return buildAgents(ctx, root, dirs, buildOptions{skipAudit: opts.SkipAudit, failOnVuln: opts.FailOnVuln, jobs: opts.Jobs, nativeOnly: opts.NativeOnly})
}

func init() {
	BuildCmd.Flags().String("dir", "", "Agent source directory (default: current directory)")
	BuildCmd.Flags().Bool("all", false, "Build all agents found in the current directory tree")
	BuildCmd.Flags().Bool("skip-audit", false, "Explicitly skip the post-build vulnerability audit")
	BuildCmd.Flags().Bool("fail-on-vuln", false, "Fail the build if any HIGH/CRITICAL vulnerability is found")
	BuildCmd.Flags().IntP("jobs", "j", 0, "Max agents to build in parallel with --all (default: number of CPUs)")
	BuildCmd.Flags().Bool("native-only", false, "Build only the host-platform binary; skip the Linux/amd64 container cross-build (local dev fast path)")
}

// quarantinedAgent records an agent skipped by a bulk build because its
// manifest sets quarantine: true.
type quarantinedAgent struct {
	name   string
	reason string
}

// buildAllAgents discovers all directories containing agent.codefly.yaml
// under root and builds each one — SKIPPING agents whose manifest marks them
// quarantine: true (not yet migrated to the new style). Quarantined agents are
// reported so a bulk rebuild is honest about what it did and didn't touch.
func buildAllAgents(ctx context.Context, root string, opts buildOptions) error {
	entries, err := os.ReadDir(root)
	if err != nil {
		return fmt.Errorf("read directory %s: %w", root, err)
	}
	dirs := make([]string, 0, len(entries))
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		dirs = append(dirs, filepath.Join(root, e.Name()))
	}
	return buildAgents(ctx, root, dirs, opts)
}

// discoverBuildableAgents reads each directory's manifest and sorts the
// agents into buildable and quarantined; a directory without a manifest is
// not an agent, and an unreadable manifest is a discovery failure.
func discoverBuildableAgents(dirs []string) (agents []buildableAgent, quarantined []quarantinedAgent, discoveryFailures []error) {
	for _, dir := range dirs {
		name := filepath.Base(dir)
		yamlPath := filepath.Join(dir, "agent.codefly.yaml")
		data, rerr := os.ReadFile(yamlPath)
		if rerr != nil {
			if !os.IsNotExist(rerr) {
				discoveryFailures = append(discoveryFailures, fmt.Errorf("read %s: %w", yamlPath, rerr))
			}
			continue // not an agent directory
		}
		var ag agentYAML
		if uerr := yaml.Unmarshal(data, &ag); uerr != nil {
			// A malformed manifest must NOT silently fall through to the
			// buildable list — that could build an agent meant to be
			// quarantined (whose quarantine flag we just failed to read). Skip
			// it loudly so a broken manifest is visible, not built.
			cli.Info("  ⚠ skipping %s — unreadable agent.codefly.yaml: %v", name, uerr)
			discoveryFailures = append(discoveryFailures, fmt.Errorf("parse %s: %w", yamlPath, uerr))
			continue
		}
		if ag.Quarantine {
			quarantined = append(quarantined, quarantinedAgent{name: name, reason: ag.QuarantineReason})
			continue
		}
		agents = append(agents, buildableAgent{dir: dir, manifest: ag})
	}
	return agents, quarantined, discoveryFailures
}

// reportQuarantined names the agents a bulk build skips.
func reportQuarantined(quarantined []quarantinedAgent) {
	if len(quarantined) == 0 {
		return
	}
	cli.Header(2, "Skipping %d quarantined agent(s) (not migrated to the new style):", len(quarantined))
	for _, q := range quarantined {
		if q.reason != "" {
			cli.Info("  - %s — %s", q.name, q.reason)
		} else {
			cli.Info("  - %s", q.name)
		}
	}
	cli.Info("  (build one explicitly with `codefly agent build --dir <path>` to work on it)")
}

// summarizeAgentBuilds prints the build summary and returns the labels of
// the builds that failed.
func summarizeAgentBuilds(results []*agentBuildResult, elapsed time.Duration) []string {
	var failed []string
	var seq time.Duration
	built := 0
	for _, res := range results {
		if res.err != nil {
			failed = append(failed, res.label)
			continue
		}
		built++
		seq += res.native + res.linux
	}

	cli.Header(1, "Build summary")
	for _, res := range results {
		if res.err != nil {
			cli.Error("  ✗ %s — %v", res.label, res.err)
		}
	}
	speedup := ""
	if elapsed > 0 && seq > elapsed {
		speedup = fmt.Sprintf(", ~%.1f× faster than sequential (%s)",
			float64(seq)/float64(elapsed), seq.Round(100*time.Millisecond))
	}
	cli.Info("  %d built, %d failed in %s%s", built, len(failed), elapsed.Round(100*time.Millisecond), speedup)
	return failed
}

type buildableAgent struct {
	dir      string
	manifest agentYAML
}

// A source packager selected in the same build must be installed before
// consumers attempt to load its executable. External packagers are loaded
// through normal agent resolution.
type agentBuildStep struct{ index, packager int }

func agentBuildWaves(ctx context.Context, agents []buildableAgent) ([][]agentBuildStep, error) {
	selection, err := localsource.FromEnv(ctx)
	if err != nil {
		return nil, err
	}
	if selection != nil {
		ctx = localsource.WithSelection(ctx, selection)
	}
	providers := make(map[string]int)
	inputs := make([]string, len(agents))
	for i, candidate := range agents {
		dir, manifest := candidate.dir, candidate.manifest
		if manifest.Kind == string(resources.ServiceAgent) {
			id := manifest.Publisher + "/" + manifest.Name + ":" + manifest.Version
			if previous, exists := providers[id]; exists {
				return nil, fmt.Errorf("duplicate service agent %s in %s and %s", id, agents[previous].dir, dir)
			}
			providers[id] = i
		}
		if manifest.Source != nil && !isSelfHostedSourcePackager(&manifest) {
			source, err := resources.ParseAgent(ctx, resources.ServiceAgent, strings.TrimSpace(manifest.Source.Agent))
			if err != nil {
				return nil, fmt.Errorf("parse source packager for %s: %w", dir, err)
			}
			if selection != nil {
				if _, err := manager.ResolveLatest(ctx, source); err != nil {
					return nil, fmt.Errorf("resolve source packager for %s: %w", dir, err)
				}
			}
			inputs[i] = source.Publisher + "/" + source.Name + ":" + source.Version
		}
	}
	var waves [][]agentBuildStep
	done := make(map[int]bool)
	for len(done) < len(agents) {
		var wave []agentBuildStep
		for i, input := range inputs {
			provider, selected := providers[input]
			if !selected {
				provider = -1
			}
			if !done[i] && (provider < 0 || done[provider]) {
				wave = append(wave, agentBuildStep{i, provider})
			}
		}
		if len(wave) == 0 {
			var cycle []string
			for i, agent := range agents {
				if !done[i] {
					cycle = append(cycle, agent.dir)
				}
			}
			return nil, fmt.Errorf("source packager dependency cycle prevents builds in %s", strings.Join(cycle, ", "))
		}
		for _, step := range wave {
			done[step.index] = true
		}
		waves = append(waves, wave)
	}
	return waves, nil
}

func buildAgents(ctx context.Context, root string, dirs []string, opts buildOptions) error {
	agents, quarantined, discoveryFailures := discoverBuildableAgents(dirs)
	reportQuarantined(quarantined)

	if len(agents) == 0 {
		if len(quarantined) > 0 {
			return errors.Join(append(discoveryFailures, fmt.Errorf("no buildable agents under %s — all %d are quarantined", root, len(quarantined)))...)
		}
		return errors.Join(append(discoveryFailures, fmt.Errorf("no agent directories found under %s", root))...)
	}

	cli.Header(1, "Building %d agents", len(agents))

	// Run-wide boilerplate, hoisted out of the per-agent path so it prints once
	// instead of once per agent.
	if monoRoot := findMonorepoRoot(root); monoRoot != "" {
		cli.Info("Monorepo detected at %s", monoRoot)
	}

	jobs := opts.jobs
	if jobs <= 0 {
		jobs = runtime.NumCPU()
	}
	if jobs > len(agents) {
		jobs = len(agents)
	}
	if jobs > 1 {
		cli.Info("Building up to %d agents in parallel", jobs)
	}

	// Each build is dispatched to the source plugin. The plugin owns its
	// language toolchain and Codefly schedules independent resources in parallel.
	results := make([]*agentBuildResult, len(agents))
	var completed atomic.Int64

	waves, err := agentBuildWaves(ctx, agents)
	if err != nil {
		return err
	}
	started := time.Now()
	for _, wave := range waves {
		g, groupCtx := errgroup.WithContext(ctx)
		g.SetLimit(jobs)
		for _, step := range wave {
			i := step.index
			if step.packager >= 0 && results[step.packager].err != nil {
				results[i] = &agentBuildResult{label: filepath.Base(agents[i].dir), dir: agents[i].dir, err: fmt.Errorf("source packager %s failed to build", agents[step.packager].dir)}
				continue
			}
			if err := groupCtx.Err(); err != nil {
				results[i] = &agentBuildResult{label: filepath.Base(agents[i].dir), dir: agents[i].dir, err: err}
				continue
			}
			g.Go(func() error {
				log := &agentLogger{}
				res := compileAgent(groupCtx, agents[i].dir, log, opts.nativeOnly, false, nil)
				results[i] = res
				n := completed.Add(1)
				if res.err != nil {
					cli.Error("[%d/%d] %s ✗ %v", n, len(agents), res.label, res.err)
					log.flush() // surface the buffered build output so failures are debuggable
				} else {
					cli.Info("[%d/%d] %s", n, len(agents), res.summary())
				}
				return nil
			})
		}
		_ = g.Wait()
	}
	elapsed := time.Since(started)

	// Audits stay serialized after plugin-owned packaging. Builder.Package has
	// already emitted and installed release-bound CycloneDX evidence;
	// --skip-audit waives only the vulnerability gate.
	for _, res := range results {
		if res.err != nil {
			continue
		}
		if !opts.skipAudit {
			if err := runAudit(ctx, res.dir, &res.ag, opts.failOnVuln); err != nil {
				res.err = err
			}
		}
	}

	failed := summarizeAgentBuilds(results, elapsed)
	if len(failed) > 0 {
		discoveryFailures = append(discoveryFailures, fmt.Errorf("%d agent(s) failed to build: %s", len(failed), strings.Join(failed, ", ")))
	}
	if len(discoveryFailures) > 0 {
		return errors.Join(discoveryFailures...)
	}

	if len(quarantined) > 0 {
		cli.Header(1, "%d agents built successfully (%d quarantined, skipped)", len(agents), len(quarantined))
	} else {
		cli.Header(1, "All %d agents built successfully", len(agents))
	}
	return nil
}

// findMonorepoRoot walks up from dir looking for the codefly.dev monorepo
// root, identified by a core/ subdir that is the codefly core module. (The
// standalone top-level wool/ module was removed — core/wool is now a package
// inside core — so requiring a wool/ dir here, as the old code did, made this
// ALWAYS return "" and silently disabled local-core replace detection.)
func findMonorepoRoot(dir string) string {
	return monorepo.FindRoot(dir)
}

// agentLogger collects one agent's build narration. In direct mode (a single
// `agent build`) lines and command output stream straight to the terminal as
// before. In buffered mode (the parallel `--all` path) they are held so each
// agent's output can be flushed as one uninterrupted block on failure, instead
// of interleaving into mush with sibling builds.
type agentLogger struct {
	direct bool

	mu    sync.Mutex
	lines []string
}

func (l *agentLogger) Info(format string, args ...any) {
	if l.direct {
		cli.Info(format, args...)
		return
	}
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *agentLogger) Header(level int, format string, args ...any) {
	if l.direct {
		cli.Header(level, format, args...)
		return
	}
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(format, args...))
	l.mu.Unlock()
}

func (l *agentLogger) flush() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		cli.Info("%s", line)
	}
}

// agentBuildResult is the outcome of compiling one agent.
type agentBuildResult struct {
	label             string // source dir base name, used before the manifest is parsed
	dir               string
	ag                agentYAML
	native            time.Duration
	linux             time.Duration
	linuxFailed       bool
	linuxSkipped      bool
	nativeArtifact    string
	containerArtifact string
	nativePath        string
	containerPath     string
	err               error
}

// summary is the one-line success digest, e.g. "go:0.0.7 ✓ darwin 8.7s · linux 3.6s".
func (r *agentBuildResult) summary() string {
	linux := r.linux.String()
	switch {
	case r.linuxSkipped:
		linux = "skipped"
	case r.linuxFailed:
		linux = "✗"
	}
	return fmt.Sprintf("%s:%s ✓ %s %s · linux %s", r.ag.Name, r.ag.Version, runtime.GOOS, r.native, linux)
}

func buildAgent(ctx context.Context, dir string, opts buildOptions) error {
	res := compileAgent(ctx, dir, &agentLogger{direct: true}, opts.nativeOnly, false, nil)
	if res.err != nil {
		return res.err
	}
	if !opts.skipAudit {
		return runAudit(ctx, dir, &res.ag, opts.failOnVuln)
	}
	return nil
}

// moduleGraphLine is the one line an agent build says about the module graph
// it builds: the go.work that governs the checkout, or the pins of go.mod. A
// pinned build under a go.work that does not `use` the agent names that file,
// since it is the build a developer who linked a local core did not ask for.
func moduleGraphLine(prepared *sourceworkspace.Prepared, dir string, standalone bool) string {
	switch {
	case standalone && prepared.GoWorkSource != "":
		return fmt.Sprintf("module graph: pinned (go.mod) — standalone build, %s is not applied", prepared.GoWorkSource)
	case prepared.GoWorkSource != "":
		return "module graph: go.work " + prepared.GoWorkSource
	case prepared.GoWorkUnused != "" && !standalone:
		return fmt.Sprintf("module graph: pinned (go.mod) — %s is NOT applied: it does not `use` %s; `codefly agent deps --link` adds it", prepared.GoWorkUnused, dir)
	}
	return "module graph: pinned (go.mod)"
}

const goWorkOff = "off"

// compileAgent asks the selected source plugin to package native and Linux
// artifacts. It never selects a language command and never runs audit; callers
// apply release policy to the separate Builder.Audit response. The returned
// result always carries the outcome. When nativeOnly is set the container
// target is omitted. standaloneModuleGraph is reserved for CI/release proof;
// local builds bind the exact go.work detected for the source checkout.
func compileAgent(ctx context.Context, dir string, log *agentLogger, nativeOnly, standaloneModuleGraph bool, source *agentSourceInvocation) *agentBuildResult {
	res := &agentBuildResult{label: filepath.Base(dir), dir: dir}
	if err := ctx.Err(); err != nil {
		res.err = err
		return res
	}

	yamlPath := filepath.Join(dir, "agent.codefly.yaml")
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		res.err = fmt.Errorf("read agent.codefly.yaml in %s: %w (is this an agent directory?)", dir, err)
		return res
	}

	var ag agentYAML
	if err = yaml.Unmarshal(data, &ag); err != nil {
		res.err = fmt.Errorf("parse agent.codefly.yaml: %w", err)
		return res
	}
	if ag.Name == "" || ag.Version == "" || ag.Publisher == "" {
		res.err = fmt.Errorf("agent.codefly.yaml must have publisher, name, and version")
		return res
	}
	res.ag = ag
	// A quarantined agent is excluded from bulk builds; an explicit single
	// build still proceeds (that's how you fix it) but says so loudly.
	if ag.Quarantine {
		if ag.QuarantineReason != "" {
			log.Info("⚠ %s is QUARANTINED (%s) — building anyway because you asked for it explicitly", ag.Name, ag.QuarantineReason)
		} else {
			log.Info("⚠ %s is QUARANTINED — building anyway because you asked for it explicitly", ag.Name)
		}
	}

	if standaloneModuleGraph {
		selection, selectionErr := localsource.FromEnv(ctx)
		if selectionErr != nil {
			res.err = selectionErr
			return res
		}
		if selection != nil {
			res.err = fmt.Errorf("standalone release qualification requires disabling local source selection")
			return res
		}
	}
	buildAgent := ag.identity()
	inputs, err := manager.LocalBuildInputs(ctx, buildAgent, dir)
	if err != nil {
		res.err = err
		return res
	}
	nativePath, containerPath, err := agentBuildPaths(ctx, &ag)
	if err != nil {
		res.err = err
		return res
	}
	binaryName := fmt.Sprintf("%s__%s", ag.Name, ag.Version)
	res.nativePath = nativePath
	if !nativeOnly {
		res.containerPath = containerPath
	} else {
		res.linuxSkipped = true
	}

	temporary, err := os.MkdirTemp("", "codefly-agent-package-*")
	if err != nil {
		res.err = err
		return res
	}
	defer os.RemoveAll(temporary)
	if source == nil {
		prepared, pluginHome, prepareErr := prepareAgentPackager(ctx, dir, &ag, temporary)
		if prepareErr != nil {
			res.err = prepareErr
			return res
		}
		defer prepared.Close()
		source = &agentSourceInvocation{prepared: prepared, home: pluginHome, bootstrapped: isSelfHostedSourcePackager(&ag)}
	}
	executable, err := os.Executable()
	if err != nil {
		res.err = fmt.Errorf("resolve Codefly executable: %w", err)
		return res
	}
	packageOutput := filepath.Join(temporary, "artifacts")
	arguments := []string{
		withoutTimestamps,
		"package", "service", "source",
		"--format", formatJSON,
		"--output-dir", packageOutput,
		"--name", binaryName,
		"--publisher", ag.Publisher,
		"--subject-name", ag.Name,
		"--subject-version", ag.Version,
		"--target", runtime.GOOS + "/" + runtime.GOARCH,
	}
	if !nativeOnly {
		arguments = append(arguments, "--target", containerPlatform)
	}
	started := time.Now()
	command := exec.CommandContext(ctx, executable, arguments...)
	command.Dir = source.prepared.Dir
	goWorkFile := source.prepared.GoWorkFile
	if standaloneModuleGraph {
		goWorkFile = goWorkOff
	}
	log.Info("  %s", moduleGraphLine(source.prepared, dir, standaloneModuleGraph))
	command.Env = agentBuildChildEnvironment(source.home, goWorkFile, append([]string{childCIEnv, childNoColorEnv}, source.childAgentSource()...)...)
	response := &builderv1.PackageResponse{}
	if err = runAgentSourceJSON(command, "Builder.Package", response); err != nil {
		res.err = err
		return res
	}
	if response.GetState().GetState() != builderv1.PackageStatus_SUCCESS {
		res.err = fmt.Errorf("Builder.Package failed: %s", response.GetState().GetMessage())
		return res
	}
	if err = installAgentPackageArtifacts(response.GetArtifacts(), res); err != nil {
		res.err = err
		return res
	}
	if err = manager.RecordLocalBuild(ctx, buildAgent, dir, res.nativePath, res.nativeArtifact, inputs); err != nil {
		res.err = err
		return res
	}
	if res.containerPath != "" {
		if err = manager.RecordLocalBuild(ctx, buildAgent, dir, res.containerPath, res.containerArtifact, inputs); err != nil {
			res.err = err
			return res
		}
	}
	elapsed := time.Since(started).Round(100 * time.Millisecond)
	res.native = elapsed
	if !nativeOnly {
		res.linux = elapsed
	}
	log.Info("Builder.Package emitted %d artifacts in %s", len(response.GetArtifacts()), elapsed)
	log.Info("Installed: %s", res.nativePath)
	if res.containerPath != "" {
		log.Info("Installed (container): %s", res.containerPath)
	}
	log.Header(1, "Agent %s:%s packaged successfully", ag.Name, ag.Version)
	return res
}

func (manifest *agentYAML) identity() *resources.Agent {
	kind := resources.AgentKind(manifest.Kind)
	if kind == "" {
		kind = resources.ServiceAgent
	}
	return &resources.Agent{Kind: kind, Publisher: manifest.Publisher, Name: manifest.Name, Version: manifest.Version}
}
func agentBuildPaths(ctx context.Context, manifest *agentYAML) (string, string, error) {
	agent := manifest.identity()
	native, err := agent.Path(ctx)
	if err != nil {
		return "", "", err
	}
	container, err := agent.PathUnderBase(ctx, filepath.Join(resources.CodeflyHomeDir(), "containers"))
	return native, container, err
}

// Self-hosting is an explicit declaration owned by the agent repository.
func isSelfHostedSourcePackager(manifest *agentYAML) bool {
	return manifest != nil && manifest.Source != nil && manifest.Source.Agent == "self"
}

func prepareAgentPackager(ctx context.Context, root string, manifest *agentYAML, temporary string) (*sourceworkspace.Prepared, string, error) {
	if !isSelfHostedSourcePackager(manifest) {
		prepared, err := prepareAgentSource(ctx, root, manifest)
		return prepared, resolveSourcePluginHome(), err
	}
	if len(manifest.Source.Bootstrap) == 0 {
		return nil, "", fmt.Errorf("self-hosted source agent must declare source.bootstrap")
	}
	for _, component := range []string{manifest.Publisher, manifest.Name} {
		if !filepath.IsLocal(component) || strings.ContainsAny(component, "/\\") || component == "." {
			return nil, "", fmt.Errorf("self-hosted source agent publisher and name must be single path components")
		}
	}
	if _, err := semver.Parse(manifest.Version); err != nil {
		return nil, "", fmt.Errorf("self-hosted source agent must declare its canonical artifact version: %w", err)
	}
	candidate := *manifest
	sourceSpec := *manifest.Source
	sourceSpec.Agent = fmt.Sprintf("%s/%s:%s", manifest.Publisher, manifest.Name, manifest.Version)
	candidate.Source = &sourceSpec
	source, agent, err := resolveAgentSource(ctx, root, &candidate)
	if err != nil {
		return nil, "", err
	}
	privateHome := filepath.Join(temporary, "source-packager")
	inputs, err := manager.LocalBuildInputs(ctx, agent, root)
	if err != nil {
		return nil, "", err
	}
	seed, err := agent.PathUnderBase(ctx, privateHome)
	if err != nil {
		return nil, "", err
	}

	if err = buildSourcePackager(ctx, source, seed, manifest.Source.Bootstrap); err != nil {
		return nil, "", fmt.Errorf("bootstrap candidate source packager %s: %w", candidate.Source.Agent, err)
	}
	if err = manager.RecordLocalBuild(ctx, agent, root, seed, seed, inputs); err != nil {
		return nil, "", err
	}
	prepared, err := sourceworkspace.PrepareWithAgent(ctx, source, agent)
	return prepared, privateHome, err
}

func prepareAgentSource(ctx context.Context, root string, manifest *agentYAML) (*sourceworkspace.Prepared, error) {
	dir, agent, err := resolveAgentSource(ctx, root, manifest)
	if err != nil {
		return nil, err
	}
	if agent == nil {
		return sourceworkspace.Prepare(ctx, dir)
	}
	return sourceworkspace.PrepareWithAgent(ctx, dir, agent)
}

func resolveAgentSource(ctx context.Context, root string, manifest *agentYAML) (string, *resources.Agent, error) {
	if manifest.Source == nil {
		return root, nil, nil
	}
	directory := strings.TrimSpace(manifest.Source.Directory)
	agentSpec := strings.TrimSpace(manifest.Source.Agent)
	if agentSpec == "self" {
		agentSpec = fmt.Sprintf("%s/%s:%s", manifest.Publisher, manifest.Name, manifest.Version)
	}
	if directory == "" || agentSpec == "" {
		return "", nil, fmt.Errorf("agent source requires directory and agent")
	}
	if filepath.IsAbs(directory) || filepath.Clean(directory) != filepath.FromSlash(directory) || strings.HasPrefix(filepath.ToSlash(directory), "../") {
		return "", nil, fmt.Errorf("agent source directory %q must stay inside the repository", directory)
	}
	root, err := filepath.Abs(root)
	if err != nil {
		return "", nil, fmt.Errorf("resolve agent repository: %w", err)
	}
	dir := filepath.Join(root, filepath.FromSlash(directory))
	info, err := os.Stat(dir)
	if err != nil {
		return "", nil, fmt.Errorf("inspect agent source directory %q: %w", directory, err)
	}
	if !info.IsDir() {
		return "", nil, fmt.Errorf("agent source directory %q is not a directory", directory)
	}
	physicalRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", nil, fmt.Errorf("resolve agent repository: %w", err)
	}
	physicalDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", nil, fmt.Errorf("resolve agent source directory %q: %w", directory, err)
	}
	relative, err := filepath.Rel(physicalRoot, physicalDir)
	if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
		return "", nil, fmt.Errorf("agent source directory %q resolves outside the repository", directory)
	}
	agent, err := resources.ParseAgent(ctx, resources.ServiceAgent, agentSpec)
	if err != nil {
		return "", nil, fmt.Errorf("invalid agent source agent: %w", err)
	}
	if agent.Version != latestAgentVersion {
		if _, err := semver.Parse(agent.Version); err != nil {
			return "", nil, fmt.Errorf("source agent version %q is not canonical: %w", agent.Version, err)
		}
	}
	// Go checks module membership against the working directory of the
	// bootstrap process. Use the same physical path for it and the go.work.
	return physicalDir, agent, nil
}

func buildSourcePackager(ctx context.Context, sourceDir, destination string, bootstrap []string) error {
	if len(bootstrap) == 0 || strings.TrimSpace(bootstrap[0]) == "" {
		return fmt.Errorf("source bootstrap command is required")
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return fmt.Errorf("create agent directory: %w", err)
	}
	temporary, err := os.CreateTemp(filepath.Dir(destination), ".codefly-source-bootstrap-*")
	if err != nil {
		return fmt.Errorf("create temporary executable: %w", err)
	}
	temporaryPath := temporary.Name()
	if err = temporary.Close(); err != nil {
		_ = os.Remove(temporaryPath)
		return fmt.Errorf("close temporary executable: %w", err)
	}
	defer os.Remove(temporaryPath)

	// #nosec G204 -- source.bootstrap explicitly authorizes a repository-owned build command.
	command := exec.CommandContext(ctx, bootstrap[0], bootstrap[1:]...)
	command.Dir = sourceDir
	goWork := goWorkOff
	selection, err := localsource.FromEnv(ctx)
	if err != nil {
		return err
	}
	if selection != nil {
		goWork, err = selection.GoWorkspace(ctx, sourceDir)
		if err != nil {
			return err
		}
	}
	command.Env = agentBuildChildEnvironment(resources.CodeflyHomeDir(), goWork,
		"CODEFLY_AGENT_OUTPUT="+temporaryPath,
		"CODEFLY_AGENT_OS="+runtime.GOOS, "CODEFLY_AGENT_ARCH="+runtime.GOARCH)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("native source bootstrap build: %w\n%s", err, boundedAgentCIOutput(output))
	}
	info, err := os.Lstat(temporaryPath)
	if err != nil {
		return fmt.Errorf("inspect bootstrap output: %w", err)
	}
	if !info.Mode().IsRegular() || info.Size() == 0 {
		return fmt.Errorf("source bootstrap must emit a nonempty regular executable at CODEFLY_AGENT_OUTPUT")
	}
	if err = os.Chmod(temporaryPath, 0o755); err != nil {
		return fmt.Errorf("mark bootstrap executable: %w", err)
	}
	file, err := os.Open(temporaryPath)
	if err != nil {
		return fmt.Errorf("open bootstrap executable: %w", err)
	}
	if err := file.Sync(); err != nil {
		_ = file.Close()
		return fmt.Errorf("sync bootstrap executable: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close bootstrap executable: %w", err)
	}
	if err := os.Rename(temporaryPath, destination); err != nil {
		return fmt.Errorf("install bootstrap executable: %w", err)
	}
	return nil
}

func resolveSourcePluginHome() string {
	return resources.CodeflyHomeDir()
}

func installAgentPackageArtifacts(artifacts []*builderv1.PackageArtifact, result *agentBuildResult) error {
	installedNative := false
	installedLinux := result.containerPath == ""
	for _, artifact := range artifacts {
		target := artifact.GetTarget().GetOs() + "/" + artifact.GetTarget().GetArchitecture()
		destinations := []string{}
		if target == runtime.GOOS+"/"+runtime.GOARCH {
			if artifact.GetKind() == builderv1.PackageArtifact_EXECUTABLE {
				destinations = append(destinations, result.nativePath)
				result.nativeArtifact = artifact.GetPath()
				installedNative = true
			} else if artifact.GetKind() == builderv1.PackageArtifact_SBOM {
				destinations = append(destinations, result.nativePath+".cdx.json")
			}
		}
		if result.containerPath != "" && target == containerPlatform {
			if artifact.GetKind() == builderv1.PackageArtifact_EXECUTABLE {
				destinations = append(destinations, result.containerPath)
				result.containerArtifact = artifact.GetPath()
				installedLinux = true
			} else if artifact.GetKind() == builderv1.PackageArtifact_SBOM {
				destinations = append(destinations, result.containerPath+".cdx.json")
			}
		}
		for _, destination := range destinations {
			if err := copyAgentCIFile(artifact.GetPath(), destination); err != nil {
				return fmt.Errorf("install package artifact %s: %w", destination, err)
			}
		}
	}
	if !installedNative {
		return fmt.Errorf("Builder.Package returned no executable for %s/%s", runtime.GOOS, runtime.GOARCH)
	}
	if !installedLinux {
		return fmt.Errorf("Builder.Package returned no executable for linux/amd64")
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", hash.Sum(nil)), nil
}

func atomicWrite(path string, data []byte, mode os.FileMode) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".codefly-sbom-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(mode); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpPath, path)
}

// runAudit invokes the source resource's ordinary Builder.Audit operation.
// The plugin owns scanner/toolchain execution; this caller only applies the
// agent-release suppression and gating policy to the typed response.
//
// Findings matching IDs in a workspace-root .govulncheck.yaml are filtered
// out and reported separately as "suppressed (reviewed)".
func runAudit(ctx context.Context, dir string, ag *agentYAML, failOnVuln bool) error {
	cli.Header(1, "Auditing %s:%s for vulnerabilities", ag.Name, ag.Version)
	res, err := runAgentSourceAudit(ctx, dir, ag)
	if err != nil {
		return fmt.Errorf("audit could not complete (use --skip-audit for an explicit waiver): %w", err)
	}
	return applyAgentAuditPolicy(dir, ag, res, failOnVuln)
}

func applyAgentAuditPolicy(dir string, ag *agentYAML, res *builderv1.AuditResponse, failOnVuln bool) error {
	if res == nil {
		return fmt.Errorf("Builder.Audit returned no response")
	}
	cli.Info("Tool: %s", res.Tool)

	suppressions := loadSuppressions(dir)

	// Partition findings: suppressed (workspace policy), actionable
	// (upstream has a patch), unpatched (upstream has no fix yet).
	// --fail-on-vuln only blocks on actionable.
	var actionable, unpatched, suppressed []*builderv1.AuditFinding
	for _, f := range res.Findings {
		if _, ok := suppressions[f.Id]; ok {
			suppressed = append(suppressed, f)
			continue
		}
		if f.FixedVersion == "" {
			unpatched = append(unpatched, f)
		} else {
			actionable = append(actionable, f)
		}
	}

	if len(actionable)+len(unpatched) == 0 {
		if len(suppressed) > 0 {
			cli.Info("No actionable vulnerabilities. %d suppressed by .govulncheck.yaml (reviewed).", len(suppressed))
		} else {
			cli.Info("No vulnerabilities found.")
		}
	} else {
		if len(actionable) > 0 {
			cli.Info("Vulnerabilities with available fixes: %d", len(actionable))
			for _, f := range actionable {
				cli.Info("  [%s] %s %s@%s → fixed in %s (%s)",
					severityLabel(f.Severity), f.Id, f.Package, f.CurrentVersion,
					f.FixedVersion, truncate(f.Summary, 80))
			}
		}
		if len(unpatched) > 0 {
			cli.Info("Unpatched upstream (tracked, no action available): %d", len(unpatched))
			for _, f := range unpatched {
				cli.Info("  [%s] %s %s@%s — no upstream fix yet (%s)",
					severityLabel(f.Severity), f.Id, f.Package, f.CurrentVersion,
					truncate(f.Summary, 80))
			}
		}
		if len(suppressed) > 0 {
			cli.Info("Suppressed (reviewed via .govulncheck.yaml): %d", len(suppressed))
		}
	}
	if len(res.Outdated) > 0 {
		cli.Info("Outdated packages: %d (run `codefly upgrade agent --dry-run` to preview)",
			len(res.Outdated))
	}

	if failOnVuln {
		// Only block on actionable findings — unpatched upstream vulns can't
		// be resolved by a rebuild, so failing the build on them just blocks
		// development without improving security.
		var blockers int
		for _, f := range actionable {
			if f.Severity == builderv1.AuditFinding_HIGH ||
				f.Severity == builderv1.AuditFinding_CRITICAL {
				blockers++
			}
		}
		if blockers > 0 {
			return fmt.Errorf("audit failed: %d high/critical vulnerability(ies) with available upstream fixes in %s:%s (use --skip-audit to bypass)",
				blockers, ag.Name, ag.Version)
		}
	}
	return nil
}

// runAgentSourceAudit adapts an agent repository into a normal Codefly source
// resource and asks its selected plugin to perform Builder.Audit. No language
// command or scanner is selected by the CLI.
func runAgentSourceAudit(ctx context.Context, dir string, manifest *agentYAML) (*builderv1.AuditResponse, error) {
	prepared, err := prepareAgentSource(ctx, dir, manifest)
	if err != nil {
		return nil, err
	}
	defer prepared.Close()
	return runPreparedAgentSourceAudit(ctx, prepared, resolveSourcePluginHome())
}

// agentSourceAuditCommand runs Builder.Audit on the source. additional carries
// the source selection's own environment, such as a bootstrapped packager's
// local resolution (agentSourceInvocation.childAgentSource).
func agentSourceAuditCommand(ctx context.Context, executable, directory, home string, additional ...string) *exec.Cmd {
	command := exec.CommandContext(ctx, executable,
		withoutTimestamps,
		"audit", "service", "source",
		"--json",
		"--outdated=true",
		"--fail-on-vuln=false",
	)
	command.Dir = directory
	command.Env = agentCIChildEnvironment(home, append([]string{childCIEnv, childNoColorEnv}, additional...)...)
	return command
}

func runPreparedAgentSourceAudit(ctx context.Context, prepared *sourceworkspace.Prepared, home string, additional ...string) (*builderv1.AuditResponse, error) {
	executable, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve Codefly executable: %w", err)
	}
	command := agentSourceAuditCommand(ctx, executable, prepared.Dir, home, additional...)
	response := &builderv1.AuditResponse{}
	if err := runAgentSourceJSON(command, "Builder.Audit", response); err != nil {
		return nil, err
	}
	if response.GetState() == nil {
		return nil, fmt.Errorf("Builder.Audit returned no status")
	}
	switch response.GetState().GetState() {
	case builderv1.AuditStatus_CLEAN, builderv1.AuditStatus_FINDINGS:
		return response, nil
	default:
		return nil, fmt.Errorf("Builder.Audit failed: %s", response.GetState().GetMessage())
	}
}

// loadSuppressions walks up from dir looking for a .govulncheck.yaml and
// returns the set of suppressed vuln IDs. Missing file or parse errors are
// silently ignored — suppressions are optional, not required.
func loadSuppressions(dir string) map[string]struct{} {
	cur := dir
	for {
		p := filepath.Join(cur, ".govulncheck.yaml")
		data, err := os.ReadFile(p)
		if err == nil {
			var doc struct {
				Suppressions []struct {
					ID string `yaml:"id"`
				} `yaml:"suppressions"`
			}
			if yaml.Unmarshal(data, &doc) == nil {
				m := make(map[string]struct{}, len(doc.Suppressions))
				for _, s := range doc.Suppressions {
					if s.ID != "" {
						m[s.ID] = struct{}{}
					}
				}
				return m
			}
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

func severityLabel(s builderv1.AuditFinding_Severity) string {
	switch s {
	case builderv1.AuditFinding_CRITICAL:
		return "CRITICAL"
	case builderv1.AuditFinding_HIGH:
		return "HIGH"
	case builderv1.AuditFinding_MEDIUM:
		return "MEDIUM"
	case builderv1.AuditFinding_LOW:
		return "LOW"
	default:
		return "UNKNOWN"
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n-1] + "…"
}
