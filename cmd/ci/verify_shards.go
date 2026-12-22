package ci

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"slices"
	"strings"

	"github.com/codefly-dev/cli/cmd/common"
	"github.com/codefly-dev/cli/pkg/cli"
	"github.com/spf13/cobra"
)

type verifyShardOptions struct {
	selection  SelectionFlags
	flags      shardFlags
	invocation ReplayInvocation
	digests    []string
}

var VerifyShardsCmd = newVerifyShardsCmd()

func newVerifyShardsCmd() *cobra.Command {
	options := &verifyShardOptions{}
	cmd := &cobra.Command{
		Use:   "verify-shards REPORT REPORT [REPORT...]",
		Short: "Verify complete test coverage across partial CI replay reports",
		Long: `Revalidate a saved test plan against this checkout and independent change bounds.
Supply every shard report in index order, including empty shards. Provide its SHA-256
through a trusted job output from this run, separately from the artifact. Require
all producer jobs to succeed. This command checks coverage, never publishes
reusable results and cannot authenticate an untrusted producer.`,
		Example: `  codefly ci verify-shards --plan "$PLAN" --all --shard-run "$GITHUB_RUN_ID" \
    --report-sha256 "$FIRST" --report-sha256 "$SECOND" one/report.json two/report.json`,
		Args: cobra.MinimumNArgs(2),
		RunE: options.verify,
	}
	options.selection.Bind(cmd)
	options.flags.bind(cmd)
	options.invocation.Phases = []string{ciPhaseTest}
	cmd.Flags().StringSliceVar(&options.invocation.Suites, "suite", nil, "Named test suites bound by the replay plan")
	cmd.Flags().StringVar(&options.invocation.RuntimeContext, "runtime-context", "free", "Runtime context bound by the replay plan")
	cmd.Flags().StringVar(&options.flags.timeout, ciTestTimeoutFlag, "", "Expected test budget shared by every shard (omit only for the agents' default)")
	cmd.Flags().StringArrayVar(&options.digests, "report-sha256", nil, "Expected SHA-256 from each trusted shard job in report argument order (repeatable)")
	return cmd
}

func (options *verifyShardOptions) verify(cmd *cobra.Command, paths []string) error {
	if options.selection.planFile == "" {
		return fmt.Errorf("verify-shards requires --plan")
	}
	ctx, done := common.NewContext()
	defer done()
	workspace, err := common.LoadWorkspaceWithPinnedModules(ctx)
	if err != nil {
		return err
	}
	if err = refuseServiceOverrides(ctx, workspace, false, "codefly ci verify-shards"); err != nil {
		return err
	}
	plan, err := options.selection.BuildPlan(ctx, workspace, options.invocation)
	if err != nil {
		return err
	}
	version, err := cli.GetCurrentVersion()
	if err != nil {
		return err
	}
	if err = options.verifyReports(plan, version, paths); err != nil {
		return err
	}
	cmd.Printf("Verified %d test tasks across %d shards for %s\n", len(plan.replay.Tasks), len(paths), plan.replay.Candidate)
	return nil
}

func (options *verifyShardOptions) verifyReports(plan *Plan, version string, paths []string) error {
	if len(paths) != len(options.digests) {
		return fmt.Errorf("one trusted --report-sha256 is required per shard report")
	}
	shards, err := partitionTestReplay(plan.replay, options.flags, len(paths))
	if err != nil {
		return err
	}
	for i, path := range paths {
		report, readErr := readShardReport(path, options.digests[i])
		if readErr != nil {
			return fmt.Errorf("read shard %d: %w", i+1, readErr)
		}
		want := TestShard{Index: i + 1, Count: len(paths), Run: options.flags.run, PlanDigest: shards.digest}
		if err = verifyPartialReport(report, plan, version, want, shards.tasks[i]); err != nil {
			return fmt.Errorf("shard %d: %w", i+1, err)
		}
	}
	return nil
}

func readShardReport(path, digest string) (*Report, error) {
	payload, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if artifactDigest(payload) != "sha256:"+strings.TrimPrefix(digest, "sha256:") {
		return nil, fmt.Errorf("report SHA-256 mismatch")
	}
	var report Report
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.DisallowUnknownFields()
	if err = decoder.Decode(&report); err != nil {
		return nil, err
	}
	if decoder.Decode(new(any)) != io.EOF {
		return nil, fmt.Errorf("expected a single JSON report")
	}
	return &report, nil
}

func verifyPartialReport(report *Report, plan *Plan, version string, want TestShard, tasks []ReplayTask) error {
	if report.Shard == nil || *report.Shard != want || report.CodeflyVersion != version || report.SchemaVersion != reportSchemaVersion ||
		report.Command != "codefly ci run" {
		return fmt.Errorf("unexpected shard identity, plan digest (including weights and --test-timeout) or CLI version")
	}
	expected := clonePlan(plan)
	expected.replay = nil
	if !reflect.DeepEqual(report.Plan, expected) || !slices.Equal(report.Phases, plan.replay.Invocation.Phases) {
		return fmt.Errorf("report selection differs from validated replay")
	}
	summary := ReportSummary{Total: len(tasks), Passed: len(tasks)}
	if report.Status != reportStatusPartial || report.Error != "" || report.Summary != summary ||
		len(report.Tasks) != len(tasks) || report.Tasks == nil {
		return fmt.Errorf("expected a successful partial report with %d executed tasks", len(tasks))
	}
	for i := range tasks {
		if err := verifyShardTask(&report.Tasks[i], &tasks[i]); err != nil {
			return err
		}
	}
	return nil
}

func verifyShardTask(actual *ReportTask, task *ReplayTask) error {
	id := reportTaskID(task.Phase, task.Suite, task.Service.Service)
	if actual.ID != id || actual.Phase != task.Phase || actual.Scope != reportScopeService ||
		actual.Suite != task.Suite || actual.Service != task.Service.Service ||
		actual.Resource != task.Service.Service || actual.Stage != task.Stage {
		return fmt.Errorf("expected test task %s, got %s", id, actual.ID)
	}
	if actual.Classification != task.Service.Classification || !slices.Equal(actual.SelectionReasons, task.Service.Reasons) ||
		!slices.Equal(actual.RuntimeResources, task.Resources) || !slices.Equal(actual.Prerequisites, task.Prerequisites) {
		return fmt.Errorf("altered selection or runtime closure for %s", id)
	}
	if actual.Status != reportStatusPassed || actual.Error != "" || actual.StatusReason != "" || len(actual.BlockedBy) != 0 ||
		actual.StartedAt == "" || actual.FinishedAt == "" ||
		actual.Cache.Reuse != nil || actual.Cache.Status == cacheStatusHit {
		return fmt.Errorf("expected a freshly executed passing task for %s", id)
	}
	return nil
}
